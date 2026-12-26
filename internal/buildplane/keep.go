package buildplane

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// What stays in the shared builder's store (qits-5447, owner ruling): what is
// in use, plus the latest. No size and no age rule. A layer stays when
//
//   - a pin names the base image it was pulled for,
//   - it is of the newest release of an image that was pulled,
//   - a build of an open release request used it,
//   - the latest build of an image used it (or reused it: Reused), or
//   - a build that is running now may use it;
//
// and with it every layer below it. The rest is deleted.

// Record is one record of `buildctl du --verbose --format '{{json .}}'`.
type Record struct {
	ID          string     `json:"id"`
	InUse       bool       `json:"inUse"`
	Size        int64      `json:"size"`
	CreatedAt   time.Time  `json:"createdAt"`
	LastUsedAt  *time.Time `json:"lastUsedAt"`
	Parents     []string   `json:"parents"`
	Description string     `json:"description"`
}

func (r Record) used() time.Time {
	if r.LastUsedAt != nil && r.LastUsedAt.After(r.CreatedAt) {
		return *r.LastUsedAt
	}
	return r.CreatedAt
}

// recordID is how BuildKit spells a record's id; anything else is never put into a filter.
var recordID = regexp.MustCompile(`^[a-z0-9]{8,64}$`)

// ParseRecords reads the du output; an answer that is no list of records, or
// a record without a plain id, is an error: nothing is decided on it.
func ParseRecords(out string) ([]Record, error) {
	out = strings.TrimSpace(out)
	if out == "" || out == "null" {
		return nil, nil
	}
	var records []Record
	if err := json.Unmarshal([]byte(out), &records); err != nil {
		return nil, fmt.Errorf("the builder's records do not parse: %w", err)
	}
	for _, r := range records {
		if !recordID.MatchString(r.ID) {
			return nil, fmt.Errorf("the builder has a record with the id %q", r.ID)
		}
	}
	return records, nil
}

// Build is one image build on the shared builder.
type Build struct {
	// Exec is the build's lease and command id.
	Exec string `json:"exec"`
	// Request is the release request's work key, Image what it built.
	Request string    `json:"request"`
	Image   string    `json:"image"`
	Started time.Time `json:"started"`
	// Layers is what the build used; nil until it ended and was read.
	Layers []string `json:"layers,omitempty"`
	// Reused is the steps of the build of Image before it that it reused, as
	// far as BuildKit does not say so (Reused).
	Reused []string `json:"reused,omitempty"`
	Ended  bool     `json:"ended"`
	// EndedAt bounds what the build made: BuildKit may list a layer only
	// after its client went, as when a build is cancelled.
	EndedAt time.Time `json:"endedAt,omitzero"`
}

// UsedSince is the records used at or after at: what a build that started then
// used, and maybe layers of a build beside it, which only keeps more.
func UsedSince(records []Record, at time.Time) []string {
	out := []string{}
	for _, r := range records {
		if !r.used().Before(at) {
			out = append(out, r.ID)
		}
	}
	return out
}

// Reused is the layers of before, the build of the same image before b, that b
// reused without BuildKit noting it: a step that comes from the cache is marked
// as used only when a later step or the export reads it, so the steps of an
// earlier stage (a module download, an npm ci) are not. A layer counts as
// reused unless b made the same step anew, or a step below it.
func Reused(records []Record, before, b Build) []string {
	byID := make(map[string]Record, len(records))
	for _, r := range records {
		byID[r.ID] = r
	}
	used, anew := map[string]bool{}, map[string]bool{}
	for _, id := range b.Layers {
		used[id] = true
		if r := byID[id]; !r.CreatedAt.Before(b.Started) {
			anew[r.Description] = true
		}
	}
	memo := map[string]bool{}
	var stale func(id string) bool
	stale = func(id string) bool {
		if s, ok := memo[id]; ok {
			return s
		}
		memo[id] = false
		r := byID[id]
		s := !used[id] && anew[r.Description] || slices.ContainsFunc(r.Parents, stale)
		memo[id] = s
		return s
	}
	out := []string{}
	for _, id := range slices.Concat(before.Layers, before.Reused) {
		r, ok := byID[id]
		if _, _, base := pulled(r.Description); ok && !base && !used[id] && !stale(id) && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// CurrentBuilds is the builds that still keep layers: every one of an open
// request, and the latest one of each image.
func CurrentBuilds(builds []Build, open func(request string) bool) []Build {
	latest := map[string]int{}
	for i, b := range builds {
		if j, ok := latest[b.Image]; b.Ended && (!ok || !b.Started.Before(builds[j].Started)) {
			latest[b.Image] = i
		}
	}
	out := []Build{}
	for i, b := range builds {
		j, ok := latest[b.Image]
		if open(b.Request) || ok && i == j {
			out = append(out, b)
		}
	}
	return out
}

// Keep is the ids of the records that stay.
func Keep(records []Record, pins []string, builds []Build) map[string]bool {
	byID := make(map[string]Record, len(records))
	for _, r := range records {
		byID[r.ID] = r
	}
	keep := map[string]bool{}
	var add func(id string)
	add = func(id string) {
		r, ok := byID[id]
		if !ok || keep[id] {
			return
		}
		keep[id] = true
		for _, p := range r.Parents {
			add(p)
		}
	}
	bases := currentBases(records, pins)
	for _, r := range records {
		if image, digest, ok := pulled(r.Description); r.InUse || ok && bases[image+"@"+digest] {
			add(r.ID)
		}
	}
	// A reused step stays only on a base image that is current itself, so what
	// a Dockerfile no longer has goes with the next version of its base.
	onCurrentBase := func(id string) bool {
		for r, ok := byID[id]; ok; {
			if image, digest, base := pulled(r.Description); base {
				return bases[image+"@"+digest]
			}
			if len(r.Parents) == 0 {
				return false
			}
			r, ok = byID[r.Parents[0]]
		}
		return false
	}
	for _, b := range builds {
		for _, id := range b.Layers {
			add(id)
		}
		for _, id := range b.Reused {
			if onCurrentBase(id) {
				add(id)
			}
		}
		for _, r := range records {
			if b.Ended && !r.CreatedAt.Before(b.Started) && !r.CreatedAt.After(b.EndedAt) {
				add(r.ID)
			}
		}
		if b.Layers == nil {
			for _, id := range UsedSince(records, b.Started) {
				add(id)
			}
		}
	}
	return keep
}

// currentBases is the pulled images that stay, as name:tag@digest: those a pin
// names and the newest release of each. A tag that moved keeps its latest digest.
func currentBases(records []Record, pins []string) map[string]bool {
	type base struct {
		digest string
		used   time.Time
	}
	seen := map[string]base{}
	for _, r := range records {
		image, digest, ok := pulled(r.Description)
		if b, had := seen[image]; ok && (!had || r.used().After(b.used)) {
			seen[image] = base{digest, r.used()}
		}
	}
	newest := map[string]string{}
	for image := range seen {
		name, tag := splitTag(image)
		if calver(tag) != nil && slices.Compare(calver(tag), calver(newest[name])) > 0 {
			newest[name] = tag
		}
	}
	out := map[string]bool{}
	for image, b := range seen {
		name, tag := splitTag(image)
		if newest[name] == tag && tag != "" || slices.ContainsFunc(pins, func(pin string) bool { return sameImage(image, pin) }) {
			out[image+"@"+b.digest] = true
		}
	}
	return out
}

const pulledFrom = "pulled from "

// pulled is the image and digest of a base image's layer.
func pulled(description string) (image, digest string, ok bool) {
	rest, ok := strings.CutPrefix(description, pulledFrom)
	if !ok {
		return "", "", false
	}
	image, digest, ok = strings.Cut(strings.TrimSpace(rest), "@")
	return image, digest, ok && image != ""
}

func splitTag(image string) (name, tag string) {
	i := strings.LastIndexByte(image, ':')
	if i <= strings.LastIndexByte(image, '/') {
		return image, ""
	}
	return image[:i], image[i+1:]
}

var calverRule = regexp.MustCompile(`^(\d{4})\.(\d{1,4})\.(\d{1,6})$`)

func calver(tag string) []int {
	m := calverRule.FindStringSubmatch(tag)
	if m == nil {
		return nil
	}
	out := make([]int, 3)
	for i := range out {
		out[i], _ = strconv.Atoi(m[i+1])
	}
	return out
}

// sameImage says whether a pin names a pulled image. A pin leaves out the
// registry's host, and may leave out the mirror (hub/) and Docker Hub's
// library/: a name that ends in the other, at a slash, is the same. That can
// only keep more.
func sameImage(image, pin string) bool {
	image, pin = strings.TrimPrefix(strings.TrimSpace(image), "docker.io/library/"), strings.TrimSpace(pin)
	pin, _, _ = strings.Cut(pin, "@")
	pin = strings.TrimPrefix(pin, "docker.io/library/")
	return pin != "" && (image == pin || strings.HasSuffix(image, "/"+pin) || strings.HasSuffix(pin, "/"+image))
}

// Doomed is the records to delete, a layer before the layers below it.
func Doomed(records []Record, keep map[string]bool) []string {
	depth := map[string]int{}
	byID := make(map[string]Record, len(records))
	for _, r := range records {
		byID[r.ID] = r
	}
	var of func(id string) int
	of = func(id string) int {
		if d, ok := depth[id]; ok {
			return d
		}
		depth[id] = 0
		d := 0
		for _, p := range byID[id].Parents {
			d = max(d, of(p)+1)
		}
		depth[id] = d
		return d
	}
	out := []string{}
	for _, r := range records {
		if !keep[r.ID] && !r.InUse {
			out = append(out, r.ID)
		}
	}
	slices.SortStableFunc(out, func(a, b string) int { return of(b) - of(a) })
	return out
}

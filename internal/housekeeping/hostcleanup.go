package housekeeping

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// The host cleanups (qits-4261): the GC_IMAGES, GC_VOLUMES and GC_BUILD_CACHE
// docker ops and the scheduled HostCleanupPass. Java: HostCleanup.
//
// These are the only node-wide removals the runner makes beside the dangling
// image prune, so each is bounded twice: by its own rule and by the target's
// Scope.
//
//   - images: every image no container names or runs on by id (qits-4367), not
//     PROTECTED, not pinned, older than minAge (integrations-golib's
//     ImageKeepRules). Dangling by id, tagged by every tag, never forced. On OWN
//     only a DANGLING one goes; an UNPINNED one is kept OUT_OF_SCOPE.
//   - volumes: an anonymous volume no container mounts, older than minAge; on
//     OWN nothing goes.
//   - build cache: docker's builder cache down to keepStorageBytes, on NODE
//     each buildx_buildkit_* builder's too; the runner's own buildkitd's by the
//     pins (qits-5447).
//
// A missing value is never the destructive one: no request or dryRun is a dry
// run, no minAge is the default age.
//
// Image removals are paced (qits-4367): an image above BusyImageBytes is kept
// BUSY while an image build lease runs; removals run one at a time with
// RemovalPause between them; before each a `docker version` under 10 s asks
// whether docker still answers, and when it does not the rest are kept
// NOT_ATTEMPTED and the report's stopped says why. A dry run decides BUSY the
// same way and neither pauses nor probes.
//
// Nothing here holds a lock across a docker call: the cleanup runs on a docker
// frame's own lane or on the housekeeping goroutine, never on a lease's.
type HostCleanup struct {
	TargetID string
	Docker   *runner.Docker
	// Scope is the target's setting now; nil or unknown is OWN.
	Scope func() Scope
	// Protected is the image references the runner uses itself (PROTECTED).
	Protected func(ctx context.Context) []string
	// OwnBuilder is the runner's own buildkitd container while it runs.
	OwnBuilder func(ctx context.Context) (string, bool)
	// CleanBuilder deletes from it by the pins (Options.CleanBuilder); nil leaves it alone.
	CleanBuilder func(ctx context.Context, dryRun bool, pins []string) (reclaimed int64, detail, failure string)
	// Now is the clock minAge is measured on.
	Now func() time.Time
	// BuildRunning is whether an image build lease runs on the node now; asked in process.
	BuildRunning func() bool
	// Sleep waits the pause between two removals; an error ends the pass.
	Sleep func(ctx context.Context, d time.Duration) error

	mu       sync.Mutex
	settings settings.HostCleanup
}

// Scope is the target's host-cleanup setting. Java: HostCleanup.Scope.
type Scope string

const (
	ScopeOwn  Scope = "OWN"
	ScopeNode Scope = "NODE"
)

// ScopeOf is NODE only for NODE (any case); anything else, nil included, is OWN.
func ScopeOf(value *string) Scope {
	if value != nil && strings.EqualFold(strings.TrimSpace(*value), "NODE") {
		return ScopeNode
	}
	return ScopeOwn
}

// The cleanup's constants, as the Java's.
const (
	GCDeadline            = 600 * time.Second
	DefaultImageMinAge    = 6 * time.Hour
	DefaultVolumeMinAge   = time.Hour
	DefaultKeepStorage    = int64(10) * 1024 * 1024 * 1024
	LivenessDeadline      = 10 * time.Second
	InspectBatch          = 100
	ContainerImageFormat  = "{{.Image}}"
	AnonymousVolumeLabel  = "com.docker.volume.anonymous"
	reasonInUse           = "IN_USE"
	reasonOutOfScope      = "OUT_OF_SCOPE"
	reasonNamed           = "NAMED"
	reasonTooYoung        = "TOO_YOUNG"
	reasonAnonymousUnused = "ANONYMOUS_UNUSED"
	// ReasonBusy is a large image held back while an image build lease runs (qits-4367).
	ReasonBusy = "BUSY"
	// ReasonNotAttempted is a candidate the pass never reached: docker stopped answering.
	ReasonNotAttempted = "NOT_ATTEMPTED"
)

var (
	containerID   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	anonymousName = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// NewHostCleanup is a cleanup that protects nothing of its own, has no builder
// or build and is OWN until Scope says otherwise (Java: HostCleanup.ownOnly).
func NewHostCleanup(targetID string, d *runner.Docker) *HostCleanup {
	return &HostCleanup{TargetID: targetID, Docker: d, settings: settings.DefaultHostCleanup}
}

// SetSettings is Main's reading of the environment (qits-4367).
func (c *HostCleanup) SetSettings(s settings.HostCleanup) {
	c.mu.Lock()
	c.settings = s
	c.mu.Unlock()
}

// Settings is the pacing in force.
func (c *HostCleanup) Settings() settings.HostCleanup {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.settings
}

// ScopeNow is the scope in force.
func (c *HostCleanup) ScopeNow() Scope {
	if c.Scope == nil {
		return ScopeOwn
	}
	if s := c.Scope(); s == ScopeNode {
		return ScopeNode
	}
	return ScopeOwn
}

func (c *HostCleanup) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *HostCleanup) run(ctx context.Context, argv []string, d time.Duration) runner.DockerResult {
	return c.Docker.RunWithin(ctx, argv, d)
}

// --- the reports -------------------------------------------------------------------------------

// Report is a cleanup's report, or why there is none: Failure for docker,
// Refused for the request.
type Report struct {
	Images  *ImageReport
	Volumes *VolumeReport
	Cache   *CacheReport
	Failure string
	Refused bool
}

// OK reports a body.
func (r Report) OK() bool { return r.Images != nil || r.Volumes != nil || r.Cache != nil }

// Body is the report as its JSON value.
func (r Report) Body() any {
	switch {
	case r.Images != nil:
		return r.Images
	case r.Volumes != nil:
		return r.Volumes
	case r.Cache != nil:
		return r.Cache
	}
	return nil
}

// Encode is the report's JSON, as the docker frame answers it.
func (r Report) Encode() string { return encode(r.Body()) }

func failedReport(why string) Report  { return Report{Failure: why} }
func refusedReport(why string) Report { return Report{Failure: why, Refused: true} }

// ImageOutcome is one image removed or kept.
type ImageOutcome struct {
	ID        string   `json:"id"`
	Tags      []string `json:"tags"`
	SizeBytes int64    `json:"sizeBytes"`
	Reason    string   `json:"reason"`
}

// ImageFailure is one image docker refused to remove.
type ImageFailure struct {
	ID    string   `json:"id"`
	Tags  []string `json:"tags"`
	Error string   `json:"error"`
}

// ImageReport is GC_IMAGES' answer, in the Java's key order.
type ImageReport struct {
	Scope          Scope          `json:"scope"`
	TargetID       string         `json:"targetId"`
	DryRun         bool           `json:"dryRun"`
	Examined       int            `json:"examined"`
	BytesReclaimed int64          `json:"bytesReclaimed"`
	Removed        []ImageOutcome `json:"removed"`
	Kept           []ImageOutcome `json:"kept"`
	Failed         []ImageFailure `json:"failed"`
	Stopped        *string        `json:"stopped"`
}

// VolumeOutcome is one volume removed or kept.
type VolumeOutcome struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// VolumeFailure is one volume docker refused.
type VolumeFailure struct {
	Name  string `json:"name"`
	Error string `json:"error"`
}

// VolumeReport is GC_VOLUMES' answer.
type VolumeReport struct {
	Scope           Scope           `json:"scope"`
	TargetID        string          `json:"targetId"`
	DryRun          bool            `json:"dryRun"`
	Examined        int             `json:"examined"`
	RemovedByReason map[string]int  `json:"removedByReason"`
	KeptByReason    map[string]int  `json:"keptByReason"`
	Removed         []VolumeOutcome `json:"removed"`
	Kept            []VolumeOutcome `json:"kept"`
	Failed          []VolumeFailure `json:"failed"`
}

// CacheRow is one cache's row: reclaimedBytes (0 in a dry run), its summary, or its error.
type CacheRow struct {
	Container      string  `json:"container,omitempty"`
	ReclaimedBytes int64   `json:"reclaimedBytes"`
	Detail         *string `json:"detail"`
	Error          *string `json:"error"`
}

// CacheReport is GC_BUILD_CACHE's answer.
type CacheReport struct {
	Scope    Scope      `json:"scope"`
	TargetID string     `json:"targetId"`
	DryRun   bool       `json:"dryRun"`
	Host     CacheRow   `json:"host"`
	Builders []CacheRow `json:"builders"`
}

// Summary is one line for a person: scope, then what was removed and
// reclaimed, kept and failed, without the lists. Java: HostCleanupPass.summary.
func (r Report) Summary() string {
	var b strings.Builder
	head := func(scope Scope, dry bool) {
		b.WriteString("scope=" + string(scope))
		if dry {
			b.WriteString(" dryRun")
		}
	}
	switch {
	case r.Cache != nil:
		head(r.Cache.Scope, r.Cache.DryRun)
		reclaimed := r.Cache.Host.ReclaimedBytes
		errs := 0
		if r.Cache.Host.Error != nil {
			errs++
		}
		for _, row := range r.Cache.Builders {
			reclaimed += row.ReclaimedBytes
			if row.Error != nil {
				errs++
			}
		}
		fmt.Fprintf(&b, " builders=%d reclaimedBytes=%d errors=%d", len(r.Cache.Builders), reclaimed, errs)
	case r.Images != nil:
		head(r.Images.Scope, r.Images.DryRun)
		fmt.Fprintf(&b, " examined=%d removed=%d bytesReclaimed=%d kept=%d failed=%d",
			r.Images.Examined, len(r.Images.Removed), r.Images.BytesReclaimed, len(r.Images.Kept), len(r.Images.Failed))
	case r.Volumes != nil:
		head(r.Volumes.Scope, r.Volumes.DryRun)
		fmt.Fprintf(&b, " examined=%d removed=%d removedByReason=%s keptByReason=%s failed=%d",
			r.Volumes.Examined, len(r.Volumes.Removed), encode(r.Volumes.RemovedByReason),
			encode(r.Volumes.KeptByReason), len(r.Volumes.Failed))
	}
	return b.String()
}

// --- the requests ------------------------------------------------------------------------------

// ImagesRequest is GC_IMAGES for a request body as the frame carries it.
func (c *HostCleanup) ImagesRequest(ctx context.Context, gc *string) Report {
	body, err := requestBody(gc)
	if err != nil {
		return refusedReport(err.Error())
	}
	minAge, err := minAgeOf(body, DefaultImageMinAge)
	if err != nil {
		return refusedReport(err.Error())
	}
	return c.Images(ctx, dryRunOf(body), minAge, stringsOf(body["keep"]), stringsOf(body["keepPrefixes"]))
}

// VolumesRequest is GC_VOLUMES for a request body.
func (c *HostCleanup) VolumesRequest(ctx context.Context, gc *string) Report {
	body, err := requestBody(gc)
	if err != nil {
		return refusedReport(err.Error())
	}
	minAge, err := minAgeOf(body, DefaultVolumeMinAge)
	if err != nil {
		return refusedReport(err.Error())
	}
	return c.Volumes(ctx, dryRunOf(body), minAge)
}

// BuildCacheRequest is GC_BUILD_CACHE for a request body.
func (c *HostCleanup) BuildCacheRequest(ctx context.Context, gc *string) Report {
	body, err := requestBody(gc)
	if err != nil {
		return refusedReport(err.Error())
	}
	keep, err := bytesOf(body, "keepStorageBytes", DefaultKeepStorage)
	if err != nil {
		return refusedReport(err.Error())
	}
	builderKeep, err := bytesOf(body, "builderKeepStorageBytes", keep)
	if err != nil {
		return refusedReport(err.Error())
	}
	return c.BuildCache(ctx, dryRunOf(body), keep, builderKeep, stringsOf(body["keepImages"])...)
}

// requestBody: nil or blank is an empty object, anything else must be one.
func requestBody(gc *string) (map[string]any, error) {
	if gc == nil || strings.TrimSpace(*gc) == "" {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(strings.NewReader(*gc))
	dec.UseNumber()
	var body map[string]any
	if err := dec.Decode(&body); err != nil || body == nil || dec.More() {
		return nil, fmt.Errorf("the cleanup request is not a JSON object")
	}
	return body, nil
}

// dryRunOf: a missing or non-boolean dryRun is a dry run.
func dryRunOf(body map[string]any) bool {
	b, ok := body["dryRun"].(bool)
	return !ok || b
}

func minAgeOf(body map[string]any, fallback time.Duration) (time.Duration, error) {
	value, present := body["minAge"]
	if !present || value == nil {
		return fallback, nil
	}
	if s, ok := value.(string); ok && strings.TrimSpace(s) == "" {
		return fallback, nil
	}
	text := strings.TrimSpace(fmt.Sprint(value))
	d, ok := javaDuration(text)
	if !ok {
		return 0, fmt.Errorf("Invalid minAge: expected an ISO 8601 duration such as PT6H, not %v", value)
	}
	return d, nil
}

func bytesOf(body map[string]any, key string, fallback int64) (int64, error) {
	value, present := body[key]
	if !present || value == nil {
		return fallback, nil
	}
	n, ok := value.(json.Number)
	if !ok {
		return 0, fmt.Errorf("Invalid %s: %v", key, value)
	}
	f, err := n.Float64()
	if err != nil || f < 0 {
		return 0, fmt.Errorf("Invalid %s: %v", key, value)
	}
	if i, err := n.Int64(); err == nil {
		return i, nil
	}
	return int64(f), nil
}

func stringsOf(value any) []string {
	out := []string{}
	if list, ok := value.([]any); ok {
		for _, e := range list {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

// isoDuration is java.time.Duration.parse's grammar: an optional sign, P,
// days, then T and hours, minutes, seconds with up to nine decimals, each
// signed; case ignored.
var isoDuration = regexp.MustCompile(`(?i)^([-+]?)P(?:([-+]?[0-9]+)D)?(T(?:([-+]?[0-9]+)H)?(?:([-+]?[0-9]+)M)?(?:([-+]?[0-9]+)(?:[.,]([0-9]{0,9}))?S)?)?$`)

// javaDuration parses as java.time.Duration.parse; false when it would throw.
func javaDuration(text string) (time.Duration, bool) {
	m := isoDuration.FindStringSubmatch(text)
	if m == nil {
		return 0, false
	}
	if m[2] == "" && m[4] == "" && m[5] == "" && m[6] == "" {
		return 0, false
	}
	if m[3] != "" && m[4] == "" && m[5] == "" && m[6] == "" {
		return 0, false // a T with nothing after it
	}
	part := func(s string, unit time.Duration) (float64, bool) {
		if s == "" {
			return 0, true
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, false
		}
		return float64(n) * float64(unit), true
	}
	total := 0.0
	for _, p := range []struct {
		s string
		u time.Duration
	}{{m[2], 24 * time.Hour}, {m[4], time.Hour}, {m[5], time.Minute}, {m[6], time.Second}} {
		v, ok := part(p.s, p.u)
		if !ok {
			return 0, false
		}
		total += v
	}
	if m[7] != "" {
		frac, _ := strconv.ParseFloat("0."+m[7], 64)
		nanos := frac * float64(time.Second)
		if strings.HasPrefix(m[6], "-") {
			nanos = -nanos
		}
		total += nanos
	}
	if m[1] == "-" {
		total = -total
	}
	if math.Abs(total) > float64(math.MaxInt64) {
		return 0, false
	}
	return time.Duration(total), true
}

// --- images ------------------------------------------------------------------------------------

// Images is GC_IMAGES. A minAge of zero or less protects nothing by age.
func (c *HostCleanup) Images(ctx context.Context, dryRun bool, minAge time.Duration, keep, keepPrefixes []string) Report {
	applied := c.ScopeNow()
	pacing := c.Settings()
	argv := c.Docker.Argv
	// The protecting listing first: without it whole there is no safe candidate set.
	users := c.run(ctx, argv.PsImageReferences(), GCDeadline)
	if why := unread(users, "docker ps -a"); why != "" {
		return failedReport(why)
	}
	inUse := lines(users.Stdout)
	// qits-4367: and the image id every container runs on: once a tag has
	// moved on, the old image a container runs looks unused by reference.
	ids, why := c.containerImageIDs(ctx)
	if why != "" {
		return failedReport(why)
	}
	inUse = append(inUse, ids...)
	listed := c.run(ctx, argv.ImageLs(), GCDeadline)
	if why := unread(listed, "docker image ls"); why != "" {
		return failedReport(why)
	}
	images := docker.ReadImages(listed.Stdout)
	var protected []string
	if c.Protected != nil {
		protected = c.Protected(ctx)
	}
	inputs := docker.ImageKeepInputs{
		InUse:         inUse,
		ProtectedRefs: protected,
		Pins:          docker.CleanReferences(keep),
		PinPrefixes:   docker.CleanReferences(keepPrefixes),
		Youngest:      c.youngest(minAge),
	}
	report := &ImageReport{Scope: applied, TargetID: c.TargetID, DryRun: dryRun, Examined: len(images),
		Removed: []ImageOutcome{}, Kept: []ImageOutcome{}, Failed: []ImageFailure{}}
	var stopped *string
	attempted := 0
	for _, image := range images {
		reason := ""
		if why, kept := docker.WhyKeep(image, inputs); kept {
			reason = why.String()
		} else {
			removal := docker.RemovalOf(image)
			switch {
			case removal == docker.RemovalUnpinned && applied == ScopeOwn:
				reason = reasonOutOfScope
			case image.SizeBytes > pacing.BusyImageBytes && c.buildRunning():
				// qits-4367: asked per image, so a build that starts mid-pass holds the rest back too.
				reason = ReasonBusy
			case dryRun:
				report.Removed = append(report.Removed, imageOutcome(image, removal.String()))
				report.BytesReclaimed += image.SizeBytes
				continue
			case stopped != nil:
				reason = ReasonNotAttempted
			default:
				if why := c.beforeRemoval(ctx, attempted, pacing.RemovalPause); why != "" {
					attempted++
					stopped = &why
					reason = ReasonNotAttempted
					break
				}
				attempted++
				if refused := c.removeImage(ctx, image); refused == "" {
					report.Removed = append(report.Removed, imageOutcome(image, removal.String()))
					report.BytesReclaimed += image.SizeBytes
				} else {
					report.Failed = append(report.Failed, ImageFailure{ID: image.ID, Tags: tagsOf(image), Error: brief(refused)})
				}
				continue
			}
		}
		report.Kept = append(report.Kept, imageOutcome(image, reason))
	}
	report.Stopped = stopped
	return Report{Images: report}
}

func (c *HostCleanup) buildRunning() bool { return c.BuildRunning != nil && c.BuildRunning() }

// containerImageIDs is the image id of every container, running or not
// (qits-4367): `docker ps -a -q --no-trunc`, then `docker inspect --type
// container --format {{.Image}}` of InspectBatch ids at a time. "" when every
// id was read; else why not. A container removed between the two reads is
// docker's "No such container" and protects nothing.
func (c *HostCleanup) containerImageIDs(ctx context.Context) ([]string, string) {
	argv, err := c.Docker.Argv.PsAllQuietSeparate(true, nil)
	if err != nil {
		return nil, err.Error()
	}
	listed := c.run(ctx, argv, GCDeadline)
	if why := unread(listed, "docker ps -a -q"); why != "" {
		return nil, why
	}
	containers := lines(listed.Stdout)
	for _, id := range containers {
		if !containerID.MatchString(id) {
			return nil, "docker ps -a -q answered " + brief(id) + ", which is no container id"
		}
	}
	var out []string
	for from := 0; from < len(containers); from += InspectBatch {
		batch := containers[from:min(len(containers), from+InspectBatch)]
		inspected := c.run(ctx, InspectImageIDs(c.Docker.Binary, batch), GCDeadline)
		gone := !inspected.OK() && !inspected.TimedOut && onlyGone(inspected)
		if !gone || inspected.StdoutTruncated {
			if why := unread(inspected, "docker inspect of the containers' images"); why != "" {
				return nil, why
			}
		}
		out = append(out, lines(inspected.Stdout)...)
	}
	return out, ""
}

// InspectImageIDs is `docker inspect --type container --format {{.Image}}
// <id>...`, spelled here (qits-4367): the library's builder takes one
// reference. Every id is a full 64-hex container id (the caller checked).
func InspectImageIDs(binary string, ids []string) []string {
	argv := []string{binary, "inspect", "--type", "container", "--format", ContainerImageFormat}
	return append(argv, ids...)
}

// onlyGone reports whether every line docker complained with is a container that went away.
func onlyGone(r runner.DockerResult) bool {
	complaints := lines(r.Stderr)
	if len(complaints) == 0 {
		return false
	}
	for _, line := range complaints {
		if !runner.Absent(line) {
			return false
		}
	}
	return true
}

// beforeRemoval is the pause after the removal before (none before the first),
// then whether docker still answers. "" to go on; else why the pass stops.
func (c *HostCleanup) beforeRemoval(ctx context.Context, attempt int, pause time.Duration) string {
	if attempt > 0 && pause > 0 {
		sleep := c.Sleep
		if sleep == nil {
			sleep = sleepCtx
		}
		if err := sleep(ctx, pause); err != nil {
			return "the pass was interrupted"
		}
	}
	alive := c.run(ctx, c.Docker.Argv.Version("{{.Server.Version}}"), LivenessDeadline)
	if alive.TimedOut {
		return "docker version did not answer within " + strconv.Itoa(int(LivenessDeadline/time.Second)) + "s"
	}
	if !alive.OK() {
		return "docker version failed: " + brief(alive.Detail())
	}
	return ""
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// removeImage is "" when gone, docker's words when it refused. Dangling by id, tagged by every tag.
func (c *HostCleanup) removeImage(ctx context.Context, image docker.ImageSummary) string {
	var argv []string
	var err error
	if len(image.Tags) == 0 {
		argv, err = c.Docker.Argv.ImageRm(image.ID)
	} else {
		argv, err = c.Docker.Argv.ImageRmRefs(image.Tags)
	}
	if err != nil {
		return err.Error()
	}
	gone := c.run(ctx, argv, GCDeadline)
	if gone.OK() {
		return ""
	}
	return gone.Detail()
}

func tagsOf(image docker.ImageSummary) []string {
	if image.Tags == nil {
		return []string{}
	}
	return image.Tags
}

func imageOutcome(image docker.ImageSummary, reason string) ImageOutcome {
	return ImageOutcome{ID: image.ID, Tags: tagsOf(image), SizeBytes: image.SizeBytes, Reason: reason}
}

// --- volumes -----------------------------------------------------------------------------------

// Volumes is GC_VOLUMES.
func (c *HostCleanup) Volumes(ctx context.Context, dryRun bool, minAge time.Duration) Report {
	applied := c.ScopeNow()
	argv := c.Docker.Argv
	all := c.run(ctx, argv.VolumeLs("{{.Name}}"), GCDeadline)
	if why := unread(all, "docker volume ls"); why != "" {
		return failedReport(why)
	}
	names := lines(all.Stdout)
	report := &VolumeReport{Scope: applied, TargetID: c.TargetID, DryRun: dryRun, Examined: len(names),
		Removed: []VolumeOutcome{}, Kept: []VolumeOutcome{}, Failed: []VolumeFailure{}}
	done := func() Report {
		report.RemovedByReason = byReason(report.Removed)
		report.KeptByReason = byReason(report.Kept)
		return Report{Volumes: report}
	}
	if applied == ScopeOwn {
		for _, name := range names {
			report.Kept = append(report.Kept, VolumeOutcome{name, reasonOutOfScope})
		}
		return done()
	}
	danglingArgv, err := argv.VolumeLsFiltered([]string{"dangling=true"}, "{{.Name}}|{{.Labels}}")
	if err != nil {
		return failedReport(err.Error())
	}
	dangling := c.run(ctx, danglingArgv, GCDeadline)
	if why := unread(dangling, "docker volume ls --filter dangling=true"); why != "" {
		return failedReport(why)
	}
	unmounted := map[string]bool{}
	for _, line := range lines(dangling.Stdout) {
		name, labels, _ := strings.Cut(line, "|")
		name = strings.TrimSpace(name)
		unmounted[name] = Anonymous(name, labels)
	}
	youngest := c.youngest(minAge)
	for _, name := range names {
		anonymous, found := unmounted[name]
		if !found {
			report.Kept = append(report.Kept, VolumeOutcome{name, reasonInUse})
			continue
		}
		if !anonymous {
			report.Kept = append(report.Kept, VolumeOutcome{name, reasonNamed})
			continue
		}
		if !youngest.IsZero() {
			detailArgv, err := argv.VolumeInspectDetail(name)
			if err != nil {
				report.Failed = append(report.Failed, VolumeFailure{name, brief(err.Error())})
				continue
			}
			detail := c.run(ctx, detailArgv, GCDeadline)
			if !detail.OK() {
				report.Failed = append(report.Failed, VolumeFailure{name, brief(detail.Detail())})
				continue
			}
			if created, ok := volumeCreatedAt(lines(detail.Stdout)); ok && created.After(youngest) {
				report.Kept = append(report.Kept, VolumeOutcome{name, reasonTooYoung})
				continue
			}
		}
		if dryRun {
			report.Removed = append(report.Removed, VolumeOutcome{name, reasonAnonymousUnused})
			continue
		}
		rmArgv, err := argv.VolumeRm(name)
		if err != nil {
			report.Failed = append(report.Failed, VolumeFailure{name, brief(err.Error())})
			continue
		}
		if gone := c.run(ctx, rmArgv, GCDeadline); gone.OK() {
			report.Removed = append(report.Removed, VolumeOutcome{name, reasonAnonymousUnused})
		} else {
			report.Failed = append(report.Failed, VolumeFailure{name, brief(gone.Detail())})
		}
	}
	return done()
}

// Anonymous is docker's 64-hex name, or its anonymous label among {{.Labels}}' k=v,...
func Anonymous(name, labels string) bool {
	if anonymousName.MatchString(name) {
		return true
	}
	for _, label := range strings.Split(labels, ",") {
		key, _, _ := strings.Cut(label, "=")
		if strings.TrimSpace(key) == AnonymousVolumeLabel {
			return true
		}
	}
	return false
}

func byReason(outcomes []VolumeOutcome) map[string]int {
	counts := map[string]int{}
	for _, o := range outcomes {
		counts[o.Reason]++
	}
	return counts
}

// volumeCreatedAt is VolumeDetailFormat's first line, RFC 3339.
func volumeCreatedAt(ls []string) (time.Time, bool) {
	if len(ls) == 0 {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, ls[0])
	return t, err == nil
}

// --- build cache -------------------------------------------------------------------------------

// BuildCache is GC_BUILD_CACHE. The runner's own builder is cleaned by the
// pins, never by size (qits-5447): keepImages are the pins of now, and with
// none the ones it was given last.
func (c *HostCleanup) BuildCache(ctx context.Context, dryRun bool, keepStorageBytes, builderKeepStorageBytes int64, keepImages ...string) Report {
	applied := c.ScopeNow()
	argv := c.Docker.Argv
	hostArgv := argv.BuildxDu()
	if !dryRun {
		var err error
		if hostArgv, err = argv.BuilderPrune(keepStorageBytes); err != nil {
			return refusedReport(err.Error())
		}
	}
	report := &CacheReport{Scope: applied, TargetID: c.TargetID, DryRun: dryRun,
		Host: c.cache(ctx, hostArgv, dryRun), Builders: []CacheRow{}}
	if c.OwnBuilder != nil && c.CleanBuilder != nil {
		// Asked also when the builder is down: the pins are kept for its next build.
		reclaimed, detail, failure := c.CleanBuilder(ctx, dryRun, keepImages)
		if own, ok := c.OwnBuilder(ctx); ok {
			row := CacheRow{Container: own, ReclaimedBytes: reclaimed, Detail: ptr(brief(detail))}
			if failure != "" {
				row = CacheRow{Container: own, Error: ptr(brief(failure))}
			}
			report.Builders = append(report.Builders, row)
		}
	}
	if applied == ScopeNode {
		if listed := c.run(ctx, argv.PsBuildxBuilders(), GCDeadline); listed.OK() {
			for _, container := range lines(listed.Stdout) {
				var a []string
				var err error
				if dryRun {
					a, err = argv.BuildctlDu(container)
				} else {
					a, err = argv.BuildctlPrune(container, builderKeepStorageBytes)
				}
				if err != nil {
					continue
				}
				row := c.cache(ctx, a, dryRun)
				row.Container = container
				report.Builders = append(report.Builders, row)
			}
		}
	}
	return Report{Cache: report}
}

func (c *HostCleanup) cache(ctx context.Context, argv []string, dryRun bool) CacheRow {
	answered := c.run(ctx, argv, GCDeadline)
	if !answered.OK() {
		return CacheRow{Error: ptr(brief(answered.Detail()))}
	}
	output := answered.Stdout + "\n" + answered.Stderr
	summary := brief(docker.CacheSummary(output))
	detail := summary
	if summary == "" {
		detail = brief(answered.Stdout)
	}
	row := CacheRow{Detail: &detail}
	if !dryRun {
		row.ReclaimedBytes = docker.ReclaimedBytes(output)
	}
	return row
}

// Megabytes is bytes as buildctl's whole (decimal) megabytes, rounded up so a
// rounding error keeps cache.
func Megabytes(b int64) int64 { return (b + 1_000_000 - 1) / 1_000_000 }

// --- the pieces --------------------------------------------------------------------------------

func (c *HostCleanup) youngest(minAge time.Duration) time.Time {
	if minAge <= 0 {
		return time.Time{}
	}
	return c.now().Add(-minAge)
}

// unread is why a listing cannot be decided on (failed, timed out or cut by the cap), or "".
func unread(r runner.DockerResult, what string) string {
	if r.TimedOut {
		return what + " did not answer within " + strconv.Itoa(int(GCDeadline/time.Second)) + "s"
	}
	if !r.OK() {
		return what + " failed: " + brief(r.Detail())
	}
	if r.StdoutTruncated {
		return what + " answered more than the runner reads: nothing is decided on a short list"
	}
	return ""
}

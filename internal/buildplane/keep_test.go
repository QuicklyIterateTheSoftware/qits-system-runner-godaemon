package buildplane

import (
	"slices"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC)

func rec(id, description string, minute int, parents ...string) Record {
	at := t0.Add(time.Duration(minute) * time.Minute)
	return Record{ID: id, Description: description, CreatedAt: at, LastUsedAt: &at, Parents: parents}
}

func pull(image, digest string) string { return "pulled from " + image + "@sha256:" + digest }

func kept(records []Record, pins []string, builds []Build) []string {
	keep := Keep(records, pins, builds)
	out := []string{}
	for _, r := range records {
		if keep[r.ID] {
			out = append(out, r.ID)
		}
	}
	return out
}

const host = "registry.qits.example/"

func TestAPinnedBaseStaysWithTheLayersBelowIt(t *testing.T) {
	records := []Record{
		rec("golang01", pull(host+"hub/library/golang:1.27", "a"), 0),
		rec("golang02", pull(host+"hub/library/golang:1.27", "a"), 0, "golang01"),
		rec("alpine01", pull("docker.io/library/alpine:3.22", "b"), 0),
		rec("compile1", "[build 6/6] RUN go build", 1, "golang02"),
	}
	for _, pin := range []string{"hub/library/golang:1.27", "golang:1.27", "library/golang:1.27", host + "hub/library/golang:1.27"} {
		if got := kept(records, []string{pin}, nil); !slices.Equal(got, []string{"golang01", "golang02"}) {
			t.Errorf("pin %s keeps %v", pin, got)
		}
	}
	if got := kept(records, []string{"alpine:3.22"}, nil); !slices.Equal(got, []string{"alpine01"}) {
		t.Errorf("alpine keeps %v", got)
	}
	for _, pin := range []string{"ang:1.27", "golang:1.2", "golang", ""} {
		if got := kept(records, []string{pin}, nil); len(got) != 0 {
			t.Errorf("pin %q keeps %v", pin, got)
		}
	}
}

func TestAMovedTagKeepsItsLatestDigest(t *testing.T) {
	records := []Record{
		rec("oldlayer", pull("docker.io/library/node:24", "old"), 0),
		rec("newlayer", pull("docker.io/library/node:24", "new"), 9),
	}
	if got := kept(records, []string{"node:24"}, nil); !slices.Equal(got, []string{"newlayer"}) {
		t.Fatalf("keeps %v", got)
	}
}

func TestTheNewestReleaseOfABaseStays(t *testing.T) {
	records := []Record{
		rec("release1", pull(host+"qits/workspace:2026.1226.90000", "a"), 9),
		rec("release2", pull(host+"qits/workspace:2026.1226.181428", "b"), 0),
		rec("release3", pull(host+"qits/workspace:2025.1231.235959", "c"), 0),
	}
	if got := kept(records, []string{"other:1"}, nil); !slices.Equal(got, []string{"release2"}) {
		t.Fatalf("keeps %v", got)
	}
	// main still pins the older one: both stay
	if got := kept(records, []string{"qits/workspace:2026.1226.90000"}, nil); !slices.Equal(got, []string{"release1", "release2"}) {
		t.Fatalf("keeps %v", got)
	}
}

func TestIntermediateLayersOfOpenRequestsAndLatestBuildsStay(t *testing.T) {
	records := []Record{
		rec("base0001", pull("docker.io/library/base:1", "a"), 0),
		rec("release1", "[build 5/6] COPY . .", 1, "base0001"),
		rec("release2", "[build 5/6] COPY . .", 2, "base0001"),
		rec("release3", "[build 5/6] COPY . .", 3),
	}
	all := []Build{
		{Exec: "1", Request: "rel-1", Image: "svc", Started: t0.Add(1 * time.Minute), Ended: true, Layers: []string{"release1"}},
		{Exec: "2", Request: "rel-2", Image: "svc", Started: t0.Add(2 * time.Minute), Ended: true, Layers: []string{"release2"}},
		{Exec: "3", Request: "rel-3", Image: "other", Started: t0.Add(3 * time.Minute), Ended: true, Layers: []string{"release3"}},
	}
	open := func(names ...string) func(string) bool {
		return func(r string) bool { return slices.Contains(names, r) }
	}
	if got := kept(records, nil, CurrentBuilds(all, open("rel-1"))); len(got) != 4 {
		t.Fatalf("with rel-1 open, keeps %v", got)
	}
	if got := kept(records, nil, CurrentBuilds(all, open())); !slices.Equal(got, []string{"base0001", "release2", "release3"}) {
		t.Fatalf("with none open, keeps %v", got)
	}
}

func TestARunningBuildKeepsWhatItMayUse(t *testing.T) {
	records := []Record{rec("before01", "a", 0), rec("since001", "b", 5)}
	builds := CurrentBuilds([]Build{
		{Exec: "0", Request: "rel-0", Image: "svc", Started: t0, Ended: true, Layers: []string{}},
		{Exec: "1", Request: "rel-1", Image: "svc", Started: t0.Add(4 * time.Minute)},
	}, func(r string) bool { return r == "rel-1" })
	if len(builds) != 2 {
		t.Fatalf("the running build does not take the latest ended one's place: %v", builds)
	}
	if got := kept(records, nil, builds); !slices.Equal(got, []string{"since001"}) {
		t.Fatalf("keeps %v", got)
	}
}

func TestDoomedNamesALayerBeforeTheOnesBelowIt(t *testing.T) {
	inUse := rec("inuse001", "x", 0)
	inUse.InUse = true
	records := []Record{rec("bottom01", "a", 0), rec("top00001", "c", 0, "middle01"), rec("middle01", "b", 0, "bottom01"), inUse}
	if got := Doomed(records, Keep(records, nil, nil)); !slices.Equal(got, []string{"top00001", "middle01", "bottom01"}) {
		t.Fatalf("deletes %v", got)
	}
}

func TestRecordsThatDoNotParseDecideNothing(t *testing.T) {
	for _, out := range []string{"{", `[{"id":"a b"}]`, `[{"id":""}]`, "ID  RECLAIMABLE"} {
		if _, err := ParseRecords(out); err == nil {
			t.Errorf("%q parses", out)
		}
	}
	for _, out := range []string{"", "null", "[]"} {
		if r, err := ParseRecords(out); err != nil || len(r) != 0 {
			t.Errorf("%q: %v %v", out, r, err)
		}
	}
}

// A step BuildKit reused without noting it stays with the latest build; one
// made anew replaces the old one, and a new base ends all that lay on the old.
func TestTheStepsTheLatestBuildReusedStay(t *testing.T) {
	at := func(m int) time.Time { return time.Date(2026, 12, 26, 20, m, 0, 0, time.UTC) }
	rec := func(id, what string, m int, parents ...string) Record {
		return Record{ID: id, Description: what, CreatedAt: at(m), Parents: parents}
	}
	records := []Record{
		rec("golang01", "pulled from library/golang:1.27@sha256:a", 0),
		rec("modules1", "mount / from exec go mod download", 1, "golang01"),
		rec("compile1", "mount / from exec go build", 2, "modules1"),
		rec("compile2", "mount / from exec go build", 11, "modules1"),
		rec("nodebase", "pulled from library/node:24@sha256:n", 0),
		rec("npmci001", "mount / from exec npm ci", 1, "nodebase"),
	}
	first := Build{Image: "svc", Started: at(0), Ended: true, Layers: UsedSince(records[:3], at(0))}
	first.Layers = append(first.Layers, "nodebase", "npmci001")
	second := Build{Image: "svc", Started: at(10), Ended: true, Layers: []string{"compile2"}}
	second.Reused = Reused(records, first, second)
	if want := []string{"modules1", "npmci001"}; !slices.Equal(second.Reused, want) {
		t.Fatalf("reused %v, want %v", second.Reused, want)
	}
	third := Build{Image: "svc", Started: at(20), Ended: true, Layers: []string{}}
	third.Reused = Reused(records, second, third)
	keep := Keep(records, []string{"golang:1.27", "node:24"}, []Build{third})
	if len(keep) != 5 || keep["compile1"] {
		t.Fatalf("a wholly cached build keeps %v", keep)
	}
	keep = Keep(records, []string{"golang:1.27"}, []Build{third})
	if keep["npmci001"] || keep["nodebase"] || !keep["compile2"] {
		t.Fatalf("a base no Dockerfile names keeps %v", keep)
	}
}

package buildplane_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/buildplane"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

const (
	kBuilder = "qits-system-runner-buildkitd-r1"
	lease1   = "qits-system-runner-lease-l1-r1"
)

type fakeDisk struct{ free int64 }

func (d *fakeDisk) Free() (int64, bool)  { return d.free, true }
func (d *fakeDisk) Total() (int64, bool) { return 1 << 40, true }

// store is a running builder whose store is records; prune deletes as BuildKit
// does: only what the filters name, and no layer another one lies on.
type store struct {
	mu      sync.Mutex
	records []buildplane.Record
	users   []string
	broken  bool
}

func (s *store) ids() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	for _, r := range s.records {
		out = append(out, r.ID)
	}
	return out
}

func (s *store) add(id, description string, at time.Time, parents ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, buildplane.Record{ID: id, Description: description, CreatedAt: at, LastUsedAt: &at, Parents: parents, Size: 1 << 30})
}

func (s *store) prune(argv []string) {
	named := map[string]bool{}
	for _, a := range argv {
		if id, ok := strings.CutPrefix(a, "id=="); ok {
			named[id] = true
		}
	}
	parents := map[string]bool{}
	for _, r := range s.records {
		for _, p := range r.Parents {
			parents[p] = true
		}
	}
	s.records = slices.DeleteFunc(s.records, func(r buildplane.Record) bool { return named[r.ID] && !parents[r.ID] })
}

type keeperFixture struct {
	*buildplane.Keeper
	fake  *fakedocker.Fake
	store *store
	disk  *fakeDisk
	dir   string
	now   time.Time
	open  map[string]bool
	known bool
}

func newKeeper(t *testing.T) *keeperFixture {
	t.Helper()
	f := &keeperFixture{fake: fakedocker.New(), store: &store{}, disk: &fakeDisk{free: 1 << 40}, dir: t.TempDir(),
		now: time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC), open: map[string]bool{}, known: true}
	d := f.fake.Docker(time.Minute)
	p, err := buildplane.NewPlane("r1", d, nil, settings.Buildkit{Image: settings.DefaultBuildkitImage}, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.fake.AnswerFor("network-inspect", "qits-system-runner-build-r1", 0, "bridge\n", "")
	f.fake.AnswerFor("inspect", kBuilder, 0, p.StampWith(nil)+"|running\n", "")
	f.fake.Func(func(argv []string) (fakedocker.Answer, bool) {
		line := strings.Join(argv, " ")
		f.store.mu.Lock()
		defer f.store.mu.Unlock()
		switch {
		case strings.Contains(line, "buildctl du"):
			if f.store.broken {
				return fakedocker.Answer{Code: 1, Err: "connection refused"}, true
			}
			b, _ := json.Marshal(f.store.records)
			return fakedocker.Answer{Out: string(b)}, true
		case strings.Contains(line, "buildctl prune"):
			f.store.prune(argv)
			return fakedocker.Answer{}, true
		case strings.Contains(line, "network=qits-system-runner-build-r1"):
			return fakedocker.Answer{Out: strings.Join(append(f.store.users, kBuilder), "\n")}, true
		}
		return fakedocker.Answer{}, false
	})
	f.restart(p, t)
	return f
}

func (f *keeperFixture) restart(p *buildplane.Plane, t *testing.T) {
	t.Helper()
	f.Keeper = buildplane.NewKeeper(f.fake.Docker(time.Minute), func() *buildplane.Plane { return p }, f.dir, f.disk, 20<<30,
		func() time.Time { return f.now }, nil)
	f.UseRequests(func(r string) (bool, bool) { return f.open[r], f.known })
}

func (f *keeperFixture) same(t *testing.T, what string, want ...string) {
	t.Helper()
	if got := f.store.ids(); !slices.Equal(got, want) {
		t.Fatalf("%s: the store holds %v, want %v", what, got, want)
	}
}

// build is one whole build of image for request, whose layer lies on the base.
func (f *keeperFixture) build(t *testing.T, exec, request, image, layer string) {
	t.Helper()
	f.open[request] = true
	f.now = f.now.Add(time.Minute)
	if address, why := f.Begin(context.Background(), exec, request, image, lease1); address != "tcp://"+kBuilder+":1234" {
		t.Fatalf("%q %s", address, why)
	}
	f.store.add(layer, "[build 2/2] RUN make", f.now.Add(time.Second), "golang01")
	f.now = f.now.Add(time.Minute)
	f.End(context.Background(), exec)
}

func TestABuildsLayersStayWhileItsRequestIsOpenAndTheLatestAfterThat(t *testing.T) {
	f := newKeeper(t)
	f.store.add("golang01", "pulled from registry.qits.example/hub/library/golang:1.27@sha256:a", f.now)
	f.store.add("alpine01", "pulled from docker.io/library/alpine:3.1@sha256:b", f.now)
	f.build(t, "l1/s1", "rel-1", "svc", "layer001")
	f.same(t, "without pins nothing goes", "golang01", "alpine01", "layer001")
	f.Pin([]string{"golang:1.27"})
	f.build(t, "l1/s2", "rel-2", "svc", "layer002")
	f.same(t, "both requests are open", "golang01", "layer001", "layer002")
	f.open["rel-1"], f.open["rel-2"] = false, false
	c := f.Clean(context.Background(), true)
	f.same(t, "a dry run", "golang01", "layer001", "layer002")
	if c.Deleted != 1 || c.Kept != 2 || c.Bytes != 1<<30 {
		t.Fatalf("%+v", c)
	}
	f.Clean(context.Background(), false)
	f.same(t, "both requests ended", "golang01", "layer002")
	f.Pin(nil)
	f.Clean(context.Background(), false)
	f.same(t, "empty pins change nothing", "golang01", "layer002")
	left := 0
	for _, call := range f.fake.Joined() {
		if strings.HasPrefix(call, "network disconnect ") {
			left++
		}
	}
	if left != 2 {
		t.Fatal("the container stays on the build network")
	}
}

func TestALayerListedOnlyAfterTheBuildEndedStays(t *testing.T) {
	f := newKeeper(t)
	f.Pin([]string{"golang:1.27"})
	f.build(t, "l1/s1", "rel-1", "svc", "layer001")
	f.store.add("late0001", "x", f.now.Add(-time.Second))
	f.store.add("other001", "x", f.now.Add(time.Second))
	f.Clean(context.Background(), false)
	f.same(t, "a cancelled build", "layer001", "late0001")
}

func TestADeletedStackGoesFromItsTop(t *testing.T) {
	f := newKeeper(t)
	f.store.add("bottom01", "a", f.now)
	f.store.add("middle01", "b", f.now, "bottom01")
	f.store.add("top00001", "c", f.now, "middle01")
	f.Pin([]string{"x:1"})
	f.Clean(context.Background(), false)
	f.same(t, "an unpinned stack")
}

func TestNothingIsDeletedOnAnIncompletePicture(t *testing.T) {
	for name, break_ := range map[string]func(f *keeperFixture){
		"no estate yet":             func(f *keeperFixture) { f.known = false },
		"the builder does not list": func(f *keeperFixture) { f.store.broken = true },
		"a stranger builds":         func(f *keeperFixture) { f.store.users = []string{"qits-system-runner-lease-x-r1"} },
		"no pins":                   func(f *keeperFixture) {},
	} {
		t.Run(name, func(t *testing.T) {
			f := newKeeper(t)
			f.build(t, "l1/s1", "rel-1", "svc", "layer001")
			f.open["rel-1"] = false
			f.store.add("orphan01", "x", f.now.Add(-time.Hour))
			if name != "no pins" {
				f.Pin([]string{"golang:1.27"})
			}
			break_(f)
			f.Clean(context.Background(), false)
			f.same(t, name, "layer001", "orphan01")
		})
	}
}

func TestARunningBuildAndARestartOfTheRunnerKeepTheLayers(t *testing.T) {
	f := newKeeper(t)
	f.Pin([]string{"golang:1.27"})
	f.open["rel-1"] = true
	f.store.add("before01", "x", f.now.Add(-time.Hour))
	if a, why := f.Begin(context.Background(), "l1/s1", "rel-1", "svc", lease1); a == "" {
		t.Fatal(why)
	}
	f.store.add("running1", "y", f.now.Add(time.Second))
	p, _ := buildplane.NewPlane("r1", f.fake.Docker(time.Minute), nil, settings.Buildkit{Image: settings.DefaultBuildkitImage}, 1, nil)
	f.restart(p, t)
	if !f.Runs("l1/s1") {
		t.Fatal("the build is forgotten")
	}
	f.Clean(context.Background(), false)
	f.same(t, "a build runs", "running1")
	f.End(context.Background(), "l1/s1")
	f.End(context.Background(), "l1/s1")
	f.same(t, "it ended", "running1")
}

func TestABuildWhoseContainerWentKeepsOnlyWhatItUsed(t *testing.T) {
	f := newKeeper(t)
	f.Pin([]string{"golang:1.27"})
	f.open["rel-1"] = true
	if a, why := f.Begin(context.Background(), "l1/s1", "rel-1", "svc", lease1); a == "" {
		t.Fatal(why)
	}
	f.store.add("used0001", "x", f.now)
	f.now = f.now.Add(time.Hour)
	f.Clean(context.Background(), false)
	f.now = f.now.Add(time.Second)
	f.store.add("later001", "x", f.now)
	f.Clean(context.Background(), false)
	f.same(t, "its container went", "used0001")
	if f.Runs("l1/s1") {
		t.Fatal("it still counts as running")
	}
}

func TestACommandAskedForAgainKeepsItsRecord(t *testing.T) {
	f := newKeeper(t)
	f.Pin([]string{"golang:1.27"})
	f.build(t, "l1/s1", "rel-1", "svc", "layer001")
	if a, why := f.Begin(context.Background(), "l1/s1", "rel-1", "svc", lease1); a != "" || why == "" {
		t.Fatalf("%q %q", a, why)
	}
	f.Clean(context.Background(), false)
	f.same(t, "asked again", "layer001")
}

func TestABuildWaitsForRoomOnTheDiskAndCleansFirst(t *testing.T) {
	f := newKeeper(t)
	f.Pin([]string{"golang:1.27"})
	f.store.add("golang01", "pulled from docker.io/library/golang:1.27@sha256:a", f.now)
	f.store.add("orphan01", "x", f.now)
	if why := f.Refusal(context.Background()); why != "" {
		t.Fatal(why)
	}
	f.same(t, "there is room", "golang01", "orphan01")
	f.disk.free = 1 << 30
	if why := f.Refusal(context.Background()); !strings.Contains(why, "1.0 GiB free") {
		t.Fatal(why)
	}
	for until := time.Now().Add(5 * time.Second); len(f.store.ids()) > 1 && time.Now().Before(until); {
		time.Sleep(5 * time.Millisecond)
	}
	f.same(t, "the pinned one stays though the disk is short", "golang01")
}

func TestABuilderThatCannotComeUpLeavesTheBuildToItsRequest(t *testing.T) {
	f := newKeeper(t)
	f.fake.AnswerFor("network-connect", lease1, 1, "", "no such network")
	if a, why := f.Begin(context.Background(), "l1/s1", "rel-1", "svc", lease1); a != "" || why == "" || f.Runs("l1/s1") {
		t.Fatalf("%q %q", a, why)
	}
}

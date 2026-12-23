package housekeeping

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// The area as the dispatcher drives it: the schedule (Java: the toolkit's
// Housekeeping), the estate's reconcile of leftovers (qits-4386), the purges,
// and that nothing here holds a lease lane.

// --- the schedule -------------------------------------------------------------------------------

type pass struct {
	name  string
	runs  chan struct{}
	block chan struct{}
	err   error
	boom  bool
	mu    sync.Mutex
	order *[]string
}

func (p *pass) Name() string { return p.name }
func (p *pass) Run(context.Context) error {
	p.mu.Lock()
	if p.order != nil {
		*p.order = append(*p.order, p.name)
	}
	p.mu.Unlock()
	if p.runs != nil {
		p.runs <- struct{}{}
	}
	if p.block != nil {
		<-p.block
	}
	if p.boom {
		panic("boom")
	}
	return p.err
}

func within(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal(what)
	}
}

func TestStartReturnsAtOnceAndThePassRunsOnItsOwnGoroutine(t *testing.T) {
	p := &pass{name: "slow", runs: make(chan struct{}, 4), block: make(chan struct{})}
	s := NewSchedule([]runner.HousekeepingPass{p}, time.Hour, nil)
	returned := make(chan struct{})
	go func() { s.Start(ctx); close(returned) }()
	within(t, returned, "Start blocked on the pass")
	within(t, p.runs, "the first pass runs at start")
	s.Stop()
	close(p.block)
	equal(t, true, s.Wait(5*time.Second), "the schedule ends after the pass in flight")
}

func TestAFailedOrPanickingPassIsLoggedAndTheNextOneRuns(t *testing.T) {
	var order []string
	a := &pass{name: "fails", err: errors.New("nope"), order: &order}
	b := &pass{name: "panics", boom: true, order: &order}
	c := &pass{name: "last", order: &order, runs: make(chan struct{}, 1)}
	s := NewSchedule([]runner.HousekeepingPass{a, b, c}, time.Hour, nil)
	s.Start(ctx)
	within(t, c.runs, "the last pass ran")
	s.Stop()
	s.Wait(5 * time.Second)
	equalSlices(t, []string{"fails", "panics", "last"}, order)
}

func TestThePassesRepeatAfterTheIntervalAndStopEndsThem(t *testing.T) {
	p := &pass{name: "p", runs: make(chan struct{}, 8)}
	s := NewSchedule([]runner.HousekeepingPass{p}, 10*time.Millisecond, nil)
	s.Start(ctx)
	within(t, p.runs, "first")
	within(t, p.runs, "second, after the interval")
	s.Stop()
	equal(t, true, s.Wait(5*time.Second))
	n := len(p.runs)
	time.Sleep(30 * time.Millisecond)
	equal(t, n, len(p.runs), "no pass after Stop")
}

func TestStopBeforeStartRunsNothingAndAStoppedPassStartsNoNextStep(t *testing.T) {
	p := &pass{name: "p", runs: make(chan struct{}, 1)}
	s := NewSchedule([]runner.HousekeepingPass{p}, time.Hour, nil)
	s.Stop()
	s.Start(ctx)
	equal(t, true, s.Wait(time.Second))
	equal(t, 0, len(p.runs))

	first := &pass{name: "first", runs: make(chan struct{}, 1), block: make(chan struct{})}
	second := &pass{name: "second", runs: make(chan struct{}, 1)}
	s2 := NewSchedule([]runner.HousekeepingPass{first, second}, time.Hour, nil)
	s2.Start(ctx)
	within(t, first.runs, "first")
	s2.Stop()
	close(first.block)
	s2.Wait(5 * time.Second)
	equal(t, 0, len(second.runs), "stopping starts no next pass")
}

func TestTheDefaultIntervalIsSixHours(t *testing.T) {
	equal(t, 6*time.Hour, DefaultInterval)
	equal(t, 6*time.Hour, NewSchedule(nil, 0, nil).interval)
}

// --- the area -----------------------------------------------------------------------------------

type areaFixture struct {
	fake  *fakeDocker
	area  *Area
	mu    sync.Mutex
	kicks [][]runner.LeaseID
	now   time.Time
}

type workVolumes struct {
	mu       sync.Mutex
	of       map[string]string
	released []string
}

func (w *workVolumes) WorkVolumeOf(e protocol.LeaseEntry) (string, bool) {
	v, ok := w.of[e.LeaseID]
	return v, ok
}

func (w *workVolumes) ReleaseWorkPurged(_ context.Context, key string) {
	w.mu.Lock()
	w.released = append(w.released, key)
	w.mu.Unlock()
}

func newAreaFixture(passes []runner.HousekeepingPass, o Options) *areaFixture {
	f := &areaFixture{fake: newFake(), now: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)}
	env := runner.Env{
		Settings: settings.Settings{RunnerID: "r1"},
		Runner:   settings.Runner{HostCleanup: settings.DefaultHostCleanup},
		Docker:   f.fake.docker(),
		Now:      func() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.now },
		Kick: func(ids ...runner.LeaseID) {
			f.mu.Lock()
			f.kicks = append(f.kicks, ids)
			f.mu.Unlock()
		},
	}
	if o.Self == nil {
		o.Self = ptr("")
	}
	if o.Interval == 0 {
		o.Interval = time.Hour
	}
	f.area = New(env, passes, o)
	return f
}

func (f *areaFixture) advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

const leftoverListing = "docker ps -a --filter label=qits.system.runner=r1 --format {{.ID}}|{{.Label \"qits.system.runner.lease\"}}|{{.Label \"qits.system.runner.keeper\"}}"

func TestThePassesRunInOrderOwnFirstTheOtherAreasNextTheHostCleanupLast(t *testing.T) {
	var order []string
	other := &pass{name: "lease-images", order: &order, runs: make(chan struct{}, 1)}
	f := newAreaFixture([]runner.HousekeepingPass{other}, Options{})
	names := []string{}
	for _, p := range f.area.schedule.Passes() {
		names = append(names, p.Name())
	}
	equalSlices(t, []string{"runner-images", "dangling-images", "lease-images", "host-cleanup"}, names)
}

func TestTheScheduledPassFollowsTheEstatesScope(t *testing.T) {
	f := newAreaFixture(nil, Options{})
	f.fake.answer("docker volume ls", "")
	f.area.HostCleanup(ctx, nil)
	f.area.schedule.Pass(ctx)
	equal(t, 0, len(f.fake.starting("docker volume ls")), "OWN: no volume is looked at")
	equal(t, 1, len(f.fake.starting("docker image prune -f")))
	equal(t, 1, len(f.fake.starting("docker builder prune")))
	equal(t, 0, len(f.fake.starting("docker image rm")), "never a tagged image on schedule")

	f.fake.clear()
	f.area.HostCleanup(ctx, ptr(protocol.HostCleanupNode))
	f.area.schedule.Pass(ctx)
	equal(t, 1, len(f.fake.starting("docker volume ls --filter dangling=true")), "NODE: the anonymous volumes too")
	equal(t, 1, len(f.fake.starting("docker ps -a --filter name=buildx_buildkit_")), "NODE: every builder")
}

func TestReconcileHandsUnlistedLeasesToTheirLanesAndNeverKicksAll(t *testing.T) {
	f := newAreaFixture(nil, Options{})
	f.fake.answer(leftoverListing, "c1|l1\nc2|l2\nc3|l3\n")
	equal(t, true, f.area.Reconcile(ctx, []runner.LeaseID{"l2"}) == nil)
	f.area.left.wait()
	equal(t, 1, len(f.kicks))
	equalSlices(t, []runner.LeaseID{"l1", "l3"}, f.kicks[0])
	equal(t, 0, len(f.fake.starting("docker rm")), "a lease's container goes through its own lane")

	f.fake.answer(leftoverListing, "c2|l2\n")
	f.area.Reconcile(ctx, []runner.LeaseID{"l2"})
	f.area.left.wait()
	equal(t, 1, len(f.kicks), "nothing unlisted: no kick, never an empty one")
}

func TestAHelperLeftBehindIsRemovedByLabelOnceItOutstaysTheStrayWindow(t *testing.T) {
	f := newAreaFixture(nil, Options{})
	f.fake.answer(leftoverListing, "helper1|\nc2|l2\n")
	f.fake.answer("docker logs --tail 200 helper1", "last words\n")
	f.fake.answer("docker rm -f", "")
	f.area.Reconcile(ctx, []runner.LeaseID{"l2"})
	f.area.left.wait()
	equal(t, 0, len(f.fake.starting("docker rm")), "first seen: a helper may still be working")

	f.advance(StrayAfter - time.Second)
	f.area.Reconcile(ctx, []runner.LeaseID{"l2"})
	f.area.left.wait()
	equal(t, 0, len(f.fake.starting("docker rm")), "inside the window")

	f.advance(2 * time.Second)
	f.area.Reconcile(ctx, []runner.LeaseID{"l2"})
	f.area.left.wait()
	equalSlices(t, []string{"docker logs --tail 200 helper1", "docker rm -f helper1"},
		append(f.fake.starting("docker logs"), f.fake.starting("docker rm")...), "its output first, then by id")
}

// qits-5028: the release work keeper belongs to no lease and stands for good;
// it is no helper left behind, however long it is seen.
func TestAStandingKeeperIsNeverTakenForAHelperLeftBehind(t *testing.T) {
	f := newAreaFixture(nil, Options{})
	f.fake.answer(leftoverListing, "keeper1||release-work\nhelper1||\n")
	f.fake.answer("docker logs --tail 200 helper1", "")
	f.fake.answer("docker rm -f", "")
	f.area.Reconcile(ctx, nil)
	f.area.left.wait()
	f.advance(StrayAfter + time.Minute)
	f.area.Reconcile(ctx, nil)
	f.area.left.wait()
	equalSlices(t, []string{"docker rm -f helper1"}, f.fake.starting("docker rm"), "the helper goes, the keeper stays")
	equal(t, 0, len(f.kicks))
}

func TestAHelperThatGoesByItselfIsForgottenAndAListingFailureRemovesNothing(t *testing.T) {
	f := newAreaFixture(nil, Options{})
	f.fake.answer(leftoverListing, "helper1|\n")
	f.area.Reconcile(ctx, nil)
	f.area.left.wait()
	f.fake.answer(leftoverListing, "")
	f.advance(StrayAfter + time.Minute)
	f.area.Reconcile(ctx, nil)
	f.area.left.wait()
	f.fake.answer(leftoverListing, "helper1|\n")
	f.area.Reconcile(ctx, nil)
	f.area.left.wait()
	equal(t, 0, len(f.fake.starting("docker rm")), "a container seen again is seen anew")

	f.fake.answerWith(leftoverListing, 1, "", "Cannot connect")
	f.advance(StrayAfter + time.Minute)
	f.area.Reconcile(ctx, nil)
	f.area.left.wait()
	equal(t, 0, len(f.fake.starting("docker rm")))
	equal(t, 0, len(f.kicks))
}

func TestTheStrayWindowIsAtLeastTwiceTheDockerDeadline(t *testing.T) {
	d := runner.NewFakeDocker("docker", 20*time.Minute, newFake().run)
	l := newLeftovers(NewOwnResources("r1", d, nil), d, discard(), time.Now, nil, func() bool { return false })
	equal(t, 40*time.Minute, l.strayFor)
}

func TestReconcileAfterStopDoesNothing(t *testing.T) {
	f := newAreaFixture(nil, Options{})
	f.area.Stop()
	f.area.Reconcile(ctx, nil)
	f.area.left.wait()
	equal(t, 0, len(f.fake.lines()))
}

// --- purges -------------------------------------------------------------------------------------

func TestTheWorkVolumeNamesAreReadAsTheLeasesAreaWritesThem(t *testing.T) {
	key, ok := WorkKeyOf("r1", "qits-system-runner-work-ws-42-r1")
	equal(t, true, ok)
	equal(t, "ws-42", key)
	_, ok = WorkKeyOf("r1", "qits-system-runner-work-rel-abc-git-r1")
	equal(t, false, ok, "a release's git store is not a work volume")
	_, ok = WorkKeyOf("r1", "qits-system-runner-work-ws-42-r2")
	equal(t, false, ok, "another runner's")
	_, ok = WorkKeyOf("r1", "qits-system-runner-work--r1")
	equal(t, false, ok)
	equal(t, true, Purgeable("qits-workspaces-runner-ws-5053-8d45fd1d"))
	equal(t, true, Purgeable("qits-projects-desk-runner-desk-0b5b9d3e-6f0e-4a59-9f0e-123456789abc-8d45fd1d"))
	equal(t, false, Purgeable("postgres-data"))
}

func TestAPurgeRemovesWorkVolumesRefusesOthersAndKeepsOneARunningLeaseMounts(t *testing.T) {
	wv := &workVolumes{of: map[string]string{"l1": "qits-system-runner-work-ws-1-r1"}}
	f := newAreaFixture(nil, Options{WorkVolumes: wv})
	f.fake.answer("docker volume rm", "")
	f.fake.answerWith("docker volume rm qits-system-runner-work-ws-3-r1", 1, "", "Error response from daemon: get qits-system-runner-work-ws-3-r1: no such volume")
	e := protocol.Estate{
		Leases: []protocol.LeaseEntry{{LeaseID: "l1", Desired: protocol.DesiredRunning}},
		Purges: []string{
			"qits-system-runner-work-ws-1-r1", "qits-system-runner-work-ws-2-r1", "postgres-data",
			"qits-system-runner-work-rel-9-r1", "qits-system-runner-work-ws-3-r1", "qits-workspaces-runner-ws-5053-8d45fd1d",
		},
	}
	equal(t, true, f.area.Purge(ctx, e) == nil)
	equalSlices(t, []string{
		"docker volume rm qits-system-runner-work-ws-2-r1",
		"docker volume rm qits-system-runner-work-rel-9-r1",
		"docker volume rm qits-system-runner-work-ws-3-r1",
		"docker volume rm qits-workspaces-runner-ws-5053-8d45fd1d",
	}, f.fake.lines())
	equalSlices(t, []string{"rel-9"}, wv.released, "a release's work goes after its volume")
}

func TestAPurgeWithoutTheLeasesAreasWorkVolumesPurgesNothingAndSaysSo(t *testing.T) {
	f := newAreaFixture(nil, Options{})
	err := f.area.Purge(ctx, protocol.Estate{Purges: []string{"qits-system-runner-work-ws-2-r1"}})
	equal(t, true, errors.Is(err, ErrNoWorkVolumes))
	equal(t, 0, len(f.fake.lines()))
	equal(t, true, f.area.Purge(ctx, protocol.Estate{}) == nil, "nothing to purge is no error")
}

func TestTheProtectedImagesAreTheEstatesTheBuildersAndTheOptions(t *testing.T) {
	f := newAreaFixture(nil, Options{ProtectedImages: func() []string { return []string{"mirror:1"} }})
	f.area.env.Runner.Buildkit.Image = "moby/buildkit:v0.18"
	_ = f.area.Purge(ctx, protocol.Estate{
		Leases:     []protocol.LeaseEntry{{LeaseID: "l1", Spec: &protocol.LeaseSpec{Image: "app:1"}}},
		WarmImages: []string{" warm:2 "},
	})
	equalSlices(t, []string{"app:1", "warm:2", "moby/buildkit:v0.18", "mirror:1"}, f.area.protectedImages(ctx))
}

func TestBusyFollowsTheNewestEstateUnlessTheWiringSaysOtherwise(t *testing.T) {
	f := newAreaFixture(nil, Options{})
	equal(t, false, f.area.buildRunning())
	_ = f.area.Purge(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{{LeaseID: "b", SlotType: protocol.SlotImageBuild, Desired: protocol.DesiredRunning}}})
	equal(t, true, f.area.buildRunning())
	g := newAreaFixture(nil, Options{BuildRunning: func() bool { return false }})
	_ = g.area.Purge(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{{LeaseID: "b", SlotType: protocol.SlotImageBuild, Desired: protocol.DesiredRunning}}})
	equal(t, false, g.area.buildRunning())
}

func TestTheOwnBuilderIsTheRunningContainerUnderTheDerivedNameAndStampLabel(t *testing.T) {
	f := newAreaFixture(nil, Options{})
	f.fake.answer("docker ps --filter label=qits.system.runner.buildkitd", "qits-system-runner-buildkitd-r2\nqits-system-runner-buildkitd-r1\n")
	name, ok := f.area.runningBuilder(ctx)
	equal(t, true, ok)
	equal(t, "qits-system-runner-buildkitd-r1", name)
	equalSlices(t, []string{"docker ps --filter label=qits.system.runner.buildkitd --format {{.Names}}"}, f.fake.lines())
	f.fake.answer("docker ps --filter label=qits.system.runner.buildkitd", "qits-system-runner-buildkitd-r2\n")
	_, ok = f.area.runningBuilder(ctx)
	equal(t, false, ok)
}

// --- nothing here holds a lease lane ------------------------------------------------------------

func TestASlowDockerFrameHoldsNothingTheOtherCallsNeed(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 4)
	wv := &workVolumes{of: map[string]string{}}
	f := newAreaFixture(nil, Options{WorkVolumes: wv})
	f.fake.answer("docker volume rm", "")
	f.fake.before = func(argv []string) {
		line := strings.Join(argv, " ")
		if strings.HasPrefix(line, "docker ps -a --filter label=qits.system.runner=r1 --format {\"Command\"") ||
			strings.HasPrefix(line, "docker system df") || strings.HasPrefix(line, leftoverListing) {
			entered <- struct{}{}
			<-release
		}
	}
	defer close(release)

	frames := make(chan protocol.DockerResult, 2)
	go func() {
		frames <- f.area.Docker(ctx, protocol.Docker{RequestID: "a", Op: protocol.DockerListContainers})
	}()
	go func() { frames <- f.area.Docker(ctx, protocol.Docker{RequestID: "b", Op: protocol.DockerDiskUsage}) }()
	within(t, entered, "the listing is in docker")
	within(t, entered, "the disk usage is in docker")

	done := make(chan struct{})
	go func() {
		f.area.HostCleanup(ctx, ptr(protocol.HostCleanupNode))
		equal(t, true, f.area.Reconcile(ctx, []runner.LeaseID{"l1"}) == nil)
		_ = f.area.Usage(ctx)
		equal(t, true, f.area.Purge(ctx, protocol.Estate{Purges: []string{"qits-system-runner-work-ws-2-r1"}}) == nil)
		// another docker frame answers while two are stuck
		r := f.area.Docker(ctx, protocol.Docker{RequestID: "c", Op: protocol.DockerInspectContainer, Name: ptr("postgres")})
		equal(t, protocol.StatusNotFound, r.Status)
		close(done)
	}()
	within(t, done, "a node call or another frame waited on a stuck docker call")
	within(t, entered, "the reconcile's sweep runs on its own goroutine, stuck in docker, without holding the caller")
}

func TestADockerFrameThatPanicsIsFailedNotACrash(t *testing.T) {
	f := newAreaFixture(nil, Options{})
	f.fake.hook = func([]string) (docker.Separated, bool) { panic("docker exploded") }
	r := f.area.Docker(ctx, protocol.Docker{RequestID: "a", Op: protocol.DockerListContainers})
	equal(t, protocol.StatusFailed, r.Status)
	equal(t, "a", r.RequestID)
}

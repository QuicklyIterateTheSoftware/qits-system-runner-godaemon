package nodemirror_test

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Ported from NodeGitObjectsViewTest (qits-3545, qits-4030). The Java view
// read the configuration from a supplier; the Go area reads the one its last
// convergence was given, so a test sets it by converging (viewConfig) and
// forgets the calls that made.

const (
	viewImage = "registry.example:5000/qits/build-images/release-tools:1"
	held      = "/var/lib/qits-mirror-node/p-1/qits-ci-service.git/objects"
	objects   = "/qits-node-git/p-1/qits-ci-service.git/objects"
)

var repo = &protocol.LeaseRepository{ProjectID: "p-1", Name: "qits-ci-service"}

func newView(t *testing.T) *fixture {
	f := newFixture(t)
	f.fake.Answer("version", 0, "26.1.5+dfsg1\n", "")
	f.fake.AnswerFor("exec", held, 0, "", "")
	f.fake.AnswerFor("volume-inspect", stateVol, 0, stateVol+"\n", "")
	f.viewConfig(ptr(on()))
	return f
}

func ptr(m protocol.NodeMirror) *protocol.NodeMirror { return &m }

// viewConfig is the Java's config supplier: the area converges to m (absent mirror) and the calls are forgotten.
func (f *fixture) viewConfig(m *protocol.NodeMirror) {
	f.mirrorAbsent()
	f.converge(m, nil)
	f.fake.Reset()
}

func request(r *protocol.LeaseRepository) protocol.LeaseEntry {
	return protocol.LeaseEntry{LeaseID: "l1", SlotType: protocol.SlotRelease, Desired: protocol.DesiredRunning,
		Spec: &protocol.LeaseSpec{Image: viewImage}, SpecHash: p("h"), WorkVolume: p("rel-r1"), Repository: r}
}

func preparer() protocol.LeaseEntry {
	return protocol.LeaseEntry{LeaseID: "l2", SlotType: protocol.SlotRelease, Desired: protocol.DesiredRunning,
		Spec: &protocol.LeaseSpec{Image: viewImage}, SpecHash: p("h"), Role: p(protocol.RolePreparer), Repository: repo}
}

func none(t *testing.T, env map[string]string, views []docker.VolumeView, msg ...any) {
	t.Helper()
	truth(t, len(env) == 0 && len(views) == 0, append([]any{env, views}, msg...)...)
}

func TestARequestsLeaseGetsItsRepositorysObjectsAloneReadOnlyWhereThePreparerSeesThemToo(t *testing.T) {
	f := newView(t)

	env, views := f.a.GitObjects(slots.Release, request(repo))

	eq(t, []docker.VolumeView{docker.VolumeViewReadOnly(stateVol, "p-1/qits-ci-service.git/objects", objects)}, views)
	eq(t, "type=volume,source="+stateVol+",target="+objects+",readonly,volume-subpath=p-1/qits-ci-service.git/objects",
		views[0].Spelling())
	eq(t, map[string]string{"QITS_NODE_GIT_OBJECTS": objects}, env)
	truth(t, f.has("exec", mirrorName, "test", "-d", held), f.fake.Calls())
	truth(t, strings.HasPrefix(objects, protocol.NodeGitDir+"/"), "the same path below the preparer's whole mirror")
}

func TestARepositoryTheMirrorDoesNotHoldIsNotMounted(t *testing.T) {
	f := newView(t)
	f.fake.AnswerFor("exec", held, 1, "", "")

	env, views := f.a.GitObjects(slots.Release, request(repo))
	none(t, env, views)
}

func TestALeaseWithoutARepositoryOrWithGitOffGetsNothingAndAsksNothing(t *testing.T) {
	f := newView(t)
	env, views := f.a.GitObjects(slots.Release, request(nil))
	none(t, env, views)
	f.viewConfig(ptr(off()))
	env, views = f.a.GitObjects(slots.Release, request(repo))
	none(t, env, views)
	f.viewConfig(nil)
	env, views = f.a.GitObjects(slots.Release, request(repo))
	none(t, env, views)
	env, views = f.a.GitObjects(slots.Preparer, preparer())
	none(t, env, views)
	eq(t, 0, len(f.fake.CallsOf("exec")), f.fake.Calls())
}

func TestADockerOlderThan26CannotMountASubpathSoTheLeaseGetsNothing(t *testing.T) {
	f := newView(t)
	f.fake.Answer("version", 0, "25.0.3\n", "")

	env, views := f.a.GitObjects(slots.Release, request(repo))
	none(t, env, views)
	eq(t, 0, len(f.fake.CallsOf("exec")), "the mirror is not even asked")
	eq(t, 25, *f.a.Engine(t.Context()))
}

func TestADockerThatDoesNotSayItsVersionIsAskedAgainAtTheNextCreate(t *testing.T) {
	f := newView(t)
	f.fake.Answer("version", 1, "", "Cannot connect to the Docker daemon")
	env, views := f.a.GitObjects(slots.Release, request(repo))
	none(t, env, views)

	f.fake.Answer("version", 0, "29.7.2\n", "")
	_, views = f.a.GitObjects(slots.Release, request(repo))
	eq(t, 1, len(views))
	eq(t, 29, *f.a.Engine(t.Context()))
}

func TestThePreparerGetsTheWholeMirrorReadOnlyWhileGitIsOnAndItsVolumeIsThere(t *testing.T) {
	f := newView(t)

	env, views := f.a.GitObjects(slots.Preparer, preparer())

	eq(t, []docker.VolumeView{docker.VolumeViewReadOnly(stateVol, "", "/qits-node-git")}, views)
	eq(t, map[string]string{"QITS_NODE_GIT_MIRROR": "/qits-node-git"}, env)
	eq(t, 0, len(f.fake.CallsOf("exec")), "the preparer's mount names no repository")

	f.fake.AnswerFor("volume-inspect", stateVol, 1, "", "Error: No such volume: "+stateVol)
	env, views = f.a.GitObjects(slots.Preparer, preparer())
	none(t, env, views)
}

func TestADockerThatCannotSayWhetherTheVolumeIsThereGivesThePreparerNothing(t *testing.T) {
	f := newView(t)
	f.fake.AnswerFor("volume-inspect", stateVol, 1, "", "Cannot connect to the Docker daemon")

	env, views := f.a.GitObjects(slots.Preparer, preparer())
	none(t, env, views)
}

func TestNoOtherTypeEverSeesTheMirror(t *testing.T) {
	f := newView(t)
	for _, policy := range []*slots.Policy{slots.ImageBuild, slots.Workspace} {
		eq(t, slots.NodeGitNone, policy.NodeGitObjects(), policy.Name)
		env, views := f.a.GitObjects(policy, request(repo))
		none(t, env, views, policy.Name)
	}
	eq(t, slots.NodeGitRepository, slots.Release.NodeGitObjects())
	eq(t, slots.NodeGitWhole, slots.Preparer.NodeGitObjects())
	env, views := f.a.GitObjects(nil, request(repo))
	none(t, env, views, "no policy")
	eq(t, 0, len(f.fake.Calls()), f.fake.Calls())
}

// routed is the mirror healthy and its git routed for the leases, as a look does.
func (f *fixture) routed() {
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
	f.on(on())
}

// qits-4030: a release container that would see the mirror's objects waits while git is on and
// not routed yet, and is made once it is.
func TestAContainerThatWouldSeeTheMirrorsObjectsWaitsWhileGitIsNotRouted(t *testing.T) {
	f := newView(t)
	waits := f.a.GitWaits(slots.Release, request(repo))
	truth(t, strings.Contains(waits, "node mirror does not serve its git yet"), waits)
	truth(t, f.a.GitWaits(slots.Preparer, preparer()) != "")

	f.routed()

	eq(t, "", f.a.GitWaits(slots.Release, request(repo)))
	eq(t, "", f.a.GitWaits(slots.Preparer, preparer()))
}

func TestNothingWaitsThatWouldNotSeeTheMirrorsObjectsAnyway(t *testing.T) {
	f := newView(t)
	eq(t, "", f.a.GitWaits(slots.Release, request(nil)), "no repository")
	for _, policy := range []*slots.Policy{slots.ImageBuild, slots.Workspace} {
		eq(t, "", f.a.GitWaits(policy, request(repo)), policy.Name)
	}
	f.fake.Answer("version", 0, "25.0.3\n", "")
	eq(t, "", f.a.GitWaits(slots.Release, request(repo)), "docker 25")
	truth(t, f.a.GitWaits(slots.Preparer, preparer()) != "", "the whole mirror needs no subpath")
	f.viewConfig(ptr(off()))
	eq(t, "", f.a.GitWaits(slots.Release, request(repo)), "git off")
	eq(t, "", f.a.GitWaits(slots.Preparer, preparer()), "git off")
	f.viewConfig(nil)
	eq(t, "", f.a.GitWaits(slots.Preparer, preparer()), "no Ack")
}

// qits-4030: a lease that names a repository and gets no objects says why, every time.
func TestALeaseThatNamesARepositoryAndGetsNoObjectsSaysWhy(t *testing.T) {
	f := newView(t)
	f.viewConfig(ptr(off()))
	f.logs.reset()
	f.a.GitObjects(slots.Release, request(repo))
	f.viewConfig(ptr(on()))
	f.fake.Answer("version", 0, "25.0.3\n", "")
	f.a.GitObjects(slots.Release, request(repo))
	f.a.GitObjects(slots.Release, request(repo))

	var said []string
	for _, l := range f.logs.all() {
		if strings.Contains(l, "gives lease") {
			said = append(said, l)
		}
	}
	eq(t, []string{
		"INFO system-runner gives lease l1 no node git objects: the node mirror's git is off",
		"INFO system-runner gives lease l1 no node git objects: docker 25 cannot mount a volume subpath (26 or newer can)",
		"INFO system-runner gives lease l1 no node git objects: docker 25 cannot mount a volume subpath (26 or newer can)",
	}, said)
}

func TestTheMajorVersionIsReadOffDockersOwnSpelling(t *testing.T) {
	major := func(v string) any {
		if m := nodemirror.Major(v); m != nil {
			return *m
		}
		return nil
	}
	eq(t, 26, major("26.1.5+dfsg1"))
	eq(t, 29, major("29.7.2\n"))
	eq(t, 25, major("25"))
	eq(t, nil, major("")) // Java's null and "" are both Go's ""
	eq(t, nil, major("v26.1"))
	eq(t, nil, major("26a"))
	eq(t, nil, major("123456.1"))
}

// --- qits-4677: docker not answering is not a no -------------------------------------------------

// heldHang is the fake's hang key of the mirror's test -d.
var heldHang = "exec+" + fakedocker.Safe(held)

// asking is newView over a docker bounded by within, routed, asking again after 1 ms.
func asking(t *testing.T, within time.Duration) *fixture {
	f := newFixtureWithin(t, within)
	f.askAgain = time.Millisecond
	f.a = f.area()
	f.fake.Answer("version", 0, "26.1.5+dfsg1\n", "")
	f.fake.AnswerFor("exec", held, 0, "", "")
	f.fake.AnswerFor("volume-inspect", stateVol, 0, stateVol+"\n", "")
	f.viewConfig(ptr(on()))
	f.routed()
	f.fake.Reset()
	f.logs.reset()
	return f
}

func (f *fixture) said(level string) []string {
	var out []string
	for _, l := range f.logs.all() {
		if strings.HasPrefix(l, level+" ") && strings.Contains(l, "no node git") {
			out = append(out, l)
		}
	}
	return out
}

func TestATestThatTimedOutIsAskedAgainBeforeTheLeaseIsMade(t *testing.T) {
	f := asking(t, 50*time.Millisecond)
	f.fake.Hang(heldHang, time.Second)

	waits := f.a.GitWaits(slots.Release, request(repo))
	eq(t, "docker did not answer whether the node mirror holds p-1/qits-ci-service; it is asked again", waits)
	waitFor(t, "the lease kicked again", func() bool { return len(f.kicks()) > 0 })
	eq(t, []runner.LeaseID{"l1"}, f.kicks())

	f.fake.Hang(heldHang, 0)
	eq(t, "", f.a.GitWaits(slots.Release, request(repo)))
	env, views := f.a.GitObjects(slots.Release, request(repo))
	eq(t, 1, len(views))
	eq(t, map[string]string{"QITS_NODE_GIT_OBJECTS": objects}, env)
	eq(t, 2, len(f.fake.CallsOf("exec")), "GitObjects takes the answer GitWaits got")
	eq(t, 0, len(f.said("WARN"))+len(f.said("INFO")), f.logs.all())
}

func TestACleanExit1OfTestIsANoAndIsNotAskedAgain(t *testing.T) {
	f := asking(t, deadline)
	f.fake.AnswerFor("exec", held, 1, "", "")

	eq(t, "", f.a.GitWaits(slots.Release, request(repo)))
	env, views := f.a.GitObjects(slots.Release, request(repo))
	none(t, env, views)
	eq(t, 1, len(f.fake.CallsOf("exec")), f.fake.Calls())
	eq(t, 0, len(f.kicks()))
	eq(t, []string{"INFO system-runner gives lease l1 no node git objects: the mirror does not hold p-1/qits-ci-service"},
		f.said("INFO"))
	eq(t, 0, len(f.said("WARN")))
}

func TestThreeUnansweredAttemptsGiveNoMountAndAWarn(t *testing.T) {
	f := asking(t, 50*time.Millisecond)
	// exit 1 with docker's words, another exit, a timeout: none is test -d's no
	f.fake.AnswerFor("exec", held, 1, "", "Error response from daemon: container is restarting")
	truth(t, f.a.GitWaits(slots.Release, request(repo)) != "", "exit 1 with stderr")
	f.fake.AnswerFor("exec", held, 126, "", "")
	truth(t, f.a.GitWaits(slots.Release, request(repo)) != "", "exit 126")
	f.fake.Hang(heldHang, time.Second)
	eq(t, "", f.a.GitWaits(slots.Release, request(repo)), "the third attempt is the last")
	f.fake.Hang(heldHang, 0)

	env, views := f.a.GitObjects(slots.Release, request(repo))
	none(t, env, views)
	eq(t, 3, len(f.fake.CallsOf("exec")), f.fake.Calls())
	eq(t, []string{"WARN system-runner gives lease l1 no node git objects: docker did not answer whether the node" +
		" mirror holds p-1/qits-ci-service in 3 attempts"}, f.said("WARN"))
	eq(t, 0, len(f.said("INFO")))

	// the next create asks afresh: nothing of this one is remembered
	f.fake.AnswerFor("exec", held, 0, "", "")
	eq(t, "", f.a.GitWaits(slots.Release, request(repo)))
	_, views = f.a.GitObjects(slots.Release, request(repo))
	eq(t, 1, len(views))
}

func TestAYesIsNotRememberedAcrossLeases(t *testing.T) {
	f := asking(t, deadline)
	eq(t, "", f.a.GitWaits(slots.Release, request(repo)))
	_, views := f.a.GitObjects(slots.Release, request(repo))
	eq(t, 1, len(views))

	f.fake.AnswerFor("exec", held, 1, "", "") // a reset removed it
	eq(t, "", f.a.GitWaits(slots.Release, request(repo)))
	env, views := f.a.GitObjects(slots.Release, request(repo))
	none(t, env, views)
}

func TestAnUnansweredVersionProbeIsAskedAgainWithinTheSameLease(t *testing.T) {
	f := asking(t, deadline)
	f.fake.Answer("version", 1, "", "Cannot connect to the Docker daemon")

	eq(t, "docker did not answer which version it is; it is asked again", f.a.GitWaits(slots.Release, request(repo)))
	f.fake.Answer("version", 0, "what\n", "")
	truth(t, f.a.GitWaits(slots.Release, request(repo)) != "", "a version that is none is no answer")
	f.fake.Answer("version", 0, "27.0.1\n", "")
	eq(t, "", f.a.GitWaits(slots.Release, request(repo)))

	_, views := f.a.GitObjects(slots.Release, request(repo))
	eq(t, 1, len(views))
	eq(t, 3, len(f.fake.CallsOf("version")), f.fake.Calls())
	eq(t, 1, len(f.fake.CallsOf("exec")), "the mirror is asked once docker said its version")
	eq(t, 27, *f.a.Engine(t.Context()), "a known version is kept")
}

func TestAnInspectThatCannotSayWhetherTheStateVolumeIsThereIsAskedAgain(t *testing.T) {
	f := asking(t, deadline)
	f.fake.AnswerFor("volume-inspect", stateVol, 1, "", "Cannot connect to the Docker daemon")

	waits := f.a.GitWaits(slots.Preparer, preparer())
	eq(t, "docker did not answer whether "+stateVol+" is there; it is asked again", waits)
	waitFor(t, "the preparer kicked again", func() bool { return len(f.kicks()) > 0 })
	eq(t, []runner.LeaseID{"l2"}, f.kicks())

	f.fake.AnswerFor("volume-inspect", stateVol, 0, stateVol+"\n", "")
	eq(t, "", f.a.GitWaits(slots.Preparer, preparer()))
	env, views := f.a.GitObjects(slots.Preparer, preparer())
	eq(t, []docker.VolumeView{docker.VolumeViewReadOnly(stateVol, "", "/qits-node-git")}, views)
	eq(t, map[string]string{"QITS_NODE_GIT_MIRROR": "/qits-node-git"}, env)

	// docker's own no is not asked again
	f.fake.AnswerFor("volume-inspect", stateVol, 1, "", "Error: No such volume: "+stateVol)
	eq(t, "", f.a.GitWaits(slots.Preparer, preparer()))
	env, views = f.a.GitObjects(slots.Preparer, preparer())
	none(t, env, views)
	eq(t, 4, len(f.fake.CallsOf("volume")), "that of before is asked for too", f.fake.Calls())
	eq(t, []string{"INFO system-runner gives the preparer l2 no node git mirror: " + stateVol + " is not there yet"},
		f.said("INFO"))
}

func TestOneLeasesAttemptsStayWithinSeconds(t *testing.T) {
	truth(t, nodemirror.AskAttempts*nodemirror.AskDeadline+(nodemirror.AskAttempts-1)*nodemirror.AskAgainAfter <=
		nodemirror.AskWithin, "three calls that time out, and the kicks between them, fit the bound")
	truth(t, nodemirror.AskWithin <= 30*time.Second)

	f := asking(t, deadline)
	start := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	f.clock = start
	f.fake.AnswerFor("exec", held, 125, "", "Error response from daemon: No such container")
	truth(t, f.a.GitWaits(slots.Release, request(repo)) != "", "the first attempt")
	f.clock = start.Add(25 * time.Second) // a look that came late: one more would end past AskWithin
	eq(t, "", f.a.GitWaits(slots.Release, request(repo)), "past the bound")
	env, views := f.a.GitObjects(slots.Release, request(repo))
	none(t, env, views)
	eq(t, []string{"WARN system-runner gives lease l1 no node git objects: docker did not answer whether the node" +
		" mirror holds p-1/qits-ci-service in 2 attempts"}, f.said("WARN"))
}

func TestTestDsNoIsAnExit1InTimeWithNothingOnStderr(t *testing.T) {
	truth(t, nodemirror.Absent(runner.DockerResult{ExitCode: 1}))
	truth(t, nodemirror.Absent(runner.DockerResult{ExitCode: 1, Stderr: " \n"}))
	truth(t, !nodemirror.Absent(runner.DockerResult{ExitCode: 1, Stderr: "Error response from daemon"}))
	truth(t, !nodemirror.Absent(runner.DockerResult{ExitCode: -1, TimedOut: true}))
	truth(t, !nodemirror.Absent(runner.DockerResult{ExitCode: 1, TimedOut: true}))
	truth(t, !nodemirror.Absent(runner.DockerResult{ExitCode: 126}))
	truth(t, !nodemirror.Absent(runner.DockerResult{}))
}

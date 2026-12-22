package nodemirror_test

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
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
	for _, policy := range []*slots.Policy{slots.ImageBuild, slots.Workspace, slots.Desk} {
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
	for _, policy := range []*slots.Policy{slots.ImageBuild, slots.Workspace, slots.Desk} {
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

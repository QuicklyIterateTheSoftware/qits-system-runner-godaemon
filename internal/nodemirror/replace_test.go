package nodemirror_test

import (
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
)

// qits-5049: a replacement's image is on the node before the old mirror is touched.

const newImg = "registry.example:5000/qits/qits-mirror-node:2026.1203.1"

// node answers for the mirror's images and its container as docker would:
// what is pulled is here, what is created runs healthy, what is removed is gone.
type node struct {
	mu      sync.Mutex
	images  map[string]bool
	refusal string // why a pull fails; "" lets it work
	stamp   string // the running mirror's; "" is none
	status  string
}

func (n *node) answer(args []string) (fakedocker.Answer, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	last := args[len(args)-1]
	switch key := fakedocker.Key(args); {
	case key == "image-inspect" && !n.images[last]:
		return fakedocker.Answer{Code: 1, Err: "Error: No such image: " + last}, true
	case key == "image-inspect":
		return fakedocker.Answer{Out: "sha256:aaaa\n"}, true
	case key == "pull" && n.refusal != "":
		return fakedocker.Answer{Code: 1, Err: n.refusal}, true
	case key == "pull":
		n.images[last] = true
	case key == "inspect" && last == mirrorName && n.stamp == "":
		return fakedocker.Answer{Code: 1, Err: "Error: No such object: " + mirrorName}, true
	case key == "inspect" && last == mirrorName:
		return fakedocker.Answer{Out: n.stamp + "|" + n.status + "|healthy\n"}, true
	case key == "rm" && last == mirrorName:
		n.stamp = ""
	case key == "start" && last == mirrorName:
		n.status = "running"
	case key == "create":
		for _, a := range args {
			if s, ok := strings.CutPrefix(a, "qits.system.runner.mirror="); ok {
				n.stamp, n.status = s, "created"
			}
		}
	}
	return fakedocker.Answer{}, false
}

func (n *node) refuse(why string) {
	n.mu.Lock()
	n.refusal = why
	n.mu.Unlock()
}

func (n *node) runs() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.stamp
}

func (n *node) set(status string) {
	n.mu.Lock()
	n.status = status
	n.mu.Unlock()
}

// running is a node whose mirror runs on(), healthy and routed, and whose pulls fail.
func running(t *testing.T) (*fixture, *node) {
	t.Helper()
	f := newFixture(t)
	f.dockerPulls = true
	f.a = f.area()
	n := &node{images: map[string]bool{mirrorImg: true}, status: "running", refusal: "manifest unknown"}
	n.stamp = f.stamp(on(), gateway)
	f.fake.Func(n.answer)
	f.on(on())
	eq(t, routing, written(t, f.a.Written()))
	f.fake.Reset()
	f.logs.reset()
	return f, n
}

func bumped() protocol.NodeMirror {
	m := on()
	m.Image = p(newImg)
	return m
}

func (f *fixture) pulls() int { return len(f.fake.CallsOf("pull")) }

// pulled waits until n pulls began; ended, until the last one was answered too.
func (f *fixture) pulled(n int) {
	f.t.Helper()
	waitFor(f.t, "the pull", func() bool { return f.pulls() >= n })
}

func (f *fixture) ended(n int) {
	f.t.Helper()
	f.pulled(n)
	f.a.PullEnded()
}

func (f *fixture) logged(part string) int {
	n := 0
	for _, l := range f.logs.all() {
		if strings.Contains(l, part) {
			n++
		}
	}
	return n
}

// untouched is the old mirror running, routed and told to the leases as before.
func (f *fixture) untouched(n *node) {
	f.t.Helper()
	eq(f.t, f.stamp(on(), gateway), n.runs(), "the old mirror runs")
	for _, verb := range []string{"stop", "rm", "create", "run"} {
		eq(f.t, 0, len(f.fake.CallsOf(verb)), verb, f.fake.Calls())
	}
	eq(f.t, routing, written(f.t, f.a.Written()))
	eq(f.t, nodemirror.NodeGitURL(gateway), f.a.LeaseGit())
	eq(f.t, "", f.a.ReleaseWaits(), "release commands go on")
}

func TestAReplacementPullsThenUnroutesThenRemovesThenCreates(t *testing.T) {
	f, n := running(t)
	n.refuse("")

	f.on(bumped())
	f.ended(1)
	f.untouched(n)
	f.on(bumped())

	calls := f.since(0)
	pull := indexOf(calls, is("pull", newImg))
	unroute := indexOf(calls, emptied)
	stop := indexOf(calls, is("stop", "-t", "10", mirrorName))
	rm := indexOf(calls, is("rm", "-f", mirrorName))
	create := indexOf(calls, func(c []string) bool { return c[0] == "create" })
	truth(t, 0 <= pull && pull < unroute && unroute < stop && stop < rm && rm < create, calls)
	eq(t, 1, f.pulls())
	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, routing, written(t, f.a.Written()), "the new mirror is routed")
	eq(t, 0, f.logged("could not pull"), f.logs.all())
}

func TestAPullThatFailsKeepsTheOldMirrorSaysSoOncePerCauseAndIsTriedAtEveryLook(t *testing.T) {
	f, n := running(t)
	for i := 1; i <= 3; i++ {
		f.on(bumped())
		f.ended(i)
		f.untouched(n)
	}
	eq(t, 1, f.logged("pulls its node mirror's image "+newImg+"; the old mirror stays"), f.logs.all())
	eq(t, 1, f.logged("could not pull its node mirror's image "+newImg+", so the old mirror stays"), f.logs.all())

	// another cause is said, once, whatever port the runner's side had
	for i, port := range []string{"51234", "51299", "51300"} {
		n.refuse("read tcp 10.0.0.1:" + port + "->10.0.0.2:443: connection reset by peer; " + secret)
		f.on(bumped())
		f.ended(4 + i)
	}
	f.on(bumped())
	f.ended(7)
	eq(t, 1, f.logged("connection reset"), f.logs.all())
	eq(t, 2, f.logged("could not pull"), f.logs.all())
	f.untouched(n)

	// and it works in the end
	n.refuse("")
	f.on(bumped())
	f.ended(8)
	f.on(bumped())
	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, 1, f.logged("has its node mirror's image "+newImg+" now"), f.logs.all())
	eq(t, 0, f.logged(secret), "no secret is logged")
}

func TestAPullThatHangsHoldsUpNoLookAndOnlyOneRuns(t *testing.T) {
	f, n := running(t)
	f.fake.Hang("pull", time.Minute)
	for i := 0; i < 3; i++ {
		offlaneWithin(t, "a look", 2*time.Second, func() { f.on(bumped()) })
		f.pulled(1)
		f.untouched(n)
	}
	eq(t, 1, f.pulls())

	// the old mirror is looked at meanwhile: exited, it is unrouted and started, then routed again
	n.set("exited")
	offlaneWithin(t, "a look", 2*time.Second, func() { f.on(bumped()) })
	truth(t, f.has("start", mirrorName), f.fake.Calls())
	eq(t, 0, len(f.fake.CallsOf("rm")), f.fake.Calls())
	eq(t, routing, written(t, f.a.Written()))
}

func TestARollbackWhileTheImageIsPulledKeepsTheMirrorAndEndsThePull(t *testing.T) {
	f, n := running(t)
	f.fake.Hang("pull", time.Minute)
	f.on(bumped())
	f.pulled(1)

	offlaneWithin(t, "the rollback", 2*time.Second, func() { f.on(on()) })
	f.fake.Hang("pull", 0) // the pull has ended: nothing is taken of it
	f.on(on())

	f.untouched(n)
	eq(t, 1, f.pulls())
}

func TestOffWhileTheImageIsPulledRemovesTheMirrorAtOnce(t *testing.T) {
	f, n := running(t)
	f.fake.Hang("pull", time.Minute)
	f.on(bumped())
	f.pulled(1)

	offlaneWithin(t, "off", 2*time.Second, func() { f.on(off()) })

	eq(t, "", n.runs())
	eq(t, "", written(t, f.a.Written()))
	eq(t, "", f.a.LeaseGit())
	eq(t, 0, len(f.fake.CallsOf("create")))
}

func TestANewSecretWithTheImageThatRunsReplacesAtOnceEvenWhileAnotherImageIsPulled(t *testing.T) {
	f, n := running(t)
	f.fake.Hang("pull", time.Minute)
	f.on(bumped())
	f.pulled(1)
	rotated := on()
	rotated.ClientSecret = p("another-secret")

	offlaneWithin(t, "the new secret", 2*time.Second, func() { f.on(rotated) })

	eq(t, f.stamp(rotated, gateway), n.runs())
	eq(t, routing, written(t, f.a.Written()))
	eq(t, 1, f.pulls(), "the image was here")
}

func TestANewSecretWithTheImageThatIsPulledIsTakenWithoutASecondPull(t *testing.T) {
	f, n := running(t)
	f.fake.Hang("pull", time.Minute)
	f.on(bumped())
	f.pulled(1)
	rotated := bumped()
	rotated.ClientSecret = p("another-secret")
	f.on(rotated)
	f.untouched(n)

	n.refuse("")
	f.fake.Hang("pull", 0)
	f.ended(1)
	f.on(rotated)

	eq(t, 1, f.pulls())
	eq(t, f.stamp(rotated, gateway), n.runs(), "the newest state is made")
}

func TestAThirdImageWhileTheSecondIsPulledIsPulledInItsPlace(t *testing.T) {
	f, n := running(t)
	f.fake.Hang("pull+"+fakedocker.Safe(newImg), time.Minute)
	f.on(bumped())
	f.pulled(1)
	n.refuse("")
	third := on()
	third.Image = p(newImg + "-2")

	f.on(third)
	f.ended(2)
	f.on(third)

	eq(t, f.stamp(third, gateway), n.runs())
}

// A runner that restarted knows the old mirror by its stamp alone: it routes
// it, and the check names both stamps.
func TestARestartedRunnerRoutesTheOldMirrorWhileTheImageCannotBeHad(t *testing.T) {
	f, n := running(t)
	f.a = f.area()

	f.on(bumped())

	eq(t, f.stamp(on(), gateway), n.runs())
	eq(t, routing, written(t, f.a.Written()))
	eq(t, nodemirror.NodeGitURL(gateway), f.a.LeaseGit())
	m := bumped()
	r := f.check(&m)
	truth(t, r.OK)
	eq(t, any(f.stamp(on(), gateway)), r.Data["stamp"])
	eq(t, any(f.stamp(bumped(), gateway)), r.Data["configuredStamp"])
	eq(t, any("healthy"), r.Data["state"])
	eq(t, any("mirror"), r.Data["routing"])
}

// One pass docker does not answer is no reason to withdraw the kept mirror's routing.
func TestAnInspectThatFailsAtTheChangeKeepsTheOldMirrorsRouting(t *testing.T) {
	f, n := running(t)
	first := true
	f.fake.Func(func(args []string) (fakedocker.Answer, bool) {
		if fakedocker.Key(args) == "inspect" && first {
			first = false
			return fakedocker.Answer{Code: 1, Err: "Cannot connect to the Docker daemon"}, true
		}
		return fakedocker.Answer{}, false
	})

	f.on(bumped())

	truth(t, !first)
	f.untouched(n)
}

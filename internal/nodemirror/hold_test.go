package nodemirror_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
)

// qits-5199: a healthy mirror is not stopped under a release command.

const e1Runs = "exec e1 runs in lease l1"

// commands is the leases' answer: what runs, and what was marked.
type commands struct {
	mu   sync.Mutex
	busy string
	look func() // called at each Busy
	cuts []int  // how many docker calls there were at each Cut
	f    *fixture
}

func (c *commands) Busy(context.Context) string {
	c.mu.Lock()
	look, busy := c.look, c.busy
	c.mu.Unlock()
	if look != nil {
		look()
	}
	return busy
}

func (c *commands) Cut(context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cuts = append(c.cuts, len(c.f.fake.Calls()))
}

func (c *commands) set(busy string) { c.mu.Lock(); c.busy = busy; c.mu.Unlock() }

func (c *commands) looks(fn func()) { c.mu.Lock(); c.look = fn; c.mu.Unlock() }

func (f *fixture) goOn(d time.Duration) {
	f.mu.Lock()
	f.clock = f.clock.Add(d)
	f.mu.Unlock()
}

// busy is a node whose healthy mirror runs on() while e1 runs, and whose new images can be pulled.
func busy(t *testing.T) (*fixture, *node, *commands) {
	t.Helper()
	f, n := running(t)
	n.refuse("")
	f.mu.Lock()
	f.clock = time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC)
	f.mu.Unlock()
	c := &commands{busy: e1Runs, f: f}
	f.a.UseCommands(c)
	n.mu.Lock()
	n.images[newImg] = true
	n.mu.Unlock()
	return f, n, c
}

// holds is the old mirror running and routed as before, with new release commands refused.
func (f *fixture) holds(n *node) {
	f.t.Helper()
	eq(f.t, f.stamp(on(), gateway), n.runs(), "the old mirror runs")
	eq(f.t, 0, len(f.fake.CallsOf("stop")), f.fake.Calls())
	eq(f.t, routing, written(f.t, f.a.Written()), "a running command keeps its mirror")
	eq(f.t, nodemirror.HoldWaits, f.a.ReleaseWaits())
}

func TestAnIdleNodesMirrorIsReplacedAtOnce(t *testing.T) {
	f, n, c := busy(t)
	c.set("")

	f.on(bumped())

	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, "", f.a.ReleaseWaits())
	eq(t, 0, len(c.cuts))
}

func TestABusyNodesMirrorIsReplacedOnceItsCommandsEnded(t *testing.T) {
	f, n, c := busy(t)
	for range 4 {
		f.on(bumped())
		f.holds(n)
		f.goOn(15 * time.Second)
	}
	eq(t, 1, f.logged("no release command starts for 10 min at most, while "+e1Runs), f.logs.all())

	c.set("")
	f.on(bumped())

	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, "", f.a.ReleaseWaits())
	eq(t, 0, len(c.cuts), "nothing is marked")
	eq(t, 1, f.logged("stops its node mirror after 1m0s: no release command runs any more"), f.logs.all())
}

// The hold is on before the look: a command that asks later is refused, and
// one that asked before is seen by the look (execs' own test).
func TestTheHoldIsOnBeforeItIsAskedWhatRuns(t *testing.T) {
	f, _, c := busy(t)
	said := ""
	c.looks(func() { said = f.a.ReleaseWaits() })

	f.on(bumped())

	eq(t, nodemirror.HoldWaits, said)
}

func TestAtTheLimitWhatRunsIsMarkedAndTheMirrorReplaced(t *testing.T) {
	f, n, c := busy(t)
	f.on(bumped())
	f.goOn(nodemirror.HoldMax - time.Second)
	f.on(bumped())
	f.holds(n)
	f.goOn(time.Second)

	f.on(bumped())

	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, "", f.a.ReleaseWaits())
	eq(t, 1, len(c.cuts))
	calls := f.fake.Calls()
	stop := indexOf(calls, is("stop", "-t", "10", mirrorName))
	truth(t, indexOf(calls, emptied) < c.cuts[0] && c.cuts[0] <= stop, "unrouted, marked, stopped", c.cuts, calls)
	eq(t, 1, f.logged("stops its node mirror after 10m0s although "+e1Runs), f.logs.all())
}

func TestAMirrorThatIsNotHealthyIsReplacedAtOnceEvenDuringAHold(t *testing.T) {
	f, n, c := busy(t)
	f.on(bumped())
	f.holds(n)
	n.set("exited")

	f.on(bumped())

	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, "", f.a.ReleaseWaits())
	eq(t, 0, len(c.cuts))
}

func TestTheFirstMirrorIsMadeAtOnce(t *testing.T) {
	f, n, _ := busy(t)
	n.mu.Lock()
	n.stamp = ""
	n.mu.Unlock()

	f.on(bumped())

	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, "", f.a.ReleaseWaits())
}

func TestAWantedImageThatChangesBackEndsTheHold(t *testing.T) {
	f, n, _ := busy(t)
	f.on(bumped())
	f.holds(n)

	f.on(on())

	f.untouched(n)
	eq(t, 1, f.logged("no longer wait for the end of its node mirror"), f.logs.all())

	// and a later replacement has its whole time
	f.goOn(time.Hour)
	f.on(bumped())
	f.holds(n)
}

func TestAWantedImageThatIsNotHereHoldsNothing(t *testing.T) {
	f, n, _ := busy(t)
	f.on(bumped())
	f.holds(n)
	n.refuse("manifest unknown")
	third := on()
	third.Image = p(newImg + "-2")

	f.on(third)
	f.ended(1)

	f.untouched(n)
}

func TestARestartedRunnerHoldsAnew(t *testing.T) {
	f, n, c := busy(t)
	f.on(bumped())
	f.goOn(9 * time.Minute)
	f.a = f.area()
	f.a.UseCommands(c)

	f.on(bumped())
	f.holds(n)
	f.goOn(9 * time.Minute)
	f.on(bumped())
	f.holds(n)
	f.goOn(time.Minute)
	f.on(bumped())
	eq(t, f.stamp(bumped(), gateway), n.runs())
}

func TestADockerThatIsSilentKeepsTheHoldForItsTimeOnly(t *testing.T) {
	f, n, _ := busy(t)
	f.on(bumped())
	silent := true
	f.fake.Func(func(args []string) (fakedocker.Answer, bool) {
		if silent && fakedocker.Key(args) == "inspect" {
			return fakedocker.Answer{Code: 1, Err: "Cannot connect to the Docker daemon"}, true
		}
		return fakedocker.Answer{}, false
	})
	f.goOn(5 * time.Minute)
	f.on(bumped())
	eq(t, nodemirror.HoldWaits, f.a.ReleaseWaits())
	f.goOn(6 * time.Minute)
	eq(t, "", f.a.ReleaseWaits(), "over by the clock, before any pass")
	f.on(bumped())
	eq(t, "", f.a.ReleaseWaits())
	silent = false
	f.on(bumped())
	f.holds(n)
}

func TestAPassThatHangsEndsItsHoldByTheClock(t *testing.T) {
	f, _, c := busy(t)
	in, out := make(chan struct{}), make(chan struct{})
	c.looks(func() { close(in); <-out })
	done := make(chan struct{})
	go func() { defer close(done); f.on(bumped()) }()
	<-in
	eq(t, nodemirror.HoldWaits, f.a.ReleaseWaits())
	f.goOn(nodemirror.HoldMax + nodemirror.HoldGrace)
	eq(t, "", f.a.ReleaseWaits())
	close(out)
	<-done
}

func TestAPanicLeavesNoHoldOn(t *testing.T) {
	f, n, c := busy(t)
	f.on(bumped())
	f.holds(n)
	c.looks(func() { panic("boom") })

	f.on(bumped())

	f.untouched(n)
}

func TestAMirrorWhoseRoutingCannotBeWithdrawnIsNotMarkedForAndHoldsForItsTimeOnly(t *testing.T) {
	f, n, c := busy(t)
	f.on(bumped())
	f.goOn(nodemirror.HoldMax)
	broken := true
	f.fake.Func(func(args []string) (fakedocker.Answer, bool) {
		return fakedocker.Answer{Code: 1, Err: "no space left on device"}, broken && emptied(args)
	})
	f.on(bumped())
	eq(t, f.stamp(on(), gateway), n.runs())
	eq(t, 0, len(c.cuts), "the mirror was not stopped")
	f.goOn(nodemirror.HoldGrace)
	f.on(bumped())
	eq(t, "", f.a.ReleaseWaits(), "commands go on")

	broken = false
	f.on(bumped())
	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, 1, len(c.cuts))
}

func TestAResetWaitsForTheCommandsToo(t *testing.T) {
	f, n, c := busy(t)
	f.fake.Volume(stateVol, map[string]string{"qits.system.runner.mirror": "state"})
	cfg := on()
	for range 3 {
		f.converge(&cfg, resets(1, 0, 0))
		f.holds(n)
		eq(t, protocol.NodeMirrorResets{}, f.a.Applied())
	}
	eq(t, 1, f.logged("resets its node git mirror"), f.logs.all())
	eq(t, 1, f.logged("could not reset its node git mirror yet"), f.logs.all())
	c.set("")
	f.converge(&cfg, resets(1, 0, 0))
	eq(t, *resets(1, 0, 0), f.a.Applied())
	eq(t, "", f.a.ReleaseWaits())
}

func TestAResetAtTheLimitMarksWhatRuns(t *testing.T) {
	f, _, c := busy(t)
	cfg := on()
	f.converge(&cfg, resets(1, 0, 0))
	f.goOn(nodemirror.HoldMax)
	f.converge(&cfg, resets(1, 0, 0))
	eq(t, *resets(1, 0, 0), f.a.Applied())
	eq(t, 1, len(c.cuts))
	eq(t, "", f.a.ReleaseWaits())
}

func TestOffWaitsForTheCommandsToo(t *testing.T) {
	f, n, c := busy(t)
	f.on(off())
	eq(t, f.stamp(on(), gateway), n.runs())
	eq(t, nodemirror.HoldWaits, f.a.ReleaseWaits())
	eq(t, "", written(t, f.a.Written()), "the workspaces clone from githost already")
	c.set("")
	f.on(off())
	eq(t, "", n.runs())
	eq(t, "", f.a.ReleaseWaits())
}

func TestOffAtTheLimitMarksWhatRuns(t *testing.T) {
	f, n, c := busy(t)
	f.on(off())
	f.goOn(nodemirror.HoldMax)
	f.on(off())
	eq(t, "", n.runs())
	eq(t, 1, len(c.cuts))
	eq(t, "", f.a.ReleaseWaits())
}

func TestDuringAHoldAnImageBuildWaitsAndNoOtherLease(t *testing.T) {
	f, _, c := busy(t)
	f.on(bumped())
	build := protocol.LeaseEntry{LeaseID: "l2", SlotType: protocol.SlotImageBuild}
	eq(t, nodemirror.HoldWaits, f.a.GitWaits(slots.ImageBuild, build))
	for _, kind := range []protocol.SlotType{protocol.SlotWorkspace, protocol.SlotRelease} {
		entry := protocol.LeaseEntry{LeaseID: "l3", SlotType: kind}
		eq(t, "", f.a.GitWaits(slots.For(entry), entry), kind)
	}
	f.on(bumped())
	eq(t, 0, f.kickedAll)
	c.set("")
	f.on(bumped())
	eq(t, 1, f.kickedAll, "made once the hold is over")
	eq(t, "", f.a.GitWaits(slots.ImageBuild, build))
}

func TestTheCheckSaysWhatTheMirrorsEndWaitsFor(t *testing.T) {
	f, _, c := busy(t)
	m := bumped()
	f.on(m)
	r := f.check(&m)
	truth(t, r.OK)
	truth(t, strings.Contains(r.Detail, "no release command starts while "+e1Runs), r.Detail)
	eq(t, any(map[string]any{"since": "2026-12-24T18:00:00Z", "waits": e1Runs}), r.Data["hold"])
	c.set("")
	f.on(m)
	_, there := f.check(&m).Data["hold"]
	truth(t, !there)
}

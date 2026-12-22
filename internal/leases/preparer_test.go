package leases

import (
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/execs"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
)

// EstateReconcileTest's qits-4734 cases: the old preparer runs on until the
// new image is here and no command runs in it.

const toolsNext = registry + "build-images/ci-slot:2026.1222.1"

func nextPreparer(memory string, generation int64) protocol.LeaseEntry {
	p := preparer(l1, h2)
	p.Spec.Image = toolsNext
	if memory != "" {
		p.Memory = str(memory)
	}
	p.MemoryGeneration = generation
	return p
}

func (fx *fixture) oldPreparerRuns() {
	fx.node.seen(l1, "running", 0, "RELEASE", h1, fx.d.volumes.MountsHash(volumesShape(slots.Preparer), releaseWork, nil))
}

func (fx *fixture) stopped() bool { return fx.touched("stop", lease(l1)) }

func (fx *fixture) shrinkLooks() int {
	n := 0
	for _, c := range fx.fake.CallsOf("exec") {
		if slices.Contains(c, execs.Shrink) && slices.Contains(c, lease(l1)) {
			n++
		}
	}
	return n
}

func (fx *fixture) drainKicks() {
	for {
		select {
		case <-fx.kicks:
		default:
			return
		}
	}
}

// qits-4734: every release request of a node stood still while a new image was pulled.
func TestAnOldPreparerRunsUntilTheNewImageIsHereAndNoCommandRunsInIt(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.fake.Hang("pull+"+fakedocker.Safe(toolsNext), 2*time.Second)
	fx.node.shrinkLook("runs e1 1073741824\nneed 1048576\ndone\n")
	fx.oldPreparerRuns()
	began := time.Now()
	outs := fx.apply(protocol.Estate{Leases: []protocol.LeaseEntry{nextPreparer("2g", 5), workspace(l2, h1)}})
	if took := time.Since(began); took > time.Second {
		t.Fatalf("the estate waited %s for the pull", took)
	}
	if o := outs[l1]; o.State != protocol.LeaseRunning || o.Silent {
		t.Fatalf("%+v %s", o, detail(o))
	}
	if !outs[l2].Running {
		t.Fatalf("another lease is not held up: %+v %s", outs[l2], detail(outs[l2]))
	}
	await(t, "one pull", func() bool { return fx.pullsOf(toolsNext) == 1 })
	if !fx.touched("update", lease(l1)) {
		t.Fatal("it takes memory changes:", fx.fake.Joined())
	}
	if fx.stopped() || !fx.d.launcher.Kept(l1) {
		t.Fatal("it runs on while the image is pulled")
	}
	if !strings.Contains(fx.logs.String(), "system-runner keeps lease "+l1+"'s old container until "+toolsNext+" is pulled") {
		t.Fatal(fx.logs)
	}

	// the image is here, a command still runs
	fx.awaitPulled(toolsNext)
	looks := fx.shrinkLooks()
	if o := fx.converge(nextPreparer("2g", 5)); o.State != protocol.LeaseRunning {
		t.Fatalf("%+v %s", o, detail(o))
	}
	if fx.shrinkLooks() <= looks {
		t.Fatal("it is looked into:", fx.fake.Joined())
	}
	looks = fx.shrinkLooks()
	fx.converge(nextPreparer("2g", 5))
	if fx.shrinkLooks() <= looks || fx.stopped() || len(fx.runsOf(lease(l1))) != 0 {
		t.Fatal("never under a command:", fx.fake.Joined())
	}

	// the command's end converges it again
	fx.drainKicks()
	fx.d.exited(l1, protocol.ExecReport{ExecID: "e1", State: protocol.ExecStateExited})
	select {
	case ids := <-fx.kicks:
		eq(t, []string{l1}, ids)
	case <-time.After(time.Second):
		t.Fatal("no kick")
	}

	// it ended
	fx.node.shrinkLook("need 1048576\ndone\n")
	o := fx.converge(nextPreparer("2g", 5))
	if o.State != protocol.LeaseRunning || !fx.stopped() || len(fx.runsOf(lease(l1))) != 1 {
		t.Fatalf("%+v %s %v", o, detail(o), fx.fake.Joined())
	}
	if run := fx.runsOf(lease(l1))[0]; !slices.Contains(run, toolsNext) {
		t.Fatal(run)
	}
	if fx.pullsOf(toolsNext) != 1 || fx.d.launcher.Kept(l1) {
		t.Fatal(fx.fake.Joined())
	}
	if strings.Contains(fx.logs.String(), "could not converge lease "+l1) {
		t.Fatal(fx.logs)
	}
}

func TestAPullThatFailsLeavesTheOldPreparerRunning(t *testing.T) {
	fx := newFixture(t)
	fx.node.script("pull+"+fakedocker.Safe(toolsNext), 1, "", "Error response from daemon: manifest unknown")
	fx.oldPreparerRuns()
	e := protocol.Estate{Leases: []protocol.LeaseEntry{nextPreparer("", 0)}}
	fx.apply(e)
	await(t, "the pull failed", func() bool {
		_, p := fx.d.pulls.PullingSince(toolsNext)
		return !p && fx.pullsOf(toolsNext) == 1
	})
	o := fx.apply(e)[l1]
	if o.State != protocol.LeaseRunning || o.Failed || fx.stopped() {
		t.Fatalf("%+v %s", o, detail(o))
	}
	found := false
	for _, line := range strings.Split(fx.logs.String(), "\n") {
		found = found || strings.Contains(line, "level=WARN") && strings.Contains(line, "old container") &&
			strings.Contains(line, "manifest unknown")
	}
	if !found {
		t.Fatal(fx.logs)
	}
}

// Nothing can run in a preparer that docker cannot look into, so it is not kept for good.
func TestAPreparerThatCannotBeLookedIntoIsReplacedAfterAWhile(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	fx.node.script("exec", 1, "", "OCI runtime exec failed")
	fx.oldPreparerRuns()
	e := protocol.Estate{Leases: []protocol.LeaseEntry{preparer(l1, h2)}}
	if o := fx.apply(e)[l1]; o.State != protocol.LeaseRunning || fx.stopped() {
		t.Fatalf("%+v %s", o, detail(o))
	}
	if !strings.Contains(fx.logs.String(), "old container: what runs in it could not be read") {
		t.Fatal(fx.logs)
	}
	fx.clock.add(UnreadMax - time.Second)
	if o := fx.apply(e)[l1]; o.State != protocol.LeaseRunning || fx.stopped() {
		t.Fatalf("kept until UnreadMax: %+v %s", o, detail(o))
	}
	fx.clock.add(2 * time.Second)
	if o := fx.apply(e)[l1]; o.State != protocol.LeaseRunning || !fx.stopped() || len(fx.runsOf(lease(l1))) != 1 {
		t.Fatalf("%+v %s %v", o, detail(o), fx.fake.Joined())
	}
	if !strings.Contains(fx.logs.String(), "system-runner replaces lease "+l1+"'s container: what runs in it could not be read") {
		t.Fatal(fx.logs)
	}
}

// A command that runs resets the time a preparer could not be looked into:
// only UnreadMax of looks that fail in a row replace it.
func TestALookThatAnswersAgainResetsTheTimeAPreparerCouldNotBeLookedInto(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	fx.node.script("exec", 1, "", "OCI runtime exec failed")
	fx.oldPreparerRuns()
	e := protocol.Estate{Leases: []protocol.LeaseEntry{preparer(l1, h2)}}
	fx.apply(e)
	fx.clock.add(UnreadMax - time.Second)
	fx.node.unscript("exec")
	fx.node.shrinkLook("runs e1 1073741824\ndone\n")
	fx.apply(e)
	fx.node.script("exec", 1, "", "OCI runtime exec failed")
	fx.clock.add(2 * time.Second)
	if o := fx.apply(e)[l1]; o.State != protocol.LeaseRunning || fx.stopped() {
		t.Fatalf("%+v %s %v", o, detail(o), fx.fake.Joined())
	}
}

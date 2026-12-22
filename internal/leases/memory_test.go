package leases

import (
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/execs"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
)

// EstateReconcileTest's memory cases: a running lease's memory changed in
// place (qits-3601), the generation the limit is (qits-3983), and the
// smaller limit held back while processes live (qits-4348).

const oneG, twoG = int64(1 << 30), int64(2 << 30)

func granted(id, memory string, generation int64) protocol.LeaseEntry {
	e := pipeline(id, h1, memory)
	e.MemoryGeneration = generation
	return e
}

func (fx *fixture) runningRelease(id string, bytes int64) *ctr {
	fx.node.image(releaseImage)
	c := fx.node.seen(id, "running", 0, "RELEASE", h1, releaseMounts(work(rr)))
	c.memory = bytes
	return c
}

func (fx *fixture) updates() []string {
	var out []string
	for _, c := range fx.fake.Joined() {
		if strings.HasPrefix(c, "update ") {
			out = append(out, c)
		}
	}
	return out
}

func updateTo(bytes int64) string {
	return "update --memory " + itoa(bytes) + " --memory-swap " + itoa(2*bytes) + " " + lease(l1)
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func generation(r protocol.LeaseReport) int64 {
	if r.MemoryLimitGeneration == nil {
		return -1
	}
	return *r.MemoryLimitGeneration
}

func TestAReleaseLeaseWithoutAStepIsHeldOpenWithTheEntrysMemory(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	if o := fx.converge(pipeline(l1, h1, "3000m")); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
	run := fx.runsOf(lease(l1))[0]
	eq(t, "3000m", run[indexOfArg(run, "--memory")+1])
	eq(t, []string{"--entrypoint", "/bin/sh", releaseImage, "-c"}, run[len(run)-5:len(run)-1])
	eq(t, map[string]string{"qits.system.runner": target, "qits.system.runner.work-key": rr}, fx.fake.Volumes()[work(rr)])
}

func indexOfArg(argv []string, a string) int {
	for i, v := range argv {
		if v == a {
			return i
		}
	}
	return -1
}

func TestARunningReleaseLeaseGetsItsNewMemoryInPlaceAndReportsTheLimitItHas(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, oneG)
	if o := fx.converge(pipeline(l1, h1, "2048m")); !o.Running {
		t.Fatalf("%+v", o)
	}
	eq(t, []string{updateTo(twoG)}, fx.updates())
	if len(fx.runsOf(lease(l1))) != 0 || fx.touched("stop", lease(l1)) {
		t.Fatal("never recreated for it")
	}
	if r := fx.look()[l1]; *r.MemoryLimitBytes != twoG || r.State != protocol.LeaseRunning {
		t.Fatalf("%+v", r)
	}
	// the limit it has now is the entry's: nothing more to do
	fx.converge(pipeline(l1, h1, "2048m"))
	eq(t, 1, len(fx.updates()))
	// a failed update is logged and tried again at the next convergence
	fx.node.script("update", 1, "", "Minimum memory limit allowed is 6MB")
	fx.converge(pipeline(l1, h1, "1g"))
	fx.converge(pipeline(l1, h1, "1g"))
	eq(t, []string{updateTo(twoG), updateTo(oneG), updateTo(oneG)}, fx.updates())
	if !strings.Contains(fx.logs.String(), "could not set lease "+l1+"'s memory to 1g") {
		t.Fatal(fx.logs)
	}
}

func TestTheInventoryReportsTheMemoryGenerationOnlyOfTheLimitTheRunnerApplied(t *testing.T) {
	fx := newFixture(t)
	c := fx.runningRelease(l1, oneG)
	if r := fx.look()[l1]; r.MemoryLimitGeneration != nil {
		t.Fatal("1g is no generation the runner applied")
	}
	fx.converge(granted(l1, "2048m", 5))
	if r := fx.look()[l1]; *r.MemoryLimitBytes != twoG || generation(r) != 5 {
		t.Fatalf("%+v", r)
	}
	// generation 6's update fails: 6 is never reported, 5 only while docker still says 5's limit
	fx.node.script("update", 1, "", "Minimum memory limit allowed is 6MB")
	fx.converge(granted(l1, "1g", 6))
	if r := fx.look()[l1]; *r.MemoryLimitBytes != twoG || generation(r) != 5 {
		t.Fatalf("the record before the failure stands: %+v", r)
	}
	// docker's limit moves to 6's after all: still no generation, as none was recorded for it
	c.memory = oneG
	if r := fx.look()[l1]; r.MemoryLimitGeneration != nil {
		t.Fatalf("%+v", r)
	}
	// generation 7 grants the limit the container already has: no update, and 7 is applied
	n := len(fx.updates())
	fx.converge(granted(l1, "1g", 7))
	if r := fx.look()[l1]; generation(r) != 7 || len(fx.updates()) != n {
		t.Fatalf("%+v", r)
	}
}

func TestASmallerMemoryWaitsForACancelledCommandsProcessesAndIsTriedAgainWithoutAnEstate(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, twoG)
	fx.converge(granted(l1, "2g", 5))
	if generation(fx.look()[l1]) != 5 {
		t.Fatal(fx.look())
	}
	fx.node.shrinkLook("left e1 2\nneed 1048576\ndone\n")
	fx.converge(granted(l1, "1g", 6))
	if len(fx.updates()) != 0 {
		t.Fatal("the limit stays")
	}
	r := fx.look()[l1]
	if *r.MemoryLimitBytes != twoG || generation(r) != 6 {
		t.Fatalf("reported at the size it has, as the answer to the current entry: %+v", r)
	}
	// tried again: each retry the dispatcher's kick brings
	for i := 0; i < ShrinkWarnAttempt; i++ {
		fx.d.RetryShrinks()
		fx.converge(granted(l1, "1g", 6))
	}
	kept := strings.Count(fx.logs.String(), "cancelled exec e1 still has 2")
	if kept != 2 || !strings.Contains(fx.logs.String(), "level=WARN msg=\"system-runner keeps lease") {
		t.Fatalf("one INFO, one WARN: %s", fx.logs)
	}
	// memory in use that cannot be reclaimed holds it as well
	fx.node.shrinkLook("need " + itoa(oneG+1) + "\ndone\n")
	fx.d.RetryShrinks()
	fx.converge(granted(l1, "1g", 6))
	if len(fx.updates()) != 0 {
		t.Fatal(fx.updates())
	}
	// gone, 32 MiB of headroom left: applied at the next retry, with no estate sent
	fx.node.shrinkLook("need " + itoa(oneG-execs.ShrinkMargin) + "\ndone\n")
	fx.d.RetryShrinks()
	fx.converge(granted(l1, "1g", 6))
	eq(t, []string{updateTo(oneG)}, fx.updates())
	if r := fx.look()[l1]; *r.MemoryLimitBytes != oneG || generation(r) != 6 {
		t.Fatalf("%+v", r)
	}
}

func TestAConvergenceOfAHeldShrinkWithoutARetryOnlyNotesTheEntry(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, twoG)
	fx.node.shrinkLook("left e1 2\ndone\n")
	fx.converge(granted(l1, "1g", 6))
	looks := len(fx.fake.CallsOf("exec"))
	fx.converge(granted(l1, "1g", 7))
	if len(fx.fake.CallsOf("exec")) != looks {
		t.Fatal("a convergence of a lease whose shrink waits just notes the entry")
	}
	if generation(fx.look()[l1]) != 7 {
		t.Fatal(fx.look())
	}
}

func TestAHeldShrinkWaitsForTheCommandThatRunsAndIsThenApplied(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, twoG)
	fx.converge(granted(l1, "2g", 5))
	fx.node.shrinkLook("left e1 2\ndone\n")
	fx.converge(granted(l1, "128m", 6))
	if r := fx.look()[l1]; *r.MemoryLimitBytes != twoG || generation(r) != 6 {
		t.Fatalf("%+v", r)
	}
	before := strings.Count(fx.logs.String(), "level=WARN")
	fx.node.shrinkLook("runs e2 " + itoa(twoG) + "\nneed 1048576\ndone\n")
	fx.d.RetryShrinks()
	fx.converge(granted(l1, "1g", 7))
	if r := fx.look()[l1]; *r.MemoryLimitBytes != twoG || generation(r) != 7 {
		t.Fatalf("%+v", r)
	}
	for i := 0; i < ShrinkWarnAttempt+1; i++ {
		fx.d.RetryShrinks()
		fx.converge(granted(l1, "1g", 7))
	}
	if len(fx.updates()) != 0 || strings.Count(fx.logs.String(), "level=WARN") != before {
		t.Fatalf("the limit stays while e2 runs, unwarned: %v %s", fx.updates(), fx.logs)
	}
	fx.node.shrinkLook("need 1048576\ndone\n")
	fx.d.RetryShrinks()
	fx.converge(granted(l1, "1g", 7))
	eq(t, []string{updateTo(oneG)}, fx.updates())
	if r := fx.look()[l1]; generation(r) != 7 || *r.MemoryLimitBytes != oneG {
		t.Fatalf("%+v", r)
	}
}

func TestAShrinkHeldForAMomentIsTriedAgainWithinSeconds(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, twoG)
	fx.converge(granted(l1, "2g", 5))
	fx.node.shrinkLook("left e1 2\ndone\n")
	fx.converge(granted(l1, "1g", 6))
	fx.node.shrinkLook("done\n")
	select {
	case ids := <-fx.kicks:
		eq(t, []string{l1}, ids)
	case <-time.After(ShrinkRetryQuick + 5*time.Second):
		t.Fatal("no quick retry")
	}
	fx.converge(granted(l1, "1g", 6))
	eq(t, []string{updateTo(oneG)}, fx.updates())
}

func TestAShrinkThatRunningWorkHoldsForTenMinutesIsWarnedOfOnce(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, twoG)
	fx.node.shrinkLook("runs e2 " + itoa(twoG) + "\ndone\n")
	fx.converge(granted(l1, "1g", 6))
	for i := 0; i < ShrinkWarnAttempt+1; i++ {
		fx.d.RetryShrinks()
		fx.converge(granted(l1, "1g", 6))
	}
	if strings.Contains(fx.logs.String(), "level=WARN") {
		t.Fatal(fx.logs)
	}
	fx.clock.add(ShrinkWarnAfter)
	for i := 0; i < 3; i++ {
		fx.d.RetryShrinks()
		fx.converge(granted(l1, "1g", 6))
	}
	if n := strings.Count(fx.logs.String(), "level=WARN"); n != 1 || !strings.Contains(fx.logs.String(), "exec e2 started under a larger limit") {
		t.Fatalf("%d %s", n, fx.logs)
	}
}

func TestALookThatHangsHoldsNoOtherLeaseUp(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, twoG)
	fx.node.image(wsImage)
	fx.fake.Hang("exec", 3*time.Second)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); fx.converge(granted(l1, "1g", 6)) }()
	await(t, "the look began", func() bool { return len(fx.fake.CallsOf("exec")) > 0 })
	began := time.Now()
	if o := fx.converge(workspace(l2, h2)); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("the other lease took %s", took)
	}
	wg.Wait()
}

func TestAnOrdinaryShrinkIsAppliedWhileACommandRuns(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, twoG)
	fx.converge(granted(l1, "2g", 5))
	fx.node.shrinkLook("runs e2 " + itoa(twoG) + "\nneed 1048576\ndone\n")
	fx.converge(granted(l1, "1g", 6))
	eq(t, []string{updateTo(oneG)}, fx.updates())
}

func TestTheFirstShrinkARestartedRunnerSeesWaitsForTheCommandThatRuns(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, twoG)
	fx.node.shrinkLook("runs e2 " + itoa(twoG) + "\nneed 1048576\ndone\n")
	fx.converge(granted(l1, "1g", 6))
	if len(fx.updates()) != 0 || generation(fx.look()[l1]) != 6 {
		t.Fatal(fx.updates())
	}
	fx.node.shrinkLook("done\n")
	fx.d.RetryShrinks()
	fx.converge(granted(l1, "1g", 6))
	eq(t, []string{updateTo(oneG)}, fx.updates())
}

func TestANewCommandsLargerMemoryIsSetWhileAShrinkWaited(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, twoG)
	fx.node.shrinkLook("left e1 2\ndone\n")
	fx.converge(granted(l1, "1g", 6))
	fx.converge(granted(l1, "3g", 7))
	eq(t, []string{updateTo(3 << 30)}, fx.updates())
	if generation(fx.look()[l1]) != 7 || len(fx.d.launcher.HeldShrinks()) != 0 {
		t.Fatal(fx.look())
	}
}

func TestACancelOrACommandsEndTriesAHeldShrinkAgain(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, twoG)
	fx.node.shrinkLook("left e1 2\ndone\n")
	fx.converge(granted(l1, "1g", 6))
	fx.d.exited(l1, protocol.ExecReport{ExecID: "e1", State: protocol.ExecStateCancelled})
	select {
	case ids := <-fx.kicks:
		eq(t, []string{l1}, ids)
	case <-time.After(time.Second):
		t.Fatal("no kick")
	}
	fx.session.mu.Lock()
	frames := len(fx.session.frames)
	fx.session.mu.Unlock()
	if frames != 1 {
		t.Fatal("the exec-exited push")
	}
	fx.node.shrinkLook("done\n")
	fx.converge(granted(l1, "1g", 6))
	eq(t, []string{updateTo(oneG)}, fx.updates())
	_ = fakedocker.Safe
}

package execs

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// qits-5199: which commands run, and what is said of one the node mirror was stopped under.

func (h *harness) runs(cut bool) []string {
	h.t.Helper()
	ids, err := h.execs.Running(context.Background(), "c1", cut)
	must(h.t, err)
	return ids
}

// both is what States and Wait say of an ended command: the same.
func (h *harness) both(execID string) protocol.ExecReport {
	h.t.Helper()
	told := h.awaitEnd(execID)
	eq(h.t, []protocol.ExecReport{told}, ParseStates(h.runScript(Wait, h.base, execID)), "Wait says what States says")
	return told
}

func TestAMarkedCommandThatFailsHasNoResultAndAnyOtherEndStays(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		gate := filepath.Join(h.dir, "gate")
		ends := func(id, code string) {
			status(t, protocol.StatusOK, h.start(id, nil, "sh", "-c",
				"while [ ! -f "+gate+" ]; do sleep 0.05; done; exit "+code))
		}
		ends("ok", "0")
		ends("fails", "1")
		ends("killed", "137")
		ends("oom", "137")
		status(t, protocol.StatusOK, h.start("cancelled", nil, "sleep", "300"))
		h.pidIn(h.ed("oom") + "/pid")
		h.writeFile(h.ed("oom")+"/oom0", "-1\n") // the count rose since

		marked := []string{"cancelled", "fails", "killed", "ok", "oom"}
		eq(t, marked, h.runs(false))
		if exists(h.ed("ok") + "/cut") {
			t.Fatal("a look marks nothing")
		}
		eq(t, marked, h.runs(true))
		ends("later", "1")
		h.writeFile(gate, "")
		status(t, protocol.StatusOK, h.cancel("cancelled"))

		cut := func(id string) protocol.ExecReport {
			return report(id, protocol.ExecStateFailed, nil, nil, ptr(CutDetail))
		}
		eq(t, exited("ok", 0), h.both("ok"))
		eq(t, cut("fails"), h.both("fails"))
		eq(t, cut("killed"), h.both("killed"))
		eq(t, report("oom", protocol.ExecStateExited, ptr(137), ptr(true),
			ptr("the kernel's OOM killer ended it: the lease's memory was too small")), h.both("oom"))
		eq(t, protocol.ExecStateCancelled, h.both("cancelled").State)
		eq(t, exited("later", 1), h.both("later"), "one that was not marked")
		eq(t, []string(nil), h.runs(true), "what ended is not marked")
		if exists(h.ed("later") + "/cut") {
			t.Fatal("an ended command was marked")
		}
	})
}

// A cancelled command whose shell still wrote its exit is told by it, as without the mark.
func TestACancelledCommandThatWroteItsExitIsNotToldAsCut(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.start("e1", nil, "sh", "-c", "exit 143")
		h.awaitEnd("e1")
		h.writeFile(h.ed("e1")+"/cut", "")
		h.writeFile(h.ed("e1")+"/cancelled", "")
		eq(t, exited("e1", 143), h.both("e1"))
	})
}

func TestACommandThatHasNoPidYetRunsAndOneWhoseShellDiedDoesNot(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		eq(t, []string(nil), h.runs(false))
		h.statesWhile(":") // makes race-e1, whose process is gone
		h.execs.d.Base = filepath.Join(h.work, "race-")
		eq(t, []string(nil), h.runs(false))
		must(t, os.Mkdir(h.execs.d.Base+"e2", 0o755))
		eq(t, []string{"e2"}, h.runs(false))
	})
}

func TestWhatRunsIsAnErrorWhileDockerDoesNotSay(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.writeFile(h.fail, "")
		if _, err := h.execs.Running(context.Background(), "c1", false); err == nil {
			t.Fatal("docker broke")
		}
	})
}

// A start that was told of no hold is seen until its command can be seen in
// its container; one that asks once the hold is on is refused.
func TestAStartIsCountedFromBeforeItAsksForTheMirrorUntilItsCommandRuns(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		asks, goOn := make(chan struct{}), make(chan struct{})
		x := h.newExecs(filepath.Join(h.dir, "docker"), func(d *Deps) {
			d.MirrorWaits = func() *string { asks <- struct{}{}; <-goOn; return nil }
		})
		if x.Starting() {
			t.Fatal("nothing starts")
		}
		done := make(chan protocol.ExecResult)
		go func() {
			done <- h.askOn(x, ask{op: protocol.ExecStart, execID: "e1", argv: []string{"sleep", "300"}, workdir: h.work})
		}()
		<-asks
		if !x.Starting() {
			t.Fatal("it asked for the mirror and is not counted")
		}
		close(goOn)
		for x.Starting() {
			time.Sleep(time.Millisecond)
		}
		eq(t, []string{"e1"}, h.runs(false), "seen in its container from then on")
		status(t, protocol.StatusOK, <-done)

		refuses := h.newExecs(filepath.Join(h.dir, "docker"), func(d *Deps) { d.MirrorWaits = func() *string { return ptr("held") } })
		status(t, protocol.StatusRefused, h.askOn(refuses, ask{op: protocol.ExecStart, execID: "e2", argv: []string{"true"}, workdir: h.work}))
		if refuses.Starting() || slices.Contains(h.runs(false), "e2") {
			t.Fatal("a refused start is over")
		}
	})
}

func TestAStartDockerDidNotAnswerMayBeginLateAndIsCountedMeanwhile(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		pass := h.clocked()
		h.execs.d.RunStdin = func(context.Context, []string, string, time.Duration) runner.DockerResult {
			return runner.DockerResult{ExitCode: -1, TimedOut: true}
		}
		h.start("e1", nil, "true")
		if !h.execs.Starting() {
			t.Fatal("it may begin yet")
		}
		pass(h.execs.d.Docker.Deadline)
		if h.execs.Starting() {
			t.Fatal("counted for good")
		}
	})
}

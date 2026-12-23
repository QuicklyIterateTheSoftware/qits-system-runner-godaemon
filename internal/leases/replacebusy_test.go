package leases

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/execs"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// qits-5044: a container is replaced only once no command runs in it and the
// logs of those that ended were read.

// oneCommand is a fixture whose execs start e1, which ends when end is called.
func oneCommand(t *testing.T) (fx *fixture, end func()) {
	ends := make(chan struct{})
	fx = newFixture(t, withSeams(func(s *Seams) {
		s.Execs = func(d *execs.Deps) {
			d.RunStdin = func(context.Context, []string, string, time.Duration) runner.DockerResult {
				return runner.DockerResult{}
			}
			d.WatchRun = func(ctx context.Context, _ []string, _ func(int)) (string, bool) {
				select {
				case <-ends:
					return "e1 0 EXITED 0 0 0\n", true
				case <-ctx.Done():
					return "", false
				}
			}
		}
	}))
	fx.fake.Func(func(argv []string) (fakedocker.Answer, bool) {
		return fakedocker.Answer{Out: "4\nbG9nCg==\n"}, slices.Contains(argv, execs.Page)
	})
	return fx, func() {
		t.Helper()
		fx.node.shrinkLook("need 1048576\ndone\n")
		fx.drainKicks()
		close(ends)
		fx.awaitKick()
	}
}

func (fx *fixture) awaitKick() {
	fx.t.Helper()
	select {
	case ids := <-fx.kicks:
		eq(fx.t, []string{l1}, ids)
	case <-time.After(10 * time.Second):
		fx.t.Fatal("no kick")
	}
}

func (fx *fixture) exec(op protocol.ExecOp, id string) protocol.DockerStatus {
	no := false
	return fx.d.Exec(context.Background(), protocol.Exec{RequestID: "r-" + id, Op: op, LeaseID: l1, ExecID: &id,
		Argv: []string{"true"}, SecretEnv: &no}).Status
}

// qplam-rr-127 on ws-proof, 2026-12-23 17:28: the image change comes, the
// publish step starts, the pull ends, the step ends, and its log is read last.
func TestAPreparerIsReplacedOnlyOnceTheLogOfItsLastCommandWasRead(t *testing.T) {
	fx, end := oneCommand(t)
	fx.fake.Hang("pull+"+fakedocker.Safe(toolsNext), 300*time.Millisecond)
	fx.oldPreparerRuns()
	next := nextPreparer("", 0)
	fx.apply(protocol.Estate{Leases: []protocol.LeaseEntry{next}})
	eq(t, protocol.StatusOK, fx.exec(protocol.ExecStart, "e1"))
	fx.node.shrinkLook("runs e1 1073741824\ndone\n")
	fx.awaitPulled(toolsNext)
	fx.converge(next)
	if fx.stopped() {
		t.Fatal("a command runs in it")
	}
	eq(t, protocol.StatusRefused, fx.exec(protocol.ExecStart, "e2"))
	end()
	fx.converge(next)
	if fx.stopped() {
		t.Fatal("the log of its command is lost")
	}
	fx.drainKicks()
	eq(t, protocol.StatusOK, fx.exec(protocol.ExecLogPage, "e1"))
	fx.clock.add(execs.LogSettle)
	fx.awaitKick()
	if o := fx.converge(next); !o.Running || !fx.stopped() || len(fx.runsOf(lease(l1))) != 1 || fx.d.launcher.Kept(l1) {
		t.Fatalf("%+v %s %v", o, detail(o), fx.fake.Joined())
	}
	eq(t, protocol.StatusOK, fx.exec(protocol.ExecStart, "e3"))
}

func TestARequestsContainerIsNotReplacedWhileACommandRunsInIt(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	fx.node.seen(l1, "running", 0, "RELEASE", h1, releaseMounts(work(rr)))
	fx.node.shrinkLook("runs e1 1073741824\ndone\n")
	e := protocol.Estate{Leases: []protocol.LeaseEntry{pipeline(l1, h2, "2g")}}
	if o := fx.apply(e)[l1]; !o.Running || fx.stopped() {
		t.Fatalf("%+v %s", o, detail(o))
	}
	// only one that waits for its commands is tried again on the tick
	fx.drainKicks()
	fx.d.RetryShrinks()
	fx.awaitKick()
	fx.node.shrinkLook("")
	if o := fx.apply(e)[l1]; !o.Running || !fx.stopped() {
		t.Fatalf("%+v %s", o, detail(o))
	}
}

// Its end does not wait for a command, nor for a log.
func TestALeaseThatEndsGoesAtOnceThoughItsContainerIsHeldForACommand(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	fx.oldPreparerRuns()
	fx.node.shrinkLook("runs e1 1073741824\ndone\n")
	fx.apply(protocol.Estate{Leases: []protocol.LeaseEntry{preparer(l1, h2)}})
	if fx.stopped() || !strings.Contains(fx.logs.String(), "starts no command in lease "+l1) {
		t.Fatal(fx.logs)
	}
	if o := fx.converge(ended(l1)); o.State != protocol.LeaseEnded || !fx.stopped() {
		t.Fatalf("%+v %s", o, detail(o))
	}
}

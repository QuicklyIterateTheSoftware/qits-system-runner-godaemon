package leases

import (
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/execs"
)

func withLook(d time.Duration) option {
	return withSeams(func(s *Seams) {
		s.Execs = func(e *execs.Deps) { e.WatchRun = nil; e.LookDeadline = d }
	})
}

// Review finding 13: on a slow node a look into the kept preparer times out
// and is backed off; that says nothing of it, and never replaces it with the
// release steps that run in it.
func TestAPreparerWhoseLooksTimeOutIsNeverReplacedForIt(t *testing.T) {
	fx := newFixture(t, withLook(50*time.Millisecond))
	fx.node.image(releaseImage)
	fx.fake.Hang("exec", time.Second)
	fx.oldPreparerRuns()
	e := protocol.Estate{Leases: []protocol.LeaseEntry{preparer(l1, h2)}}
	for _, step := range []time.Duration{0, UnreadMax + time.Second, execs.Backoff, 2 * UnreadMax} {
		fx.clock.add(step)
		if o := fx.apply(e)[l1]; o.State != protocol.LeaseRunning || fx.stopped() {
			t.Fatalf("after %s: %+v %s", step, o, detail(o))
		}
	}
	if fx.shrinkLooks() < 2 {
		t.Fatal("looked into once only", fx.shrinkLooks())
	}
}

// The time up to a look docker did not answer is not counted as unread; looks
// docker answers with an error still replace it after UnreadMax.
func TestOnlyTheTimeOfLooksDockerAnsweredWithAnErrorIsCountedAsUnread(t *testing.T) {
	fx := newFixture(t, withLook(50*time.Millisecond))
	fx.node.image(releaseImage)
	fx.node.script("exec", 1, "", "OCI runtime exec failed")
	fx.oldPreparerRuns()
	e := protocol.Estate{Leases: []protocol.LeaseEntry{preparer(l1, h2)}}
	fx.apply(e)
	fx.clock.add(UnreadMax - time.Second)
	fx.node.unscript("exec")
	fx.fake.Hang("exec", time.Second)
	if o := fx.apply(e)[l1]; o.State != protocol.LeaseRunning || fx.stopped() {
		t.Fatalf("%+v %s", o, detail(o))
	}
	fx.fake.Hang("exec", 0)
	fx.node.script("exec", 1, "", "OCI runtime exec failed")
	fx.clock.add(execs.Backoff + time.Second)
	if o := fx.apply(e)[l1]; o.State != protocol.LeaseRunning || fx.stopped() {
		t.Fatalf("the time to the look that timed out counted: %+v %s", o, detail(o))
	}
	fx.clock.add(UnreadMax)
	if o := fx.apply(e)[l1]; o.State != protocol.LeaseRunning || !fx.stopped() {
		t.Fatalf("%+v %s %v", o, detail(o), fx.fake.Joined())
	}
}

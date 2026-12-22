package leases

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/execs"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
)

// holdMakings takes all three makings until the returned func is called.
func (fx *fixture) holdMakings() func() {
	var releases []chan struct{}
	for _, id := range []string{"x", "y", "z"} {
		release := make(chan struct{})
		in := make(chan struct{})
		go fx.d.launcher.turns.Run(id, func() { fx.d.launcher.turns.Begin(id, nil, true); close(in); <-release })
		<-in
		releases = append(releases, release)
	}
	return func() {
		for _, r := range releases {
			close(r)
		}
	}
}

// Second review, N6: a preparer that may be replaced, but has no turn, runs
// on and takes its memory, and waits for the turn; it is replaced in it.
func TestAPreparerThatMayGoWaitsForItsTurnAndTakesItsMemoryMeanwhile(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	fx.oldPreparerRuns()
	free := fx.holdMakings()
	p := preparer(l1, h2)
	p.Memory = str("9g")
	o := fx.converge(p)
	if o.State != protocol.LeaseStarting || detail(o) != WaitsForTurn || !o.Silent {
		t.Fatalf("%s %s", o.State, detail(o))
	}
	if fx.stopped() || len(fx.updates()) == 0 || !fx.d.launcher.Kept(l1) {
		t.Fatalf("replaced without a turn, or no memory: %v", fx.fake.Joined())
	}
	eq(t, "", fx.marks())
	free()
	await(t, "the turn is free", func() bool { return fx.d.launcher.turns.Held() == 1 })
	if o := fx.converge(p); !o.Running || !fx.stopped() || len(fx.runsOf(lease(l1))) != 1 {
		t.Fatalf("%+v %s %v", o, detail(o), fx.fake.Joined())
	}
}

// Second review, N7: each look after one that timed out has twice the time,
// so a slow docker answers one, and the preparer is replaced once that finds
// nothing running, long before UnansweredMax, and not for want of an answer.
func TestASlowDockerAnswersALongerLookAndThePreparerGoesWhenIdle(t *testing.T) {
	fx := newFixture(t, withLook(20*time.Millisecond))
	fx.node.image(releaseImage)
	fx.fake.Hang("exec", 200*time.Millisecond) // a look of 320 ms answers
	fx.oldPreparerRuns()
	e := protocol.Estate{Leases: []protocol.LeaseEntry{preparer(l1, h2)}}
	began := fx.clock.Now()
	for range 8 {
		fx.apply(e)
		if fx.stopped() {
			break
		}
		fx.clock.add(execs.BackoffMax + time.Second)
	}
	if !fx.stopped() {
		t.Fatal("a look of 16 times the deadline did not answer")
	}
	if took := fx.clock.Now().Sub(began); took >= UnansweredMax/2 {
		t.Fatalf("took %s", took)
	}
	if strings.Contains(fx.logs.String(), "container: docker answered no look") {
		t.Fatal(fx.logs)
	}
}

// Second review, N7: a docker that answers no look at all, even the longest,
// keeps the preparer for UnansweredMax, warns of it once after
// UnansweredWarn, and replaces it then with a WARN.
func TestAPreparerDockerNeverAnswersALookIntoGoesAfterUnansweredMax(t *testing.T) {
	fx := newFixture(t, withLook(5*time.Millisecond))
	fx.node.image(releaseImage)
	fx.fake.Hang("exec", 2*time.Second) // longer than 16 looks of 5 ms
	fx.oldPreparerRuns()
	e := protocol.Estate{Leases: []protocol.LeaseEntry{preparer(l1, h2)}}
	fx.apply(e)
	began := fx.clock.Now()
	for fx.clock.Now().Sub(began) < UnansweredMax-execs.BackoffMax {
		fx.clock.add(execs.BackoffMax)
		if o := fx.apply(e)[l1]; o.State != protocol.LeaseRunning || fx.stopped() {
			t.Fatalf("after %s: %+v %s", fx.clock.Now().Sub(began), o, detail(o))
		}
	}
	if n := strings.Count(fx.logs.String(), "as docker answered no look into it"); n != 1 {
		t.Fatalf("warned %d times: %s", n, fx.logs)
	}
	fx.clock.add(execs.BackoffMax)
	fx.apply(e)
	if !fx.stopped() {
		t.Fatal("still kept after UnansweredMax")
	}
	// the desk must see which node and which container (qits-4294)
	name, err := names.New(target).Container(l1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fx.logs.String(), "level=WARN msg=\"system-runner of target "+target+" keeps lease "+l1+"'s old container "+name+", as docker answered no look into it for 15 min") {
		t.Fatal(fx.logs)
	}
	if !strings.Contains(fx.logs.String(), "level=WARN msg=\"system-runner of target "+target+" replaces lease "+l1+"'s container "+name+": docker answered no look into it for 60 min") {
		t.Fatal(fx.logs)
	}
}

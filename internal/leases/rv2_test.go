package leases

import (
	"context"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/execs"
)

// N1a: Go is cut off in a replacement; a Java runner finishes it and ignores the file; Go comes back later.
func TestRv2AStaleMarkRemovesNoHealthyWorkspace(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	fx.look()
	fx.node.script("rm", 1, "", "Error response from daemon: driver failed removing container")
	fx.converge(workspace(l1, h2))
	fx.node.unscript("rm")
	eq(t, l1, fx.marks())
	// the Java runner replaced it: healthy, of the estate's own spec
	c := fx.node.seen(l1, "running", 0, "WORKSPACE", h2, mounts(work("ws-42")))
	c.id = "made-by-java"
	fx.fake.Reset()
	next := fx.successor()
	_ = next.Estate(context.Background(), protocol.Estate{Leases: []protocol.LeaseEntry{workspace(l1, h2)}})
	next.Converge(context.Background(), workspace(l1, h2), fx.images)
	if fx.touched("stop", lease(l1)) || fx.touched("rm", lease(l1)) {
		t.Fatalf("a healthy workspace was removed for a stale mark: %v", fx.fake.Joined())
	}
}

// N1b: the successor reads the file while the old runner is at the replacement, which then finishes.
func TestRv2AMarkReadDuringAReplacementRemovesNotTheNewContainer(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	fx.look()
	var next *Domain
	var once sync.Once
	fx.fake.OnStart(func(argv []string) {
		if argv[0] == "rm" {
			once.Do(func() { next = fx.successor() })
		}
	})
	if o := fx.converge(workspace(l1, h2)); !o.Running {
		t.Fatalf("%+v", o)
	}
	eq(t, "", fx.marks())
	fx.fake.OnStart(nil)
	fx.fake.Reset()
	_ = next.Estate(context.Background(), protocol.Estate{Leases: []protocol.LeaseEntry{workspace(l1, h2)}})
	next.Converge(context.Background(), workspace(l1, h2), fx.images)
	if fx.touched("stop", lease(l1)) || fx.touched("rm", lease(l1)) {
		t.Fatalf("the container the old runner just made was removed: %v", fx.fake.Joined())
	}
}

// N5: a preparer nothing can be read of, docker answering an error or timing out in turns.
func TestRv2APreparerWhoseLooksAlwaysTimeOutIsReplacedSomeDay(t *testing.T) {
	fx := newFixture(t, withLook(20*time.Millisecond))
	fx.node.image(releaseImage)
	fx.fake.Hang("exec", 200*time.Millisecond)
	fx.oldPreparerRuns()
	e := protocol.Estate{Leases: []protocol.LeaseEntry{preparer(l1, h2)}}
	for range 24 {
		fx.apply(e)
		fx.clock.add(execs.BackoffMax + time.Second)
	}
	if !fx.stopped() {
		t.Fatal("the old preparer still runs after two hours")
	}
}

// N6: a kept preparer's memory change while three makings run.
func TestRv2AKeptPreparersMemoryDoesNotWaitForATurn(t *testing.T) {
	fx := newFixture(t)
	fx.oldPreparerRuns() // its new image is not here: it is kept
	for _, id := range []string{"x", "y", "z"} {
		release := make(chan struct{})
		in := make(chan struct{})
		go fx.d.launcher.turns.Run(id, func() { fx.d.launcher.turns.Begin(id, nil, true); close(in); <-release })
		<-in
		defer close(release)
	}
	p := preparer(l1, h2)
	p.Memory = str("9g")
	o := fx.converge(p)
	if len(fx.updates()) == 0 {
		t.Fatalf("not set: %s %s", o.State, detail(o))
	}
}

// control: the same without three makings under way.
func TestRv2ControlAKeptPreparersMemoryIsSet(t *testing.T) {
	fx := newFixture(t)
	fx.oldPreparerRuns()
	p := preparer(l1, h2)
	p.Memory = str("9g")
	fx.converge(p)
	if len(fx.updates()) == 0 {
		t.Fatal("not set")
	}
}

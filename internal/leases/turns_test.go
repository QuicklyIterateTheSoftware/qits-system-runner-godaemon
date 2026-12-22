package leases

import (
	"slices"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"
)

type kicked struct {
	mu  sync.Mutex
	ids []string
}

func (k *kicked) kick(ids ...string) { k.mu.Lock(); k.ids = append(k.ids, ids...); k.mu.Unlock() }
func (k *kicked) take() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := k.ids
	k.ids = nil
	return out
}

// run holds a's run open until the returned func is called, after asking.
func holds(t *testing.T, turns *Turns, lease string, alone []string, making bool) (bool, func()) {
	t.Helper()
	got, release, done := make(chan bool), make(chan struct{}), make(chan struct{})
	go func() {
		turns.Run(lease, func() { got <- turns.Begin(lease, alone, making); <-release })
		close(done)
	}()
	return <-got, func() { close(release); <-done }
}

func TestAtMostMakingsAtOnceAndTheyAreGivenInTheOrderAsked(t *testing.T) {
	k := &kicked{}
	turns := NewTurns(3, k.kick, nil)
	var ends []func()
	for _, id := range []string{"a", "b", "c"} {
		ok, end := holds(t, turns, id, nil, true)
		if !ok {
			t.Fatal(id)
		}
		ends = append(ends, end)
	}
	for _, id := range []string{"d", "e"} {
		turns.Run(id, func() {
			if turns.Begin(id, nil, true) {
				t.Fatal(id)
			}
		})
	}
	eq(t, []string{"d", "e"}, turns.Waiting())
	if ok, end := holds(t, turns, "x", nil, false); !ok { // what makes nothing counts no making
		t.Fatal("x")
	} else {
		end()
	}
	ends[0]()
	eq(t, []string{"d"}, k.take())
	eq(t, []string{"e"}, turns.Waiting())
	// a newcomer finds d's turn held for it
	turns.Run("f", func() {
		if turns.Begin("f", nil, true) {
			t.Fatal("f took d's turn")
		}
	})
	turns.Run("d", func() {
		if !turns.Begin("d", nil, true) {
			t.Fatal("d's own turn")
		}
	})
	eq(t, []string{"e"}, k.take())
	ends[1]()
	ends[2]()
	eq(t, []string{"f"}, k.take())
}

func TestOneMakingAtATimeOnAVolumeAndOnTheBuilder(t *testing.T) {
	k := &kicked{}
	turns := NewTurns(3, k.kick, nil)
	ok, end := holds(t, turns, "a", []string{"vol", "git"}, true)
	if !ok {
		t.Fatal("a")
	}
	turns.Run("b", func() {
		if turns.Begin("b", []string{"git"}, true) {
			t.Fatal("b on a's git volume")
		}
	})
	okC, endC := holds(t, turns, "c", []string{"other", theBuilder}, true)
	if !okC {
		t.Fatal("c")
	}
	turns.Run("d", func() {
		if turns.Begin("d", []string{theBuilder}, true) {
			t.Fatal("two image builds")
		}
	})
	end()
	eq(t, []string{"b"}, k.take())
	endC()
	eq(t, []string{"d"}, k.take())
}

// A lease that waits and then is ended, or runs, does not ask again: it holds no turn.
func TestALeaseThatDoesNotAskAgainDropsItsWaitAndItsTurn(t *testing.T) {
	k := &kicked{}
	turns := NewTurns(1, k.kick, nil)
	_, end := holds(t, turns, "a", nil, true)
	for _, id := range []string{"b", "c"} {
		turns.Run(id, func() { turns.Begin(id, nil, true) })
	}
	turns.Run("b", func() {}) // ended meanwhile
	eq(t, []string{"c"}, turns.Waiting())
	end()
	eq(t, []string{"c"}, k.take())
	turns.Run("c", func() {}) // runs already: never asks
	eq(t, 0, turns.Held())
	turns.Run("d", func() {
		if !turns.Begin("d", nil, true) {
			t.Fatal("c's turn is left")
		}
	})
}

// A turn given while the lease's convergence still runs is for its next one.
func TestATurnGivenDuringARunIsForTheNext(t *testing.T) {
	k := &kicked{}
	turns := NewTurns(1, k.kick, nil)
	_, endA := holds(t, turns, "a", nil, true)
	got, release, done := make(chan bool), make(chan struct{}), make(chan struct{})
	go func() {
		turns.Run("b", func() { got <- turns.Begin("b", nil, true); <-release })
		close(done)
	}()
	if <-got {
		t.Fatal("b")
	}
	endA()
	eq(t, []string{"b"}, k.take())
	close(release)
	<-done
	eq(t, 1, turns.Held())
	turns.Run("b", func() {
		if !turns.Begin("b", nil, true) {
			t.Fatal("b's next run")
		}
	})
}

// One whose lane never runs again (no estate on this connection) keeps it GivenFor.
func TestAGivenTurnWhoseLaneDoesNotRunIsDroppedAfterGivenFor(t *testing.T) {
	k := &kicked{}
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	turns := NewTurns(1, k.kick, clock)
	_, endA := holds(t, turns, "a", nil, true)
	turns.Run("b", func() { turns.Begin("b", nil, true) })
	endA()
	eq(t, []string{"b"}, k.take())
	turns.Run("c", func() {
		if turns.Begin("c", nil, true) {
			t.Fatal("b's turn")
		}
	})
	mu.Lock()
	now = now.Add(GivenFor)
	mu.Unlock()
	turns.Run("d", func() {
		if turns.Begin("d", nil, true) {
			t.Fatal("c waited first")
		}
	})
	eq(t, []string{"c"}, k.take())
}

// The launcher: a lease that waits says so, holds its slot (silent), is
// kicked when a turn is free and can be ended meanwhile; a memory change
// takes no turn.
func TestALeaseThatWaitsForItsTurnIsKickedAndCanBeEnded(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	running := workspace(l1, h1)
	running.Memory = str("2g")
	in, out := make(chan struct{}, Makings), make(chan struct{})
	fx.fake.OnStart(func(argv []string) {
		if argv[0] == "create" && !slices.Contains(argv, lease(l2)) {
			in <- struct{}{}
			<-out
		}
	})
	var wg sync.WaitGroup
	for i := range Makings {
		e := workspace("00000000-0000-4000-8000-00000000000"+string(rune('0'+i)), h1)
		e.WorkVolume = str("ws-" + string(rune('a'+i)))
		wg.Add(1)
		go func() { defer wg.Done(); fx.converge(e) }()
		<-in
	}
	fx.drainKicks()
	waiting := workspace(l2, h1)
	waiting.WorkVolume = str("ws-w")
	o := fx.converge(waiting)
	if o.State != protocol.LeaseStarting || !o.Silent || detail(o) != WaitsForTurn {
		t.Fatalf("%+v", o)
	}
	if o := fx.converge(running); !o.Running { // its memory: no turn
		t.Fatalf("%+v", o)
	}
	if !slices.ContainsFunc(fx.fake.Joined(), func(c string) bool { return len(c) > 6 && c[:6] == "update" }) {
		t.Fatal(fx.fake.Joined())
	}
	close(out)
	wg.Wait()
	select {
	case ids := <-fx.kicks:
		eq(t, l2, string(ids[0]))
	case <-time.After(5 * time.Second):
		t.Fatal("never kicked")
	}
	ended := waiting
	ended.Desired = protocol.DesiredEnded
	if o := fx.converge(ended); o.State != protocol.LeaseEnded {
		t.Fatalf("%+v", o)
	}
	eq(t, 0, fx.d.launcher.turns.Held())
}

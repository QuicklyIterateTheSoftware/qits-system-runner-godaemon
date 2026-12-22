package leases

import (
	"slices"
	"sync"
	"time"
)

// Makings is how many lease containers are made at once on the node
// (qits-4383). When docker is slow it is the disk, and more makings only add
// load (qits-4386); with one or two, a call that hangs to its deadline would
// stop or halve all making. Java: LeaseLanes.MAKINGS.
const Makings = 3

// GivenFor is how long a turn given to a waiting lease is kept for it when its
// lane does not run: a convergence the dispatcher skips (no estate on this
// connection) must not hold a making for ever.
const GivenFor = 2 * time.Minute

// WaitsForTurn is the detail of a lease that waits for its turn to be made.
const WaitsForTurn = "waits for its turn to be made"

// theBuilder is what the makings of image builds hold alone: each checks, and
// may replace, the one shared builder.
const theBuilder = "\x00builder"

// Turns is who may make a lease's container at the same time (qits-4383).
// Java: LeaseLanes' turns, over the Go runner's lanes, where each lease
// converges on its own lane.
//
// A making (a container made, replaced, started or taken over) takes a turn:
// at most Makings at once, and one at a time on a work volume (with a
// request's git volume) and on the builder. A turn is taken whole or not at
// all, and nobody waits for one: a convergence that gets none returns STARTING
// (WaitsForTurn), and once one is free its lease is given it, in the order
// they asked, and kicked. A turn ends with the convergence that took it. So no
// deadlock, and a lease that waits to be made can still be ended. Memory
// changes and ends take no turn.
//
// A turn given to a lease is for its next convergence; one that does not ask
// again (the lease ended, or runs) drops it, and so does one whose lane does
// not run within GivenFor.
type Turns struct {
	max  int
	kick func(leaseIDs ...string)
	now  func() time.Time

	mu      sync.Mutex
	held    map[string]turn
	given   map[string]time.Time
	waiting []string
	asks    map[string]turn
	running map[string]int
	asked   map[string]bool
}

type turn struct {
	alone  []string
	making bool
}

// NewTurns is the node's turns; kick converges the leases given one.
func NewTurns(max int, kick func(leaseIDs ...string), now func() time.Time) *Turns {
	if now == nil {
		now = time.Now
	}
	return &Turns{max: max, kick: kick, now: now, held: map[string]turn{}, given: map[string]time.Time{},
		asks: map[string]turn{}, running: map[string]int{}, asked: map[string]bool{}}
}

// Run is one convergence of leaseID: a turn it takes ends with fn, and one it
// waited for and does not ask for again in fn is dropped.
func (t *Turns) Run(leaseID string, fn func()) {
	t.mu.Lock()
	t.running[leaseID]++
	delete(t.asked, leaseID)
	delete(t.given, leaseID) // held for this run, until it asks or ends
	t.mu.Unlock()
	defer t.end(leaseID)
	fn()
}

func (t *Turns) end(leaseID string) {
	t.mu.Lock()
	if t.running[leaseID] <= 1 {
		delete(t.running, leaseID)
	} else {
		t.running[leaseID]--
	}
	if !t.asked[leaseID] {
		t.unwait(leaseID)
	}
	delete(t.asked, leaseID)
	if _, given := t.given[leaseID]; !given { // else it was given while it ran, for its next run
		delete(t.held, leaseID)
	}
	kicks := t.give("")
	t.mu.Unlock()
	t.kickAll(kicks)
}

// Begin reports whether leaseID may make its container now, holding alone by
// itself and counting as a making when making; it lasts until its Run ends.
// When not, the lease is given the turn and kicked once it is free.
func (t *Turns) Begin(leaseID string, alone []string, making bool) bool {
	want := turn{alone: slices.Clone(alone), making: making}
	t.mu.Lock()
	t.asked[leaseID] = true
	delete(t.held, leaseID)
	delete(t.given, leaseID)
	// a turn given to it is its own; what it does not need of it is another's
	ok := t.free(want)
	if ok {
		t.unwait(leaseID)
		t.held[leaseID] = want
	} else {
		if _, waits := t.asks[leaseID]; !waits {
			t.waiting = append(t.waiting, leaseID)
		}
		t.asks[leaseID] = want // at its old place, when it waits already
	}
	kicks := t.give(leaseID)
	t.mu.Unlock()
	t.kickAll(kicks)
	return ok
}

// Waiting is the leases that wait for a turn, in order.
func (t *Turns) Waiting() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.waiting)
}

// Held is how many turns are held or given now.
func (t *Turns) Held() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.held)
}

func (t *Turns) makings() int {
	n := 0
	for _, h := range t.held {
		if h.making {
			n++
		}
	}
	return n
}

func (t *Turns) free(want turn) bool {
	for _, h := range t.held {
		if !disjoint(h.alone, want.alone) {
			return false
		}
	}
	return !want.making || t.makings() < t.max
}

func disjoint(a, b []string) bool {
	for _, x := range a {
		if slices.Contains(b, x) {
			return false
		}
	}
	return true
}

func (t *Turns) unwait(leaseID string) {
	if _, ok := t.asks[leaseID]; !ok {
		return
	}
	delete(t.asks, leaseID)
	t.waiting = slices.DeleteFunc(t.waiting, func(w string) bool { return w == leaseID })
}

// give hands the turns now free to the leases that wait, in order, but skip,
// which asks itself now, and is whom to kick. A given turn whose lane did not
// run within GivenFor is dropped first. Under mu.
func (t *Turns) give(skip string) []string {
	now := t.now()
	for id, at := range t.given {
		if t.running[id] == 0 && !now.Before(at.Add(GivenFor)) {
			delete(t.given, id)
			delete(t.held, id)
		}
	}
	var kicks []string
	for _, w := range slices.Clone(t.waiting) {
		if w == skip || t.running[w] > 0 && !t.asked[w] {
			continue // works and did not ask again in this run: it may not
		}
		want := t.asks[w]
		if !t.free(want) {
			continue
		}
		t.unwait(w)
		t.held[w] = want
		t.given[w] = now
		kicks = append(kicks, w)
	}
	return kicks
}

func (t *Turns) kickAll(ids []string) {
	if len(ids) > 0 && t.kick != nil {
		t.kick(ids...)
	}
}

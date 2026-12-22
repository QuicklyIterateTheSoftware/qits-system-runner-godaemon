package session

import "sync"

// gate holds domain frames back until an Ack is handled (qits-2513). Java:
// RunnerRuntime.AckGate. A connection starts with a shut gate that its first
// Ack claims; a later Ack replaces an open gate with a new shut one, so frames
// behind a re-sent Ack wait for that Ack too, and frames before it do not.
type gate struct {
	once    sync.Once
	done    chan struct{}
	mu      sync.Mutex
	claimed bool
}

func newGate() *gate { return &gate{done: make(chan struct{})} }

// claim takes the gate for an Ack; false when it was already claimed or open.
func (g *gate) claim() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-g.done:
		return false
	default:
	}
	if g.claimed {
		return true // joined: an earlier Ack's handling still runs; both open it
	}
	g.claimed = true
	return true
}

// handled opens the gate.
func (g *gate) handled() { g.once.Do(func() { close(g.done) }) }

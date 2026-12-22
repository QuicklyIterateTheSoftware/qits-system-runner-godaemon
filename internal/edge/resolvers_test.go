package edge

import (
	"context"
	"sync"
	"testing"
	"time"
)

// movableClock stands still until the test moves it.
type movableClock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *movableClock {
	return &movableClock{now: time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)}
}

func (c *movableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *movableClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// NodeResolversTest (qits-2091): qits-dns's before the node tunnel's, no
// choice at all where the node has the overlay without qits-dns (qits-3261),
// the node asked at most once a minute, and a choice that panics read as none.

type resolversFixture struct {
	platformAsked, tunnelAsked int
	platform                   Lookup
	tunnel                     []string
	clock                      *movableClock
	resolvers                  *NodeResolvers
}

func newResolversFixture() *resolversFixture {
	f := &resolversFixture{clock: newClock()}
	f.resolvers = NewNodeResolvers(
		func(context.Context) Lookup { f.platformAsked++; return f.platform },
		func() []string { f.tunnelAsked++; return f.tunnel },
		f.clock.Now, nil)
	return f
}

func first(list []string) string {
	if len(list) == 0 {
		return ""
	}
	return list[0]
}

func TestTheNodeIsAskedOncePerMinuteAndTheAnswerKeptInBetween(t *testing.T) {
	f := newResolversFixture()
	eq(t, 0, len(f.resolvers.Last()), "nothing before the first ask")
	check(t, f.resolvers.Due())
	eq(t, 0, len(f.resolvers.Choice(bg)))
	eq(t, 1, f.tunnelAsked)

	f.tunnel = []string{TunnelDNSAddress, "192.168.188.1"}
	f.clock.advance(59 * time.Second)
	check(t, !f.resolvers.Due())
	eq(t, 0, len(f.resolvers.Choice(bg)), "still the cached answer")
	eq(t, 1, f.platformAsked)
	eq(t, 1, f.tunnelAsked)

	f.clock.advance(time.Second)
	eq(t, TunnelDNSAddress, first(f.resolvers.Choice(bg)))
	eq(t, []string{TunnelDNSAddress, "192.168.188.1"}, f.resolvers.Last())
	eq(t, 2, f.tunnelAsked)
	f.resolvers.Choice(bg)
	f.resolvers.Choice(bg)
	eq(t, 2, f.platformAsked, "one ask per minute")
	eq(t, 2, f.tunnelAsked)
}

func TestQitsDnsWinsAndTheTunnelIsThenNotAsked(t *testing.T) {
	f := newResolversFixture()
	f.platform = Lookup{VIP: "10.231.0.110", Upstreams: []string{"185.12.64.1"}, Overlay: true}
	f.tunnel = []string{TunnelDNSAddress}

	eq(t, []string{"10.231.0.110", "185.12.64.1"}, f.resolvers.Choice(bg))
	eq(t, 0, f.tunnelAsked)
}

func TestTheOverlayWithoutQitsDnsIsNoChoiceAndNeverTheTunnel(t *testing.T) {
	// No lease is created there, so none may be reported stale against the tunnel either.
	f := newResolversFixture()
	f.platform = miss("no swarm service labelled for qits-dns")
	f.tunnel = []string{TunnelDNSAddress}

	eq(t, 0, len(f.resolvers.Choice(bg)))
	eq(t, 0, f.tunnelAsked)
}

func TestAChoiceThatPanicsIsNoneAndTheNextMinuteAsksAgain(t *testing.T) {
	f := newResolversFixture()
	asked := 0
	panicking := NewNodeResolvers(func(context.Context) Lookup { asked++; panic("docker is gone") },
		func() []string { return f.tunnel }, f.clock.Now, nil)

	eq(t, 0, len(panicking.Choice(bg)))
	f.clock.advance(CacheFor)
	eq(t, 0, len(panicking.Choice(bg)))
	eq(t, 2, asked)
}

// SteadyResolversTest (qits-2260): a short miss keeps the resolvers, a
// lasting one drops them, and a reply is taken at once.

var tunnelList = []string{"100.96.0.1", "10.255.255.254"}

func TestAOneOffEmptyAnswerKeepsTheResolvers(t *testing.T) {
	clock := newClock()
	probe := tunnelList
	steady := NewSteadyResolvers(func() []string { return probe }, clock.Now, 0, nil)
	eq(t, tunnelList, steady.Get())

	probe = nil
	clock.advance(30 * time.Second)
	eq(t, tunnelList, steady.Get(), "a missed reply is not the tunnel gone")
	clock.advance(30 * time.Second)
	eq(t, tunnelList, steady.Get())

	probe = tunnelList
	eq(t, tunnelList, steady.Get())
	probe = nil
	steady.Get()
	clock.advance(SteadyHold - time.Second)
	eq(t, tunnelList, steady.Get(), "a reply in between starts the wait over")
}

func TestALastingEmptyAnswerDropsTheResolvers(t *testing.T) {
	clock := newClock()
	probe := tunnelList
	steady := NewSteadyResolvers(func() []string { return probe }, clock.Now, 0, nil)
	steady.Get()

	probe = nil
	eq(t, tunnelList, steady.Get())
	clock.advance(SteadyHold)
	eq(t, 0, len(steady.Get()), "the tunnel is gone after the hold")
}

func TestAReplyIsTakenAtOnceAndTheFirstAnswerAsItIs(t *testing.T) {
	clock := newClock()
	var probe []string
	steady := NewSteadyResolvers(func() []string { return probe }, clock.Now, 0, nil)
	eq(t, 0, len(steady.Get()), "nothing to keep on the first ask")
	probe = tunnelList
	eq(t, tunnelList, steady.Get(), "the tunnel coming up counts at once")
	moved := []string{"100.96.0.1", "192.168.188.1"}
	probe = moved
	eq(t, moved, steady.Get(), "a changed upstream counts at once")
}

func TestAPanickingProbeCountsAsAnEmptyAnswer(t *testing.T) {
	steady := NewSteadyResolvers(func() []string { panic("boom") }, newClock().Now, 0, nil)
	eq(t, 0, len(steady.Get()))
}

func TestTheHoldIsLoggedAsJavaWritesADuration(t *testing.T) {
	eq(t, "PT5M", javaDuration(SteadyHold))
	eq(t, "PT1M30S", javaDuration(90*time.Second))
	eq(t, "PT1H", javaDuration(time.Hour))
}

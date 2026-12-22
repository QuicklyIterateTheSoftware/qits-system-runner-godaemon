package edge

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// CacheFor is how long one NodeResolvers answer is kept. Java: NodeResolvers.CACHE_FOR.
const CacheFor = 60 * time.Second

// NodeResolvers is the node's current resolver choice (qits-2091): the list a
// lease created now would get, whose first address is what a lease's
// resolvers are stale against. On the platform host that is qits-dns's list,
// or none when it cannot be made (then no lease is created, so none is
// stale, and the tunnel is not asked). Off it, the node tunnel's list. Asked
// of the node at most once per CacheFor; a choice that cannot be made is
// none, and the previous answer is not kept past its time. Never panics.
// Java: NodeResolvers (choice and last; the list rather than its first
// address, which is the Java's choice).
type NodeResolvers struct {
	platform func(ctx context.Context) Lookup
	tunnel   func() []string
	now      func() time.Time
	log      *slog.Logger

	mu     sync.Mutex
	cached []string
	asked  bool
	until  time.Time

	lastMu sync.Mutex
	last   []string
}

// NewNodeResolvers asks platform first, then tunnel.
func NewNodeResolvers(platform func(ctx context.Context) Lookup, tunnel func() []string, now func() time.Time, log *slog.Logger) *NodeResolvers {
	if now == nil {
		now = time.Now
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &NodeResolvers{platform: platform, tunnel: tunnel, now: now, log: log}
}

// Choice is the list a lease created now would resolve through, nil when it
// would keep the node's own resolvers; asked of the node at most once per
// CacheFor. It may wait on docker and on the tunnel's probe.
func (n *NodeResolvers) Choice(ctx context.Context) []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	now := n.now()
	if n.asked && now.Before(n.until) {
		return slices.Clone(n.cached)
	}
	answer := n.ask(ctx)
	n.cached, n.asked, n.until = answer, true, now.Add(CacheFor)
	n.lastMu.Lock()
	n.last = answer
	n.lastMu.Unlock()
	return slices.Clone(answer)
}

// Due reports whether the next Choice asks the node.
func (n *NodeResolvers) Due() bool {
	if !n.mu.TryLock() {
		return false // one is asking now
	}
	defer n.mu.Unlock()
	return !n.asked || !n.now().Before(n.until)
}

func (n *NodeResolvers) ask(ctx context.Context) (answer []string) {
	defer func() {
		if r := recover(); r != nil {
			n.log.Debug(fmt.Sprintf("system-runner could not tell its node's resolver choice: %v", r))
			answer = nil
		}
	}()
	lookup := n.platform(ctx)
	switch {
	case lookup.Found():
		return lookup.DNS()
	case lookup.Overlay:
		return nil
	default:
		return slices.Clone(n.tunnel())
	}
}

// Last is the last answer without asking the node and without waiting for a
// Choice that is asking it: nil before the first.
func (n *NodeResolvers) Last() []string {
	n.lastMu.Lock()
	defer n.lastMu.Unlock()
	return slices.Clone(n.last)
}

// SteadyHold is how long the probe must fail on every ask before the tunnel
// counts as gone. Java: SteadyResolvers.HOLD.
const SteadyHold = 5 * time.Minute

// SteadyResolvers is the tunnel's resolvers steady against a failing probe
// (qits-2260). A non-empty answer is taken at once; an empty one may only be
// a lost reply, so the last non-empty answer is kept until every ask for the
// hold has come back empty. The first ask is taken as it is. Never panics.
// Java: SteadyResolvers.
type SteadyResolvers struct {
	source func() []string
	now    func() time.Time
	hold   time.Duration
	log    *slog.Logger

	mu         sync.Mutex
	held       []string
	asked      bool
	emptySince time.Time
	empty      bool
}

// NewSteadyResolvers holds source's answers for hold (SteadyHold when 0).
func NewSteadyResolvers(source func() []string, now func() time.Time, hold time.Duration, log *slog.Logger) *SteadyResolvers {
	if now == nil {
		now = time.Now
	}
	if hold <= 0 {
		hold = SteadyHold
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &SteadyResolvers{source: source, now: now, hold: hold, log: log}
}

// Get is the resolvers held now.
func (s *SteadyResolvers) Get() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	answer := s.ask()
	if !s.asked || len(answer) > 0 || len(s.held) == 0 {
		if s.asked && !slices.Equal(s.held, answer) {
			s.log.Info(fmt.Sprintf("system-runner's builder resolvers change from %s to %s", javaList(s.held), javaList(answer)))
		}
		s.held, s.asked, s.empty = answer, true, false
		return slices.Clone(s.held)
	}
	now := s.now()
	if !s.empty {
		s.emptySince, s.empty = now, true
		s.log.Info(fmt.Sprintf("system-runner keeps the builder resolvers %s although the node tunnel did not answer;"+
			" they go if it does not answer for %s", javaList(s.held), javaDuration(s.hold)))
	} else if !now.Before(s.emptySince.Add(s.hold)) {
		s.log.Info(fmt.Sprintf("system-runner drops the builder resolvers %s: the node tunnel has not answered since %s",
			javaList(s.held), s.emptySince.UTC().Format(time.RFC3339Nano)))
		s.held, s.empty = nil, false
	}
	return slices.Clone(s.held)
}

func (s *SteadyResolvers) ask() (answer []string) {
	defer func() {
		if r := recover(); r != nil {
			answer = nil
		}
	}()
	return slices.Clone(s.source())
}

// javaDuration renders d as Java's Duration.toString does for whole units: PT5M, PT1M30S.
func javaDuration(d time.Duration) string {
	if d == 0 {
		return "PT0S"
	}
	out := "PT"
	if h := d / time.Hour; h > 0 {
		out += fmt.Sprintf("%dH", h)
		d -= h * time.Hour
	}
	if m := d / time.Minute; m > 0 {
		out += fmt.Sprintf("%dM", m)
		d -= m * time.Minute
	}
	if d > 0 {
		out += fmt.Sprintf("%gS", d.Seconds())
	}
	return out
}

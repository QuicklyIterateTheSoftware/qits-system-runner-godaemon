package dispatch

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
)

// Second review, N3: only a lease whose end was converged is ENDED while it
// is converged again; one that ran, and whose end is being converged for the
// first time, is STARTING until that is done, and ENDED after.
func TestALeaseWhoseEndIsConvergedTheFirstTimeIsNotEndedBeforeItIs(t *testing.T) {
	in, out := make(chan struct{}), make(chan struct{})
	l := &rvLeases{converge: func(_ context.Context, e protocol.LeaseEntry) leases.Outcome {
		if e.Desired == protocol.DesiredRunning {
			return leases.Outcome{State: protocol.LeaseRunning, Running: true}
		}
		close(in)
		<-out
		return leases.Outcome{State: protocol.LeaseEnded}
	}}
	d, s, ctx := start(t, l)
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("a", nil)}}, s)
	waitFor(t, "running", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.outcomes["a"].Running })
	e := entry("a", nil)
	e.Desired = protocol.DesiredEnded
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{e}}, s)
	<-in
	inv, _ := d.Inventory(ctx)
	if r := inv.Leases[0]; r.State != protocol.LeaseStarting {
		t.Fatalf("%s while its end is converged the first time", r.State)
	}
	close(out)
	waitFor(t, "ended", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.outcomes["a"].State == protocol.LeaseEnded })
	waitFor(t, "lane idle", func() bool { return !d.lanes.Pending(LeaseLane("a")) })
	inv, _ = d.Inventory(ctx)
	if r := inv.Leases[0]; r.State != protocol.LeaseEnded {
		t.Fatalf("%s after its end", r.State)
	}
}

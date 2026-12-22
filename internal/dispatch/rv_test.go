package dispatch

import (
	"context"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

type rvLeases struct {
	leases.Stub
	converge func(ctx context.Context, e protocol.LeaseEntry) leases.Outcome
	look     func() leases.Look
	removed  chan runner.LeaseID
}

func (l *rvLeases) Running(context.Context) ([]runner.LeaseID, error)      { return nil, nil }
func (l *rvLeases) OnAck(context.Context, protocol.Ack) error              { return nil }
func (l *rvLeases) Estate(context.Context, protocol.Estate) error          { return nil }
func (l *rvLeases) HoldWorkVolumes(context.Context, protocol.Estate) error { return nil }
func (l *rvLeases) Converge(ctx context.Context, e protocol.LeaseEntry, _ protocol.SlotImages) leases.Outcome {
	return l.converge(ctx, e)
}
func (l *rvLeases) Look(context.Context) (leases.Look, error) {
	if l.look != nil {
		return l.look(), nil
	}
	return leases.Look{}, nil
}
func (l *rvLeases) Remove(_ context.Context, id runner.LeaseID) leases.Outcome {
	l.removed <- id
	return leases.Outcome{State: protocol.LeaseEnded}
}
func (l *rvLeases) Exec(_ context.Context, r protocol.Exec) protocol.ExecResult {
	return protocol.ExecResult{RequestID: r.RequestID, Status: protocol.StatusNotFound}
}

func start(t *testing.T, l *rvLeases) (*Dispatcher, *fakeSession, context.Context) {
	l.removed = make(chan runner.LeaseID, 9)
	d, s := newDispatcher(t, l)
	ctx := context.Background()
	d.OnSessionStart(ctx, s, nil)
	d.OnAck(ctx, protocol.Ack{CapabilityVersion: 1, Slots: 4}, s)
	return d, s, ctx
}

// while the first convergence makes the container
func TestRvALeaseBeingMadeSaysWhyItWaits(t *testing.T) {
	in, out := make(chan struct{}), make(chan struct{})
	l := &rvLeases{converge: func(context.Context, protocol.LeaseEntry) leases.Outcome {
		close(in)
		<-out
		return leases.Outcome{State: protocol.LeaseRunning, Running: true}
	}}
	d, s, ctx := start(t, l)
	defer close(out)
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("a", nil)}}, s)
	<-in
	inv, _ := d.Inventory(ctx)
	if r := inv.Leases[0]; r.State == protocol.LeaseStarting && r.Detail == nil {
		t.Fatal("STARTING without a detail")
	}
}

// a look that listed the node before the container was there, read after the convergence ended
func TestRvAnOldListingOfALeaseJustMadeSaysWhyItWaits(t *testing.T) {
	why := "pulling img since 10:00"
	o := leases.Outcome{State: protocol.LeaseStarting, Detail: &why}
	l := &rvLeases{converge: func(context.Context, protocol.LeaseEntry) leases.Outcome { return o }}
	d, s, ctx := start(t, l)
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("a", nil)}}, s)
	waitFor(t, "pulling", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.outcomes["a"].Detail != nil })
	look, _ := d.look(ctx) // lists nothing yet
	o = leases.Outcome{State: protocol.LeaseRunning, Running: true}
	d.Kick("a")
	<-d.lanes.Barrier([]string{LeaseLane("a")})
	if r := d.inventoryOf(ctx, look).Leases[0]; r.Detail == nil {
		t.Fatalf("%s without a detail", r.State)
	}
}

// the lease is ended while docker makes its container
func TestRvALeaseEndedWhileItIsMadeIsNotReportedEnded(t *testing.T) {
	in, out := make(chan struct{}), make(chan struct{})
	l := &rvLeases{converge: func(_ context.Context, e protocol.LeaseEntry) leases.Outcome {
		if e.Desired == protocol.DesiredRunning {
			close(in)
			<-out
			return leases.Outcome{State: protocol.LeaseRunning, Running: true}
		}
		return leases.Outcome{State: protocol.LeaseEnded}
	}}
	d, s, ctx := start(t, l)
	defer close(out)
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("a", nil)}}, s)
	<-in
	e := entry("a", nil)
	e.Desired = protocol.DesiredEnded
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{e}}, s)
	inv, _ := d.Inventory(ctx)
	if inv.Leases[0].State == protocol.LeaseEnded {
		t.Fatal("ENDED while its container is being made")
	}
}

// a new process, a cancel before the first estate
func TestRvACancelBeforeTheFirstEstateRemovesNothing(t *testing.T) {
	d, s, ctx := start(t, &rvLeases{})
	_ = d
	d.OnFrame(ctx, protocol.Exec{RequestID: "x", Op: protocol.ExecCancel, LeaseID: "preparer"}, s)
	select {
	case id := <-d.a.Leases.(*rvLeases).removed:
		t.Fatalf("Leases.Remove(%s) before any estate", id)
	case <-time.After(300 * time.Millisecond):
	}
}

// Close: is the work under way finished?
func TestRvCloseLetsALaneFinishItsWork(t *testing.T) {
	in, cut := make(chan struct{}), make(chan bool, 1)
	l := &rvLeases{converge: func(ctx context.Context, _ protocol.LeaseEntry) leases.Outcome {
		close(in)
		select {
		case <-ctx.Done():
			cut <- true
		case <-time.After(500 * time.Millisecond):
			cut <- false
		}
		return leases.Outcome{}
	}}
	d, s, ctx := start(t, l)
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("a", nil)}}, s)
	<-in
	began := time.Now()
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	d.Close(c)
	if <-cut {
		t.Fatalf("the convergence was cut %s after Close", time.Since(began).Round(time.Millisecond))
	}
}

// the socket is lost; a pull settles (Kick of all) before the next estate
func TestRvNothingIsMadeFromAnEstateOfALostConnection(t *testing.T) {
	n := make(chan struct{}, 9)
	l := &rvLeases{converge: func(context.Context, protocol.LeaseEntry) leases.Outcome {
		n <- struct{}{}
		return leases.Outcome{State: protocol.LeaseStarting}
	}}
	d, s, ctx := start(t, l)
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("a", nil)}}, s)
	<-n
	d.OnSessionLost()
	d.Kick()
	select {
	case <-n:
		t.Fatal("converged from the lost connection's estate")
	case <-time.After(200 * time.Millisecond):
	}
}

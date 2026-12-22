package dispatch

import (
	"context"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
)

// qits-4383: a lease the estate stops listing while its container is made is
// not missing from the report, which qits-system reads as ended.
func TestALeaseNoLongerListedIsStartingWhileItsContainerIsMade(t *testing.T) {
	in, out := make(chan struct{}), make(chan struct{})
	l := &rvLeases{converge: func(context.Context, protocol.LeaseEntry) leases.Outcome {
		close(in)
		<-out
		return leases.Outcome{State: protocol.LeaseRunning, Running: true}
	}}
	d, s, ctx := start(t, l)
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("a", nil)}}, s)
	<-in
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{}}, s)
	inv, _ := d.Inventory(ctx)
	if len(inv.Leases) != 1 || inv.Leases[0].State != protocol.LeaseStarting || deref(inv.Leases[0].Detail) != beingMade {
		t.Fatalf("%+v", inv.Leases)
	}
	close(out)
	select {
	case <-l.removed:
	case <-time.After(5 * time.Second):
		t.Fatal("not removed")
	}
	<-d.lanes.Barrier([]string{LeaseLane("a")})
	if inv, _ := d.Inventory(ctx); len(inv.Leases) != 0 {
		t.Fatalf("%+v", inv.Leases)
	}
}

// A listed container that is STARTING with no word from its lane says so.
func TestAStartingContainerWithoutAReasonSaysItIsNotStarted(t *testing.T) {
	report := protocol.LeaseReport{LeaseID: "a", State: protocol.LeaseStarting}
	l := &rvLeases{converge: func(context.Context, protocol.LeaseEntry) leases.Outcome {
		return leases.Outcome{State: protocol.LeaseStarting}
	}, look: func() leases.Look { return leases.Look{Leases: []protocol.LeaseReport{report}} }}
	d, s, ctx := start(t, l)
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("a", nil)}}, s)
	waitFor(t, "converged", func() bool { d.mu.Lock(); defer d.mu.Unlock(); _, ok := d.outcomes["a"]; return ok })
	<-d.lanes.Barrier([]string{LeaseLane("a")})
	inv, _ := d.Inventory(ctx)
	if r := inv.Leases[0]; deref(r.Detail) != notStarted {
		t.Fatalf("%+v", r)
	}
	why := "pulling img since 10:00"
	l.converge = func(context.Context, protocol.LeaseEntry) leases.Outcome {
		return leases.Outcome{State: protocol.LeaseStarting, Detail: &why}
	}
	d.Kick("a")
	<-d.lanes.Barrier([]string{LeaseLane("a")})
	if inv, _ := d.Inventory(ctx); deref(inv.Leases[0].Detail) != why {
		t.Fatalf("the lane's own reason first: %+v", inv.Leases[0])
	}
}

// The lost connection's estate makes nothing; the next connection's does.
func TestTheNextConnectionsEstateConvergesAgain(t *testing.T) {
	n := make(chan struct{}, 9)
	l := &rvLeases{converge: func(context.Context, protocol.LeaseEntry) leases.Outcome {
		n <- struct{}{}
		return leases.Outcome{State: protocol.LeaseRunning, Running: true}
	}}
	d, s, ctx := start(t, l)
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("a", nil)}}, s)
	<-n
	d.OnSessionLost()
	d.OnSessionStart(ctx, s, nil)
	d.OnAck(ctx, protocol.Ack{CapabilityVersion: 1, Slots: 4}, s)
	d.Kick("a")
	select {
	case <-n:
		t.Fatal("converged before this connection's estate")
	case <-time.After(100 * time.Millisecond):
	}
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("a", nil)}}, s)
	select {
	case <-n:
	case <-time.After(5 * time.Second):
		t.Fatal("not converged")
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

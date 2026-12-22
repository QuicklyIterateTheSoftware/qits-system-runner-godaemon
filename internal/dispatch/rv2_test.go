package dispatch

import (
	"context"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
)

// N2: a look that takes longer than its tick; the rollover asks Quiescent once a second.
func TestRv2ASlowLookDoesNotKeepTheRunnerFromHandingOver(t *testing.T) {
	l := &rvLeases{look: func() leases.Look { time.Sleep(60 * time.Millisecond); return leases.Look{} }}
	d, _, _ := start(t, l)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(40 * time.Millisecond): // LookEvery, shorter than the look
				d.Report(false)
			}
		}
	}()
	time.Sleep(200 * time.Millisecond)
	for range 1500 {
		if d.Quiescent() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("never quiescent, no lease at work: %v", d.lanes.Running())
}

// N3: a lease that is over and has no container is converged again by each estate.
func TestRv2AnEndedLeaseStaysEndedWhileItIsConvergedAgain(t *testing.T) {
	block := make(chan struct{})
	in := make(chan struct{}, 9)
	first := true
	l := &rvLeases{converge: func(context.Context, protocol.LeaseEntry) leases.Outcome {
		if first {
			first = false
		} else {
			in <- struct{}{}
			<-block
		}
		return leases.Outcome{State: protocol.LeaseEnded}
	}}
	d, s, ctx := start(t, l)
	defer close(block)
	e := entry("a", nil)
	e.Desired = protocol.DesiredEnded
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{e}}, s)
	waitFor(t, "ended", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.outcomes["a"].State == protocol.LeaseEnded })
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{e}}, s) // any other lease changed
	<-in
	inv, _ := d.Inventory(ctx)
	if r := inv.Leases[0]; r.State != protocol.LeaseEnded {
		t.Fatalf("%s %s", r.State, *r.Detail)
	}
}

// N4: the first estate comes while the session's first look is under way.
func TestRv2AnEstateDuringTheFirstLookMakesNoExit(t *testing.T) {
	code := 143
	l := &rvLeases{converge: func(context.Context, protocol.LeaseEntry) leases.Outcome {
		return leases.Outcome{State: protocol.LeaseStarting}
	}}
	d, s, ctx := start(t, l)
	l.look = func() leases.Look { // Domain.Look had no estate yet when it judged the container
		d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("a", nil)}}, s)
		return leases.Look{Leases: []protocol.LeaseReport{{LeaseID: "a", State: protocol.LeaseExited, ExitCode: &code}}}
	}
	inv, _ := d.Inventory(ctx)
	if r := inv.Leases[0]; r.State == protocol.LeaseExited {
		t.Fatalf("%s %d", r.State, *r.ExitCode)
	}
}

// control: a look shorter than its tick.
func TestRv2ControlAQuickLook(t *testing.T) {
	l := &rvLeases{look: func() leases.Look { time.Sleep(10 * time.Millisecond); return leases.Look{} }}
	d, _, _ := start(t, l)
	for range 30 {
		d.Report(false)
		time.Sleep(40 * time.Millisecond)
		if d.Quiescent() {
			return
		}
	}
	t.Fatal("never quiescent")
}

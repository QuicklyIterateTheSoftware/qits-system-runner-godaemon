package dispatch

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/housekeeping"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

const unreadWhy = "unknown spec.mountPolicy: STANDARD"

// keptHousekeeping records the leases an estate's reconcile keeps.
type keptHousekeeping struct {
	*housekeeping.Stub
	kept chan []runner.LeaseID
}

func (h *keptHousekeeping) Reconcile(_ context.Context, listed []runner.LeaseID) error {
	h.kept <- listed
	return nil
}

func unreadEstate(unread string, readable ...string) runner.PartialEstate {
	e := estateOf(nil, readable...)
	stand := entry(unread, nil)
	stand.Spec = nil
	e.Leases = append(e.Leases, stand)
	return runner.PartialEstate{Estate: e, Unread: map[runner.LeaseID]string{runner.LeaseID(unread): unreadWhy}}
}

func reportOf(s *fakeSession, id string) (protocol.LeaseReport, bool) {
	inv, _ := lastInventory(s)
	for _, r := range inv.Leases {
		if r.LeaseID == id {
			return r, true
		}
	}
	return protocol.LeaseReport{}, false
}

// qits-4809: a lease that cannot be read is neither made nor taken as gone; the others start and
// end. With no container it is reported FAILED, so that qits-system does not wait for it.
func TestAnUnreadableLeaseIsFailedAndTheOthersConverge(t *testing.T) {
	l := &slowLeases{}
	hk := &keptHousekeeping{kept: make(chan []runner.LeaseID, 16)}
	d, s := newDispatcherAreas(t, func(runner.Env) leases.Leases { return l }, func(a *Areas) {
		hk.Stub = a.Housekeeping.(*housekeeping.Stub)
		a.Housekeeping = hk
	})
	var log bytes.Buffer
	d.log = slog.New(slog.NewTextHandler(&log, nil))
	ctx := context.Background()
	d.OnSessionStart(ctx, s, nil)
	d.OnAck(ctx, protocol.Ack{CapabilityVersion: 1, Slots: 4}, s)
	d.OnFrame(ctx, estateOf(nil, "old"), s)
	waitFor(t, "the readable lease runs", func() bool { _, ok := l.seen("converge done", "old"); return ok })
	<-hk.kept

	for range 3 {
		d.OnFrame(ctx, unreadEstate("bad", "new"), s)
		<-d.lanes.Barrier([]string{laneConverge})
	}
	waitFor(t, "a readable lease started", func() bool { _, ok := l.seen("converge done", "new"); return ok })
	waitFor(t, "a lease the estate dropped ended", func() bool { _, ok := l.seen("remove", "old"); return ok })
	waitFor(t, "the unreadable one is FAILED", func() bool {
		r, ok := reportOf(s, "bad")
		return ok && r.State == protocol.LeaseFailed && strings.Contains(*r.Detail, unreadWhy)
	})
	if kept := <-hk.kept; !slices.Contains(kept, "bad") {
		t.Fatalf("the reconcile keeps %v", kept)
	}
	d.Kick("bad")
	d.Kick()
	if did := l.order("bad"); len(did) != 0 {
		t.Fatalf("the unreadable lease: %v", did)
	}
	d.Close(ctx)
	if got := log.String(); strings.Count(got, "level=ERROR") != 1 || !strings.Contains(got, "lease bad: "+unreadWhy) {
		t.Fatal(got)
	}
}

// A running lease whose new spec cannot be read runs on and is reported so: FAILED would end it.
// Once it can be read again it converges.
func TestARunningLeaseThatBecomesUnreadableRunsOn(t *testing.T) {
	l := &slowLeases{}
	d, s := newDispatcher(t, l)
	ctx := context.Background()
	d.OnSessionStart(ctx, s, nil)
	d.OnAck(ctx, protocol.Ack{CapabilityVersion: 1, Slots: 4}, s)
	d.OnFrame(ctx, estateOf(nil, "a"), s)
	waitFor(t, "it runs", func() bool { return slices.Contains(s.Held(), "a") })

	d.OnFrame(ctx, unreadEstate("a", "b"), s)
	waitFor(t, "the other one runs", func() bool { return slices.Contains(s.Held(), "b") })
	d.Report(true)
	<-d.lanes.Barrier([]string{laneConverge, laneReport})
	if r, ok := reportOf(s, "a"); !ok || r.State != protocol.LeaseRunning || !slices.Contains(s.Held(), "a") {
		t.Fatalf("%+v %v held %v", r, ok, s.Held())
	}
	if did := l.order("a"); !slices.Equal(did, []string{"converge start", "converge done"}) {
		t.Fatalf("it was touched: %v", did)
	}

	d.OnFrame(ctx, estateOf(nil, "a", "b"), s)
	waitFor(t, "it converges again", func() bool { return len(l.order("a")) == 4 })
}

// A container that is made and not started has nobody left to start it.
func TestAnUnreadableLeaseWhoseContainerNeverStartedIsFailed(t *testing.T) {
	l := &scriptedLeases{}
	l.set(leases.Outcome{}, protocol.LeaseReport{LeaseID: "a", State: protocol.LeaseStarting},
		protocol.LeaseReport{LeaseID: "b", State: protocol.LeaseExited})
	d, s := newDispatcher(t, l)
	ctx := context.Background()
	d.OnSessionStart(ctx, s, nil)
	d.OnAck(ctx, protocol.Ack{CapabilityVersion: 1, Slots: 4}, s)
	e := unreadEstate("a")
	e.Leases = append(e.Leases, unreadEstate("b").Leases...)
	e.Unread["b"] = unreadWhy
	d.OnFrame(ctx, e, s)
	waitFor(t, "FAILED, and the exit of the other one", func() bool {
		a, _ := reportOf(s, "a")
		b, _ := reportOf(s, "b")
		return a.State == protocol.LeaseFailed && b.State == protocol.LeaseExited
	})
}

// A container still being made from the last readable entry is not failed before it is there.
func TestALeaseThatBecomesUnreadableWhileItIsMadeIsNotFailed(t *testing.T) {
	l := &slowLeases{releaseA: make(chan struct{}), slowID: "a"}
	d, s := newDispatcher(t, l)
	ctx := context.Background()
	d.OnSessionStart(ctx, s, nil)
	d.OnAck(ctx, protocol.Ack{CapabilityVersion: 1, Slots: 4}, s)
	d.OnFrame(ctx, estateOf(nil, "a"), s)
	waitFor(t, "it is being made", func() bool { _, ok := l.seen("converge start", "a"); return ok })
	d.Kick("a") // queued behind the first, and run when the lease is unreadable
	d.OnFrame(ctx, unreadEstate("a"), s)
	<-d.lanes.Barrier([]string{laneConverge})
	d.Report(true)
	<-d.lanes.Barrier([]string{laneReport})
	if r, ok := reportOf(s, "a"); !ok || r.State != protocol.LeaseStarting {
		t.Fatalf("%+v", r)
	}
	close(l.releaseA)
	waitFor(t, "it runs", func() bool { r, _ := reportOf(s, "a"); return r.State == protocol.LeaseRunning })
	<-d.lanes.Barrier([]string{LeaseLane("a")})
	if did := l.order("a"); len(did) != 2 {
		t.Fatalf("converged although it is unreadable: %v", did)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.sent {
		if inv, ok := f.(protocol.Inventory); ok && len(inv.Leases) > 0 && inv.Leases[0].State == protocol.LeaseFailed {
			t.Fatal("it was reported FAILED")
		}
	}
}

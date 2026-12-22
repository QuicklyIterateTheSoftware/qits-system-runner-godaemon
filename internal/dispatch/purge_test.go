package dispatch

import (
	"context"
	"slices"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/housekeeping"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// purgingHousekeeping records every volume Purge was asked to remove.
type purgingHousekeeping struct {
	*housekeeping.Stub
	mu     sync.Mutex
	purged []string
}

func (h *purgingHousekeeping) Purge(_ context.Context, e protocol.Estate) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.purged = append(h.purged, e.Purges...)
	return nil
}

func (h *purgingHousekeeping) volumes() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.purged)
}

func estateOf(purges []string, ids ...string) protocol.Estate {
	e := protocol.Estate{Purges: purges}
	for _, id := range ids {
		e.Leases = append(e.Leases, entry(id, nil))
	}
	return e
}

// On a busy node a newer estate arrives before the older one's leases have
// converged, every time: the purge every later estate still asks for is made
// all the same, and one the newest estate no longer asks for is not. Java
// purges on every estate.
func TestEstatesArrivingFasterThanASlowLaneDrainsStillGetTheirPurge(t *testing.T) {
	l := &slowLeases{releaseA: make(chan struct{}), slowID: "lease-a"}
	defer close(l.releaseA)
	hk := &purgingHousekeeping{}
	d, s := newDispatcherAreas(t, func(runner.Env) leases.Leases { return l }, func(a *Areas) {
		hk.Stub = a.Housekeeping.(*housekeeping.Stub)
		a.Housekeeping = hk
	})
	ctx := context.Background()
	d.OnSessionStart(ctx, s, nil)
	d.OnAck(ctx, protocol.Ack{CapabilityVersion: 1, Slots: 4}, s)

	d.OnFrame(ctx, estateOf([]string{"vol-1", "vol-9"}, "lease-a"), s)
	waitFor(t, "lease A's slow convergence started", func() bool { _, ok := l.seen("converge start", "lease-a"); return ok })
	d.OnFrame(ctx, estateOf([]string{"vol-1", "vol-2"}, "lease-a"), s)
	<-d.lanes.Barrier([]string{laneConverge})
	l.releaseA <- struct{}{} // the first convergence ends: the first estate's leases converged
	waitFor(t, "the second convergence started", func() bool {
		return len(slices.DeleteFunc(l.order("lease-a"), func(w string) bool { return w != "converge start" })) == 2
	})
	// A third estate comes while the second's convergence still runs.
	d.OnFrame(ctx, estateOf([]string{"vol-1", "vol-2", "vol-3"}, "lease-a"), s)
	<-d.lanes.Barrier([]string{laneConverge})
	waitFor(t, "the first estate's purge, which every later estate still asks for", func() bool {
		return slices.Contains(hk.volumes(), "vol-1")
	})
	l.releaseA <- struct{}{}
	waitFor(t, "the second estate's purge", func() bool { return slices.Contains(hk.volumes(), "vol-2") })
	if v := hk.volumes(); slices.Contains(v, "vol-9") || slices.Contains(v, "vol-3") {
		t.Fatalf("purged %v: vol-9 is no longer asked for, and vol-3's estate has not converged", v)
	}
	l.releaseA <- struct{}{}
	waitFor(t, "the newest estate's purge", func() bool { return slices.Contains(hk.volumes(), "vol-3") })
}

// An older estate's purge carries the newest estate's leases, so a volume a
// RUNNING lease of the newest estate mounts is kept, and its own, so one it
// still ran is kept until a later estate that ended that lease converged; the
// newest estate's own purge is its purges whole, with its own leases.
func TestPurgesDueTakeOnlyWhatTheNewestEstateAsksForAndKeepItsMounts(t *testing.T) {
	r1 := readyEstate{seq: 1, estate: estateOf([]string{"vol-1", "vol-9"}, "lease-old")}
	r2 := readyEstate{seq: 2, estate: estateOf([]string{"vol-1", "vol-2"}, "lease-mid")}
	newest := estateOf([]string{"vol-1", "vol-2", "vol-3"}, "lease-new")

	jobs := purgesDue([]readyEstate{r1, r2}, newest, 3)
	if len(jobs) != 1 || !slices.Equal(jobs[0].Purges, []string{"vol-1", "vol-2"}) {
		t.Fatalf("jobs %+v", jobs)
	}
	var ids []string
	for _, e := range jobs[0].Leases {
		ids = append(ids, e.LeaseID)
	}
	if !slices.Equal(ids, []string{"lease-new", "lease-mid"}) {
		t.Fatalf("the purge is checked against %v", ids)
	}

	jobs = purgesDue([]readyEstate{r1, {seq: 3, estate: newest}}, newest, 3)
	if len(jobs) != 1 || !slices.Equal(jobs[0].Purges, newest.Purges) || len(jobs[0].Leases) != 1 {
		t.Fatalf("the newest estate's own purge %+v", jobs)
	}
	if jobs := purgesDue([]readyEstate{r1}, estateOf(nil), 3); len(jobs) != 0 {
		t.Fatalf("a purge the newest estate no longer asks for: %+v", jobs)
	}
}

package pulls

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// Java: PullRoomTest (the reserve's parsing is settings.ReadReserve's, tested there).

const gib = GiBBytes
const registry = "registry.example:5000/qits/"
const newWS = registry + "workspace:2026.1220.2"

type fakeDisk struct {
	free  *atomic.Int64
	total int64
	blind bool
}

func (d fakeDisk) Free() (int64, bool)  { return d.free.Load(), !d.blind }
func (d fakeDisk) Total() (int64, bool) { return d.total, !d.blind }

func room(free *atomic.Int64, total int64, size int64, known bool) *Room {
	return NewRoom(fakeDisk{free: free, total: total}, func(context.Context, string) (int64, bool) { return size, known },
		settings.DefaultReserve, nil)
}

func freeOf(n int64) *atomic.Int64 { a := &atomic.Int64{}; a.Store(n); return a }

func TestTheReserveIsTheLargerOfItsBytesAndItsShareOfTheDisk(t *testing.T) {
	r := settings.DefaultReserve
	eq(t, 20*gib, r.Of(100*gib))
	eq(t, int64(float64(150*gib)*0.15), r.Of(150*gib))
	eq(t, "20.0 GiB or 15%", Spelled(r))
	eq(t, "0.0 GiB or 12.5%", Spelled(settings.Reserve{Percent: 12.5}))
}

func TestAPullThatWouldLeaveLessThanTheReserveIsRefusedAndOneThatFitsIsAdmitted(t *testing.T) {
	ctx := context.Background()
	free := freeOf(34 * gib)
	r := room(free, 150*gib, 4_400_000_000, true)
	if _, no := r.Refusal(ctx, newWS); no || !r.Admits(ctx, newWS) {
		t.Fatal("34 - 4.1 GiB leaves more than 22.5")
	}
	free.Store(25 * gib)
	why, no := r.Refusal(ctx, newWS)
	if !no {
		t.Fatal("25 - 4.1 GiB leaves less than 22.5")
	}
	eq(t, "25.0 GiB free of 150.0 GiB, less about 4.1 GiB for the image, leaves 20.9 GiB, below the pull reserve of 22.5 GiB (20.0 GiB or 15%)", why)
	if r.Admits(ctx, newWS) || r.Admits(ctx, newWS) {
		t.Fatal("refused for as long as it does not fit")
	}
	free.Store(40 * gib)
	if !r.Admits(ctx, newWS) {
		t.Fatal("admitted again once the disk has room")
	}
}

func TestAnImageWithNothingOfItsRepositoryHereCountsAsTheUnknownSize(t *testing.T) {
	ctx := context.Background()
	if _, no := room(freeOf(24*gib), 100*gib, 0, false).Refusal(ctx, newWS); !no {
		t.Fatal("24 - 5 GiB leaves less than 20 GiB")
	}
	if _, no := room(freeOf(24*gib), 100*gib, gib, true).Refusal(ctx, newWS); no {
		t.Fatal("fits")
	}
}

func TestAnUnreadableDiskOrAnOffReserveRefusesNothing(t *testing.T) {
	ctx := context.Background()
	huge := func(context.Context, string) (int64, bool) { return 100 * gib, true }
	blind := NewRoom(fakeDisk{free: freeOf(0), blind: true}, huge, settings.DefaultReserve, nil)
	off := NewRoom(fakeDisk{free: freeOf(1), total: 100 * gib}, huge, settings.Reserve{}, nil)
	if !blind.Admits(ctx, newWS) || !off.Admits(ctx, newWS) {
		t.Fatal("refused")
	}
}

func TestTheSizeIsTheLargestTaggedImageOfTheSameRepositoryOnTheNode(t *testing.T) {
	f := fakedocker.New()
	f.Answer("image-ls", 0, strings.Join([]string{
		registry + "workspace:2026.1219.1", registry + "workspace:2026.1220.1", registry + "workspace:<none>",
		registry + "workspaces:1", registry + "project-agent:2026.1220.1"}, "\n")+"\n", "")
	f.AnswerFor("image-inspect", registry+"workspace:2026.1219.1", 0, "4300000000\n", "")
	f.AnswerFor("image-inspect", registry+"workspace:2026.1220.1", 0, "4400000000\n", "")
	f.AnswerFor("image-inspect", registry+"workspaces:1", 0, "9900000000\n", "")
	d := f.Docker(10 * time.Second)
	if n, ok := SizeOfRepository(context.Background(), d, newWS); !ok || n != 4_400_000_000 {
		t.Fatal(n, ok)
	}
	if _, ok := SizeOfRepository(context.Background(), d, registry+"build-images/release-tools:1"); ok {
		t.Fatal("none of its repository")
	}
}

func TestDiskUnderReadsTheFilesystem(t *testing.T) {
	d := DiskUnder(t.TempDir())
	free, ok1 := d.Free()
	total, ok2 := d.Total()
	if !ok1 || !ok2 || total <= 0 || free < 0 || free > total {
		t.Fatal(free, total)
	}
	if _, ok := DiskUnder("/no/such/dir/here").Free(); ok {
		t.Fatal("unreadable")
	}
}

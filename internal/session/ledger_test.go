package session

import (
	"slices"
	"testing"
)

// Ported from the toolkit's SlotLedgerTest: the reserve gate is a free slot, a
// positive backlog and nothing outstanding, all three.

func check(t *testing.T, got, want bool, why string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %v, want %v", why, got, want)
	}
}

func TestNoReserveBeforeTheBacklogSaysThereIsWork(t *testing.T) {
	var r Ledger
	check(t, r.OnAck(2), false, "an empty backlog is no reason to ask")
	check(t, r.OnBacklog(1), true, "backlog")
}

func TestOnlyOneReserveIsOutstandingAtATime(t *testing.T) {
	var r Ledger
	r.OnAck(3)
	check(t, r.OnBacklog(5), true, "first")
	check(t, r.OnBacklog(6), false, "a second Reserve while the first is unanswered")
}

func TestATakeAsksAgainWhileSlotsAndBacklogRemain(t *testing.T) {
	var r Ledger
	r.OnAck(2)
	check(t, r.OnBacklog(3), true, "backlog")
	check(t, r.Taken("a"), true, "one held of two, backlog still positive")
	check(t, r.Taken("b"), false, "both slots held")
	if r.Held() != 2 {
		t.Fatalf("held %d", r.Held())
	}
}

func TestATakeCountsDownTheRememberedBacklog(t *testing.T) {
	var r Ledger
	r.OnAck(2)
	check(t, r.OnBacklog(1), true, "backlog")
	check(t, r.Taken("a"), false, "the one queued run is the one just taken")
}

func TestNothingParksTheRunnerUntilTheNextBacklog(t *testing.T) {
	var r Ledger
	r.OnAck(1)
	check(t, r.OnBacklog(2), true, "backlog")
	check(t, r.OnNothing(), false, "nothing")
	check(t, r.OnBacklog(0), false, "a backlog that emptied is still no reason")
}

func TestAParkedRunnerAsksAgainOnTheNextBacklogPush(t *testing.T) {
	var r Ledger
	r.OnAck(1)
	check(t, r.OnBacklog(2), true, "backlog")
	r.OnNothing()
	check(t, r.OnBacklog(2), true, "the host pushed again")
}

func TestABacklogWhileTheReserveIsOutstandingSurvivesTheTake(t *testing.T) {
	var r Ledger
	r.OnAck(6)
	check(t, r.OnBacklog(1), true, "backlog")
	check(t, r.OnBacklog(1), false, "post-claim count while the Reserve is out")
	check(t, r.Taken("A"), true, "the take must not wipe out the backlog the host just sent")
}

func TestABacklogWhileTheReserveIsOutstandingSurvivesTheNothing(t *testing.T) {
	var r Ledger
	r.OnAck(6)
	check(t, r.OnBacklog(1), true, "backlog")
	check(t, r.OnBacklog(2), false, "a newer row while the Reserve is out")
	check(t, r.OnNothing(), true, "that newer Backlog outranks the park")
}

func TestOnceTheNothingRaceReReservesAPlainNothingStillParks(t *testing.T) {
	var r Ledger
	r.OnAck(6)
	check(t, r.OnBacklog(1), true, "backlog")
	check(t, r.OnBacklog(2), false, "newer")
	check(t, r.OnNothing(), true, "re-reserves on the newer Backlog")
	check(t, r.OnNothing(), false, "an ordinary park")
	check(t, r.OnBacklog(1), true, "the next Backlog un-parks it")
}

func TestAReleasedRunFreesItsSlotAndAsksAgain(t *testing.T) {
	var r Ledger
	r.OnAck(1)
	check(t, r.OnBacklog(3), true, "backlog")
	check(t, r.Taken("a"), false, "the one slot is held")
	check(t, r.Released("a"), true, "released")
	check(t, r.Holds("a"), false, "holds")
}

func TestTheHostsSlotCountIsTheCap(t *testing.T) {
	var r Ledger
	r.OnAck(0)
	check(t, r.OnBacklog(10), false, "an Ack granting no slots grants no runs")
}

func TestAClosedSessionCarriesWhatItHeldUntilTheHostSaysWhichItKept(t *testing.T) {
	var r Ledger
	r.OnAck(2)
	r.OnBacklog(3)
	r.Taken("a")
	r.Taken("b")
	r.Suspend()
	if !slices.Equal(r.Carried(), []string{"a", "b"}) || r.Held() != 2 {
		t.Fatalf("carried %v held %d", r.Carried(), r.Held())
	}
	check(t, r.OnBacklog(5), false, "no Ack yet in the new session")
	if d := r.SettleCarried([]string{"a"}); !slices.Equal(d, []string{"b"}) {
		t.Fatalf("dropped %v", d)
	}
	if r.Held() != 1 || len(r.Carried()) != 0 {
		t.Fatalf("held %d carried %v", r.Held(), r.Carried())
	}
	check(t, r.OnAck(2), true, "one slot still free, the backlog known")
	if d := r.SettleCarried(nil); len(d) != 0 || r.Held() != 1 {
		t.Fatalf("only the first Ack of a session settles: %v %d", d, r.Held())
	}
}

func TestAHostThatSaysNothingAboutCarriedRunsKeptNone(t *testing.T) {
	var r Ledger
	r.OnAck(1)
	r.OnBacklog(1)
	r.Taken("a")
	r.Suspend()
	if d := r.SettleCarried(nil); !slices.Equal(d, []string{"a"}) || r.Held() != 0 {
		t.Fatalf("dropped %v held %d", d, r.Held())
	}
}

func TestADrainingRunnerNeverReservesAgain(t *testing.T) {
	var r Ledger
	r.OnAck(2)
	check(t, r.OnBacklog(3), true, "backlog")
	r.Taken("a")
	r.Drain()
	check(t, r.OnBacklog(3), false, "no Reserve after the Upgrade")
	check(t, r.Released("a"), false, "a freed slot is not refilled")
	r.Suspend()
	check(t, r.OnAck(2), false, "ack")
	check(t, r.OnBacklog(9), false, "backlog")
	check(t, r.Draining(), true, "draining")
}

func TestARolloverCalledOffServesAgainButADrainForGoodStays(t *testing.T) {
	var r Ledger
	r.OnAck(2)
	r.Rollover().Drain()
	check(t, r.OnBacklog(3), false, "no Reserve while the rollover is under way")
	check(t, r.Draining(), true, "draining")
	r.Rollover().Serve()
	check(t, r.Draining(), false, "serving")
	check(t, r.OnBacklog(3), true, "a Reserve once it is called off")

	var g Ledger
	g.OnAck(2)
	g.Drain()
	g.Rollover().Serve()
	check(t, g.Draining(), true, "a drain for good is not the rollover's to undo")
	check(t, g.OnBacklog(3), false, "backlog")
}

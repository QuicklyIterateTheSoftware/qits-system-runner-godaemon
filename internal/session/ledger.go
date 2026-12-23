package session

import (
	"slices"
	"sync"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Ledger is the slot ledger: which leases hold a slot, and whether to send a
// Reserve. Java: SlotLedger, method for method. The target runner never sends
// Reserve (qits-system allocates), but the ledger still counts held leases for
// the Hello's heldLeases and the Ack's adoptedLeases.
type Ledger struct {
	mu                 sync.Mutex
	slots              int
	backlog            int
	outstanding        bool
	parked             bool
	draining           bool
	rollover           bool
	backlogSinceReserv bool
	held               []string
	carried            []string
}

// OnAck takes the host's slot count; true means send a Reserve.
func (l *Ledger) OnAck(slots int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.slots = max(0, slots)
	return l.decide()
}

// OnBacklog takes the host's queued count.
func (l *Ledger) OnBacklog(queued int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.backlog = max(0, queued)
	l.parked = false
	if l.outstanding {
		l.backlogSinceReserv = true
	}
	return l.decide()
}

// Taken holds workID's slot.
func (l *Ledger) Taken(workID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.backlogSinceReserv {
		l.backlog = max(0, l.backlog-1)
	}
	l.backlogSinceReserv = false
	l.outstanding = false
	if !slices.Contains(l.held, workID) {
		l.held = append(l.held, workID)
	}
	return l.decide()
}

// OnNothing answers an outstanding Reserve with no work.
func (l *Ledger) OnNothing() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.outstanding = false
	if l.backlogSinceReserv {
		l.backlogSinceReserv = false
		return l.decide()
	}
	l.parked = true
	return false
}

// Released frees workID's slot.
func (l *Ledger) Released(workID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.held = slices.DeleteFunc(l.held, func(s string) bool { return s == workID })
	l.carried = slices.DeleteFunc(l.carried, func(s string) bool { return s == workID })
	l.parked = false
	return l.decide()
}

// Drain stops every future Reserve, for good (a decommission, revoked credentials).
func (l *Ledger) Drain() {
	l.mu.Lock()
	l.draining = true
	l.mu.Unlock()
}

// DrainForRollover stops every future Reserve while a rollover is under way;
// Serve undoes it.
func (l *Ledger) DrainForRollover() {
	l.mu.Lock()
	l.rollover = true
	l.mu.Unlock()
}

// Serve undoes DrainForRollover (a rollover called off). A Drain for good stays.
func (l *Ledger) Serve() {
	l.mu.Lock()
	l.rollover = false
	l.mu.Unlock()
}

// Draining reports Drain or DrainForRollover.
func (l *Ledger) Draining() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.draining || l.rollover
}

// Rollover is the ledger as the rollover's intake: Drain is DrainForRollover.
func (l *Ledger) Rollover() runner.Intake { return rolloverIntake{l} }

type rolloverIntake struct{ l *Ledger }

func (i rolloverIntake) Drain() { i.l.DrainForRollover() }
func (i rolloverIntake) Serve() { i.l.Serve() }

// Suspend is a closed session: no slots until the next Ack, and everything
// held is carried into the next Hello.
func (l *Ledger) Suspend() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.slots, l.backlog = 0, 0
	l.outstanding, l.parked, l.backlogSinceReserv = false, false, false
	for _, h := range l.held {
		if !slices.Contains(l.carried, h) {
			l.carried = append(l.carried, h)
		}
	}
}

// Carried is what the next Hello claims.
func (l *Ledger) Carried() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.carried)
}

// SettleCarried keeps the carried ids in adopted and drops the rest, which it
// returns. A nil adopted adopts none.
func (l *Ledger) SettleCarried(adopted []string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	dropped := []string{}
	for _, id := range l.carried {
		if adopted == nil || !slices.Contains(adopted, id) {
			l.held = slices.DeleteFunc(l.held, func(s string) bool { return s == id })
			dropped = append(dropped, id)
		}
	}
	l.carried = nil
	return dropped
}

// Held is the number of held slots.
func (l *Ledger) Held() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.held)
}

// HeldIDs is the held ids in the order taken.
func (l *Ledger) HeldIDs() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.held)
}

// Holds reports whether workID holds a slot.
func (l *Ledger) Holds(workID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Contains(l.held, workID)
}

// Slots is the host's newest slot count.
func (l *Ledger) Slots() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.slots
}

func (l *Ledger) decide() bool {
	if l.draining || l.rollover || l.outstanding || l.parked || len(l.held) >= l.slots || l.backlog <= 0 {
		return false
	}
	l.outstanding = true
	l.backlogSinceReserv = false
	return true
}

package selfupdate

import (
	"testing"
	"time"
)

// Second review, N5: the successor waits longer than its predecessor's grace
// (one docker deadline, then 10 s to close and 10 s to ship its logs) before it
// removes it.
func TestASuccessorWaitsLongerThanItsPredecessorsGrace(t *testing.T) {
	for timeout, want := range map[time.Duration]time.Duration{
		0: 150 * time.Second, 120 * time.Second: 150 * time.Second, 300 * time.Second: 330 * time.Second,
		10 * time.Second: time.Minute,
	} {
		if got := PredecessorWaitFor(timeout); got != want {
			t.Errorf("docker deadline %s: %s, want %s", timeout, got, want)
		}
		grace := timeout
		if grace <= 0 {
			grace = 2 * time.Minute
		}
		if got := PredecessorWaitFor(timeout); got <= grace+20*time.Second {
			t.Errorf("docker deadline %s: %s is not longer than the grace", timeout, got)
		}
	}
}

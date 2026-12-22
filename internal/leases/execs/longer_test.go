package execs

import (
	"testing"
	"time"
)

// Second review, N7: a look after one that timed out has twice the time, up
// to 16 times LookDeadline; an answer resets it.
func TestALookAfterATimeoutIsLonger(t *testing.T) {
	var l limit
	now := time.Now()
	for i, want := range []time.Duration{8, 16, 32, 64, 128, 128, 128} {
		if got := l.longer(LookDeadline); got != want*time.Second {
			t.Fatalf("after %d timeouts: %s, want %ds", i, got, want)
		}
		l.timedOut(now)
	}
	l.answered()
	if got := l.longer(LookDeadline); got != LookDeadline {
		t.Fatal(got)
	}
}

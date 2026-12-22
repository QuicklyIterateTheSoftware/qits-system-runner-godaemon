package lanes

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Second review, N2: Idle counts only the lanes it is asked to.
func TestIdleCountsOnlyTheLanesAsked(t *testing.T) {
	l := New(context.Background())
	defer l.Close()
	counts := func(key string) bool { return strings.HasPrefix(key, "lease/") }
	in, out := make(chan struct{}), make(chan struct{})
	l.Submit("report", func(context.Context) { close(in); <-out })
	<-in
	if !l.Idle(counts) {
		t.Fatal("a report lane kept it busy")
	}
	in2, out2 := make(chan struct{}), make(chan struct{})
	l.Submit("lease/a", func(context.Context) { close(in2); <-out2 })
	l.Submit("lease/a", func(context.Context) {})
	<-in2
	if l.Idle(counts) {
		t.Fatal("idle while a lease lane works")
	}
	close(out2)
	close(out)
	deadline := time.Now().Add(5 * time.Second)
	for !l.Idle(counts) {
		if time.Now().After(deadline) {
			t.Fatalf("busy after its work: %v", l.Running())
		}
		time.Sleep(time.Millisecond)
	}
}

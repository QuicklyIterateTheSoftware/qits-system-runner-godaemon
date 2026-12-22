package lanes

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// qits-4383: at the process's end a finishing lane ends the work it is at,
// none begins another, and every other lane is cut at once.
func TestFinishLetsAFinishingLaneEndItsWorkAndCutsTheOthers(t *testing.T) {
	l := New(context.Background(), WithFinishing(func(key string) bool { return key == "lease/a" }))
	in := make(chan struct{}, 2)
	var keptCut, otherCut, second atomic.Bool
	l.Submit("lease/a", func(ctx context.Context) {
		in <- struct{}{}
		select {
		case <-ctx.Done():
			keptCut.Store(true)
		case <-time.After(200 * time.Millisecond):
		}
	})
	l.Submit("lease/a", func(context.Context) { second.Store(true) })
	l.Submit("report", func(ctx context.Context) {
		in <- struct{}{}
		select {
		case <-ctx.Done():
			otherCut.Store(true)
		case <-time.After(5 * time.Second):
		}
	})
	<-in
	<-in
	began := time.Now()
	if !l.Finish(context.Background(), 5*time.Second) {
		t.Fatal("not finished")
	}
	if keptCut.Load() || !otherCut.Load() || second.Load() {
		t.Fatalf("cut %v, other cut %v, a second job ran %v", keptCut.Load(), otherCut.Load(), second.Load())
	}
	if time.Since(began) > 2*time.Second {
		t.Fatal(time.Since(began))
	}
	if l.Submit("lease/a", func(context.Context) {}) {
		t.Fatal("a job after Finish")
	}
}

func TestFinishCutsWhatOutlastsItsGrace(t *testing.T) {
	l := New(context.Background(), WithFinishing(func(string) bool { return true }))
	in, cut := make(chan struct{}), make(chan struct{})
	l.Submit("lease/a", func(ctx context.Context) { close(in); <-ctx.Done(); close(cut) })
	<-in
	if l.Finish(context.Background(), 50*time.Millisecond) {
		t.Fatal("finished")
	}
	select {
	case <-cut:
	case <-time.After(2 * time.Second):
		t.Fatal("never cut")
	}
	if !l.Wait(context.Background()) {
		t.Fatal("wait")
	}
}

// A SIGTERM ends the parent: the finishing lanes go on to Finish, the others stop.
func TestTheParentsEndCutsOnlyTheLanesThatDoNotFinish(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	l := New(parent, WithFinishing(func(key string) bool { return key == "lease/a" }))
	defer l.Close()
	in := make(chan struct{}, 2)
	kept, other := make(chan error, 1), make(chan error, 1)
	l.Submit("lease/a", func(ctx context.Context) {
		in <- struct{}{}
		select {
		case <-ctx.Done():
		case <-time.After(300 * time.Millisecond):
		}
		kept <- ctx.Err()
	})
	l.Submit("health", func(ctx context.Context) { in <- struct{}{}; <-ctx.Done(); other <- ctx.Err() })
	<-in
	<-in
	cancel()
	if err := <-other; err == nil {
		t.Fatal("not cut")
	}
	if err := <-kept; err != nil {
		t.Fatal("a finishing lane cut by the parent's end")
	}
	if l.Finish(context.Background(), time.Second); len(l.Running()) != 0 {
		t.Fatal(l.Running())
	}
}

func TestWithoutFinishingTheParentsEndCutsEveryLane(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	l := New(parent)
	defer l.Close()
	in, done := make(chan struct{}), make(chan struct{})
	l.Submit("lease/a", func(ctx context.Context) { close(in); <-ctx.Done(); close(done) })
	<-in
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("not cut")
	}
}

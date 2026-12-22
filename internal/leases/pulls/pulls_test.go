package pulls

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Java: ImagePullsTest.

const image = "registry.example:5000/qits/ci-slot:2026.1027.1"
const refused = "Error response from daemon: connection refused"

var started = time.Date(2026, 10, 27, 19, 55, 49, 123_000_000, time.UTC)

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) get() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) set(t time.Time) { c.mu.Lock(); c.now = t; c.mu.Unlock() }

type rig struct {
	t       *testing.T
	clock   *clock
	settled chan string
	pulls   *Pulls
	calls   atomic.Int32
	outcome atomic.Value
}

func newRig(t *testing.T, mutate ...func(*Config)) *rig {
	r := &rig{t: t, clock: &clock{now: started}, settled: make(chan string, 64)}
	r.outcome.Store(refused)
	c := Config{Settled: func(i string) { r.settled <- i }, Now: r.clock.get}
	for _, m := range mutate {
		m(&c)
	}
	r.pulls = New(c)
	t.Cleanup(r.pulls.Close)
	return r
}

func (r *rig) counted(context.Context) string {
	r.calls.Add(1)
	return r.outcome.Load().(string)
}

func (r *rig) settle() {
	r.t.Helper()
	select {
	case <-r.settled:
	case <-time.After(10 * time.Second):
		r.t.Fatal("the pull never settled")
	}
}

func (r *rig) awaitIdle() {
	r.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for len(r.pulls.StillPulling(r.clock.get())) > 0 {
		if time.Now().After(deadline) {
			r.t.Fatal("the pulls never settled")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func blocking(release chan struct{}, outcome string) Pull {
	return func(ctx context.Context) string {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return outcome
	}
}

func eq(t *testing.T, want, got any) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("want %#v\n got %#v", want, got)
	}
}

func TestARunningPullSaysSinceWhenInWordsThatNeverChangeAndNothingOnceItLands(t *testing.T) {
	r := newRig(t)
	release := make(chan struct{})
	pull := blocking(release, "")
	first := r.pulls.Status(image, pull)
	if !first.IsPulling() {
		t.Fatal(first)
	}
	eq(t, "pulling "+image+" since 2026-10-27T19:55:49Z", first.Detail)
	if s, ok := r.pulls.PullingSince(image); !ok || !s.Equal(started) {
		t.Fatal(s)
	}
	r.clock.set(started.Add(95 * time.Second))
	eq(t, first, r.pulls.Status(image, pull))
	eq(t, []string{"system-runner still pulls " + image + " (83.4s)"}, r.pulls.StillPulling(started.Add(83400*time.Millisecond)))
	close(release)
	r.settle()
	if _, ok := r.pulls.PullingSince(image); ok {
		t.Fatal("still pulling")
	}
	eq(t, []string{}, r.pulls.StillPulling(r.clock.get()))
	eq(t, ReadyStatus, r.pulls.Status(image, pull))
}

func TestAWarmPullIsNamedAsOneInTheProgressLines(t *testing.T) {
	r := newRig(t)
	release := make(chan struct{})
	defer close(release)
	r.pulls.Warm(image, blocking(release, ""))
	if s, ok := r.pulls.PullingSince(image); !ok || !s.Equal(started) {
		t.Fatal(s)
	}
	eq(t, []string{"system-runner still pulls warm image " + image + " (120.0s)"}, r.pulls.StillPulling(started.Add(2*time.Minute)))
}

func TestAPullThatDidNotAnswerInTimeIsFailedWithThoseWords(t *testing.T) {
	r := newRig(t)
	deadline := "docker pull " + image + " did not answer within 1s"
	pull := func(context.Context) string { return deadline }
	if !r.pulls.Status(image, pull).IsPulling() {
		t.Fatal("pulling")
	}
	r.settle()
	eq(t, FailedStatus(deadline+" (next pull after 2026-10-27T19:56:19Z)"), r.pulls.Status(image, pull))
}

func TestAFailedPullIsNotPulledAgainByTheEstatesInsideItsPause(t *testing.T) {
	r := newRig(t)
	if !r.pulls.Status(image, r.counted).IsPulling() {
		t.Fatal()
	}
	r.settle()
	first := r.pulls.Status(image, r.counted)
	eq(t, FailedStatus(refused+" (next pull after 2026-10-27T19:56:19Z)"), first)
	for i := 0; i < 10; i++ {
		r.clock.set(started.Add(time.Duration(i*3) * time.Second))
		r.pulls.RetryReported()
		eq(t, first, r.pulls.Status(image, r.counted))
	}
	eq(t, int32(1), r.calls.Load())
	r.clock.set(started.Add(30 * time.Second))
	r.pulls.RetryReported()
	if !r.pulls.Status(image, r.counted).IsPulling() {
		t.Fatal("the first estate after the pause pulls")
	}
	r.settle()
	eq(t, int32(2), r.calls.Load())
}

func (r *rig) assertPausedFor(pause time.Duration, expected int32) {
	r.t.Helper()
	retryAt := r.clock.get().Add(pause)
	r.clock.set(retryAt.Add(-time.Second))
	r.pulls.RetryReported()
	eq(r.t, FailedStatus(refused+" (next pull after "+Instant(retryAt)+")"), r.pulls.Status(image, r.counted))
	eq(r.t, expected-1, r.calls.Load())
	r.clock.set(retryAt)
	r.pulls.RetryReported()
	if !r.pulls.Status(image, r.counted).IsPulling() {
		r.t.Fatalf("pulled again after %s", pause)
	}
	r.settle()
	eq(r.t, expected, r.calls.Load())
}

func TestThePauseDoublesWithEveryFailureInARowUpToFiveMinutes(t *testing.T) {
	r := newRig(t)
	r.pulls.Status(image, r.counted)
	r.settle()
	expected := int32(1)
	for _, s := range []int{30, 60, 120, 240, 300, 300} {
		expected++
		r.assertPausedFor(time.Duration(s)*time.Second, expected)
	}
}

func TestASuccessfulPullStartsThePauseAfresh(t *testing.T) {
	r := newRig(t)
	r.pulls.Status(image, r.counted)
	r.settle()
	r.assertPausedFor(30*time.Second, 2)
	r.assertPausedFor(60*time.Second, 3)
	if !r.pulls.Status(image, r.counted).IsFailed() {
		t.Fatal("reported")
	}
	r.clock.set(r.clock.get().Add(120 * time.Second))
	r.outcome.Store("")
	r.pulls.RetryReported()
	if !r.pulls.Status(image, r.counted).IsPulling() {
		t.Fatal()
	}
	r.settle()
	eq(t, ReadyStatus, r.pulls.Status(image, r.counted))
	r.outcome.Store(refused)
	r.pulls.RetryReported()
	if !r.pulls.Status(image, r.counted).IsPulling() {
		t.Fatal()
	}
	r.settle()
	eq(t, int32(5), r.calls.Load())
	r.assertPausedFor(30*time.Second, 6)
}

func TestAFailedWarmPullIsPausedForEstatesReconnectsAndLeasesAlike(t *testing.T) {
	r := newRig(t)
	r.pulls.Warm(image, r.counted)
	r.awaitIdle()
	eq(t, int32(1), r.calls.Load())
	for i := 0; i < 5; i++ {
		r.clock.set(started.Add(time.Duration(i*5) * time.Second))
		r.pulls.RetryReported()
		r.pulls.Warm(image, r.counted)
	}
	r.pulls.NewSession()
	r.pulls.RetryWarm()
	r.pulls.Warm(image, r.counted)
	r.awaitIdle()
	eq(t, int32(1), r.calls.Load())
	lease := r.pulls.Status(image, r.counted)
	eq(t, FailedStatus(refused+" (next pull after 2026-10-27T19:56:19Z)"), lease)
	eq(t, lease, r.pulls.Status(image, r.counted))
	eq(t, int32(1), r.calls.Load())
	r.clock.set(started.Add(30 * time.Second))
	r.pulls.RetryReported()
	if !r.pulls.Status(image, r.counted).IsPulling() {
		t.Fatal()
	}
	r.settle()
	eq(t, int32(2), r.calls.Load())
}

func TestAFailedWarmPullIsWarmedAgainOnlyAfterItsPause(t *testing.T) {
	r := newRig(t)
	r.pulls.Warm(image, r.counted)
	r.awaitIdle()
	r.clock.set(started.Add(29 * time.Second))
	r.pulls.NewSession()
	r.pulls.RetryWarm()
	r.pulls.Warm(image, r.counted)
	r.awaitIdle()
	eq(t, int32(1), r.calls.Load())
	r.clock.set(started.Add(30 * time.Second))
	r.pulls.RetryWarm()
	r.pulls.Warm(image, r.counted)
	r.awaitIdle()
	eq(t, int32(2), r.calls.Load())
}

func TestAPrefetchInsideThePauseStartsNoPull(t *testing.T) {
	r := newRig(t)
	r.pulls.Status(image, r.counted)
	r.settle()
	r.pulls.Prefetch(image, r.counted)
	if !r.pulls.Status(image, r.counted).IsFailed() {
		t.Fatal()
	}
	r.clock.set(started.Add(29 * time.Second))
	r.pulls.RetryReported()
	r.pulls.Prefetch(image, r.counted)
	r.awaitIdle()
	eq(t, int32(1), r.calls.Load())
	r.clock.set(started.Add(30 * time.Second))
	r.pulls.RetryReported()
	r.pulls.Prefetch(image, r.counted)
	r.settle()
	eq(t, int32(2), r.calls.Load())
}

func TestZeroPausesTryAgainAtTheNextEstate(t *testing.T) {
	r := newRig(t, func(c *Config) { c.NoPause = true })
	r.pulls.Status(image, r.counted)
	r.settle()
	if !r.pulls.Status(image, r.counted).IsFailed() {
		t.Fatal()
	}
	r.pulls.RetryReported()
	if !r.pulls.Status(image, r.counted).IsPulling() {
		t.Fatal()
	}
	r.settle()
	eq(t, int32(2), r.calls.Load())
}

func TestEverySuccessfulPullWarmOnesIncludedTellsTheHookAndAFailedOneDoesNot(t *testing.T) {
	r := newRig(t)
	var mu sync.Mutex
	var told []string
	r.pulls.AfterEveryPull(func(i string) { mu.Lock(); told = append(told, i); mu.Unlock() })
	ok := func(context.Context) string { return "" }
	r.pulls.Status(image, ok)
	r.settle()
	r.pulls.Warm(image+"-warm", ok)
	r.awaitIdle()
	r.pulls.Status(image+"-failing", func(context.Context) string { return "no such image" })
	r.settle()
	mu.Lock()
	defer mu.Unlock()
	eq(t, []string{image, image + "-warm"}, told)
}

func TestAHookThatPanicsChangesNothingAboutThePull(t *testing.T) {
	r := newRig(t)
	r.pulls.AfterEveryPull(func(string) { panic("boom") })
	ok := func(context.Context) string { return "" }
	r.pulls.Status(image, ok)
	r.settle()
	eq(t, ReadyStatus, r.pulls.Status(image, ok))
}

// ---- the Go shape: bounded lease pulls, warm pulls one at a time, sharing ----

func TestAtMostTwoLeasePullsRunAtOnceAndWarmPullsNeverTakeTheirSlots(t *testing.T) {
	r := newRig(t)
	release := make(chan struct{})
	var running, most atomic.Int32
	pull := func(ctx context.Context) string {
		n := running.Add(1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		<-release
		running.Add(-1)
		return ""
	}
	for _, i := range []string{"a:1", "b:1", "c:1"} {
		r.pulls.Status(i, pull)
	}
	warmed := make(chan struct{})
	r.pulls.Warm("w:1", func(context.Context) string { close(warmed); return "" })
	select {
	case <-warmed:
	case <-time.After(5 * time.Second):
		t.Fatal("a warm pull waited behind the lease pulls")
	}
	time.Sleep(20 * time.Millisecond)
	eq(t, int32(2), most.Load())
	close(release)
	for i := 0; i < 3; i++ {
		r.settle()
	}
	eq(t, int32(2), most.Load())
}

func TestALeaseTakesAQueuedWarmPullAndSharesARunningOne(t *testing.T) {
	r := newRig(t)
	release := make(chan struct{})
	var warmCalls atomic.Int32
	warm := func(ctx context.Context) string { warmCalls.Add(1); <-release; return "" }
	r.pulls.Warm("w:1", warm)
	r.pulls.Warm("w:2", warm)
	// w:2 is queued behind w:1: a lease pulls it at once.
	leased := make(chan struct{})
	if !r.pulls.Status("w:2", func(context.Context) string { close(leased); return "" }).IsPulling() {
		t.Fatal()
	}
	select {
	case <-leased:
	case <-time.After(5 * time.Second):
		t.Fatal("the lease waited for its turn in the warm queue")
	}
	r.settle()
	// w:1 runs as a warm pull: a lease shares it, and is settled by it.
	if !r.pulls.Status("w:1", func(context.Context) string { t.Error("a second pull"); return "" }).IsPulling() {
		t.Fatal()
	}
	close(release)
	r.settle()
	eq(t, int32(1), warmCalls.Load())
	eq(t, ReadyStatus, r.pulls.Status("w:1", nil))
}

func TestAClosedPullsStartsNothingAndEndsTheRunningOnes(t *testing.T) {
	r := newRig(t)
	entered := make(chan struct{})
	r.pulls.Status(image, func(ctx context.Context) string { close(entered); <-ctx.Done(); return "cancelled" })
	<-entered
	r.pulls.Close()
	if n := len(r.pulls.StillPulling(r.clock.get())); n != 0 {
		t.Fatal("Close waits for the pulls", n)
	}
	s := r.pulls.Status("other:1", func(context.Context) string { t.Error("pulled after Close"); return "" })
	if !s.IsFailed() || !strings.Contains(s.Detail, "stopping") {
		t.Fatal(s)
	}
}

func TestTook(t *testing.T) {
	eq(t, "83.4s", Took(83400*time.Millisecond))
	eq(t, "0.0s", Took(-time.Second))
}

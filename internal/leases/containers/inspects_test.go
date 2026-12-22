package containers

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
)

// qits-4383: a burst of convergences asks docker at most InspectsAtOnce inspects at once.
func TestAtMostSixteenInspectsRunAtOnce(t *testing.T) {
	f := fakedocker.New()
	c := New("r1", f.Docker(5*time.Second), nil)
	container(f, "c1", "running")
	var now, most atomic.Int64
	f.OnStart(func(argv []string) {
		if argv[0] == "inspect" {
			n := now.Add(1)
			for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
			}
			time.Sleep(50 * time.Millisecond)
			now.Add(-1)
		}
	})
	var wg sync.WaitGroup
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, there, err := c.Inspect(context.Background(), "c1"); err != nil || !there {
				t.Error(there, err)
			}
		}()
	}
	wg.Wait()
	if most.Load() > InspectsAtOnce {
		t.Fatalf("%d inspects at once", most.Load())
	}
}

// One that finds no free inspect within its deadline did not answer: never "not there".
func TestAnInspectThatGetsNoTurnDidNotAnswer(t *testing.T) {
	f := fakedocker.New()
	c := New("r1", f.Docker(50*time.Millisecond), nil)
	for range InspectsAtOnce {
		c.inspects <- struct{}{}
	}
	if _, _, err := c.Inspect(context.Background(), "c1"); err == nil {
		t.Fatal("no answer read as an answer")
	}
	if _, err := c.Exists(context.Background(), "c1"); err == nil {
		t.Fatal("no answer read as an answer")
	}
}

package lanes

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOneLaneRunsInOrderAndTwoLanesRunConcurrently(t *testing.T) {
	l := New(context.Background())
	defer l.Close()
	var mu sync.Mutex
	var order []string
	release := make(chan struct{})
	l.Submit("a", func(context.Context) { <-release; mu.Lock(); order = append(order, "a1"); mu.Unlock() })
	l.Submit("a", func(context.Context) { mu.Lock(); order = append(order, "a2"); mu.Unlock() })
	done := make(chan struct{})
	l.Submit("b", func(context.Context) { close(done) })
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("lane b waited on lane a")
	}
	close(release)
	<-l.Barrier([]string{"a"})
	if !slices.Equal(order, []string{"a1", "a2"}) {
		t.Fatal(order)
	}
}

func TestCoalesceKeepsOnlyTheNewestPendingJobOfASlot(t *testing.T) {
	l := New(context.Background())
	defer l.Close()
	release := make(chan struct{})
	var ran []int
	l.Submit("k", func(context.Context) { <-release })
	for i := 1; i <= 3; i++ {
		i := i
		l.Coalesce("k", "converge", func(context.Context) { ran = append(ran, i) })
	}
	close(release)
	<-l.Barrier([]string{"k"})
	if !slices.Equal(ran, []int{3}) {
		t.Fatal(ran)
	}
	if l.Pending("k") {
		t.Fatal("an idle lane stayed")
	}
}

func TestAPanickingJobNeverTakesItsLaneDownAndIsLogged(t *testing.T) {
	var buf syncBuffer
	l := New(context.Background(), WithLogger(slog.New(slog.NewJSONHandler(&buf, nil))))
	defer l.Close()
	l.Submit("lease/a", func(context.Context) { panic("boom") })
	ok := make(chan struct{})
	l.Submit("lease/a", func(context.Context) { close(ok) })
	select {
	case <-ok:
	case <-time.After(2 * time.Second):
		t.Fatal("the lane died")
	}
	var line map[string]any
	if err := json.Unmarshal([]byte(buf.String()), &line); err != nil {
		t.Fatal(buf.String(), err)
	}
	if line["level"] != "ERROR" || line["lane"] != "lease/a" || line["panic"] != "boom" ||
		!strings.Contains(line["msg"].(string), "lease/a") || !strings.Contains(line["stack"].(string), "lanes.") {
		t.Fatal(line)
	}
}

// syncBuffer is a bytes.Buffer safe to write from a lane and read from the test.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestClosedLanesRefuseWork(t *testing.T) {
	l := New(context.Background())
	l.Close()
	if l.Submit("k", func(context.Context) {}) {
		t.Fatal("accepted after close")
	}
	if !l.Wait(context.Background()) {
		t.Fatal("wait")
	}
}

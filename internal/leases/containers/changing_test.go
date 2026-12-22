package containers

import (
	"context"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
)

// qits-4383: a container stopped to be replaced is answered as last read, never as exited.
func TestAContainerBeingChangedIsAnsweredAsLastReadAndNotAsked(t *testing.T) {
	f := fakedocker.New()
	c := New("r1", f.Docker(time.Second), nil)
	container(f, "c1", "running")
	list(t, c)
	c.Changing("l-c1")
	container(f, "c1", "exited")
	f.Answer("ps", 0, "c1|exited|l-c1\n", "")
	before := len(f.CallsOf("inspect"))
	s := of(t, list(t, c), "c1")
	if !s.Running() || s.Answered() || len(f.CallsOf("inspect")) != before {
		t.Fatalf("%+v %v", s, f.CallsOf("inspect")[before:])
	}
	if !c.Unsettled("l-c1") {
		t.Fatal("unsettled")
	}
	c.Settled("l-c1")
	if s := of(t, list(t, c), "c1"); s.Status != "exited" || !s.Answered() {
		t.Fatalf("a listing begun after the change reads it: %+v", s)
	}
}

// A change that begins and ends while docker answers the inspect: what docker said may be its middle.
func TestAChangeDuringItsInspectKeepsTheLastRead(t *testing.T) {
	f := fakedocker.New()
	c := New("r1", f.Docker(time.Second), nil)
	container(f, "c1", "running")
	list(t, c)
	container(f, "c1", "exited")
	var once sync.Once
	f.OnStart(func(argv []string) {
		if argv[0] == "inspect" && argv[len(argv)-1] == "c1" {
			once.Do(func() { c.Changing("l-c1"); c.Settled("l-c1") })
		}
	})
	if s := of(t, list(t, c), "c1"); !s.Running() || s.Answered() {
		t.Fatalf("%+v", s)
	}
	f.OnStart(nil)
	if s := of(t, list(t, c), "c1"); s.Status != "exited" {
		t.Fatalf("%+v", s)
	}
}

// Unchanged ends a change that changed nothing; the marks of no listing are kept for ever.
func TestUnchangedAndTheMarksAreForgotten(t *testing.T) {
	f := fakedocker.New()
	c := New("r1", f.Docker(time.Second), nil)
	container(f, "c1", "running")
	c.Changing("l-c1")
	c.Changing("l-c1")
	c.Unchanged("l-c1")
	if !c.Unsettled("l-c1") {
		t.Fatal("two changes, one ended")
	}
	c.Settled("l-c1")
	if c.Unsettled("l-c1") {
		t.Fatal("settled")
	}
	if _, err := c.List(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.changed) != 0 || len(c.changing) != 0 || len(c.lists) != 0 {
		t.Fatalf("%v %v %v", c.changed, c.changing, c.lists)
	}
}

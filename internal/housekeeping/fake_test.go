package housekeeping

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// fakeDocker answers each argv by the longest answer key its joined line
// starts with, and records every argv with its deadline. No process.
type fakeDocker struct {
	mu        sync.Mutex
	answers   map[string]docker.Separated
	calls     [][]string
	deadlines []time.Duration
	// fallback answers an argv no key matches.
	fallback docker.Separated
	// before runs first on every call (tests advance clocks or block here).
	before func(argv []string)
	// hook, when it answers, replaces the table.
	hook func(argv []string) (docker.Separated, bool)
}

func newFake() *fakeDocker { return &fakeDocker{answers: map[string]docker.Separated{}} }

func (f *fakeDocker) answer(prefix, stdout string) { f.answerWith(prefix, 0, stdout, "") }

func (f *fakeDocker) answerWith(prefix string, exit int, stdout, stderr string) {
	f.set(prefix, docker.Separated{ExitCode: exit, Stdout: stdout, StderrTail: stderr})
}

func (f *fakeDocker) timeout(prefix string) {
	f.set(prefix, docker.Separated{ExitCode: -1, TimedOut: true})
}

func (f *fakeDocker) set(prefix string, s docker.Separated) {
	f.mu.Lock()
	f.answers[prefix] = s
	f.mu.Unlock()
}

func (f *fakeDocker) clear() {
	f.mu.Lock()
	f.answers = map[string]docker.Separated{}
	f.calls = nil
	f.deadlines = nil
	f.mu.Unlock()
}

func (f *fakeDocker) run(_ context.Context, argv []string, deadline time.Duration) docker.Separated {
	if f.before != nil {
		f.before(argv)
	}
	f.mu.Lock()
	f.calls = append(f.calls, append([]string(nil), argv...))
	f.deadlines = append(f.deadlines, deadline)
	hook := f.hook
	f.mu.Unlock()
	if hook != nil {
		if s, ok := hook(argv); ok {
			return s
		}
	}
	line := strings.Join(argv, " ")
	f.mu.Lock()
	defer f.mu.Unlock()
	best, found := "", false
	for key := range f.answers {
		if strings.HasPrefix(line, key) && (!found || len(key) > len(best)) {
			best, found = key, true
		}
	}
	if !found {
		return f.fallback
	}
	return f.answers[best]
}

func (f *fakeDocker) docker() *runner.Docker {
	return runner.NewFakeDocker("docker", 10*time.Second, f.run)
}

// lines is every call joined by spaces.
func (f *fakeDocker) lines() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []string{}
	for _, c := range f.calls {
		out = append(out, strings.Join(c, " "))
	}
	return out
}

func (f *fakeDocker) starting(prefix string) []string {
	out := []string{}
	for _, l := range f.lines() {
		if strings.HasPrefix(l, prefix) {
			out = append(out, l)
		}
	}
	return out
}

func (f *fakeDocker) deadlineOf(line string) time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, c := range f.calls {
		if strings.Join(c, " ") == line {
			return f.deadlines[i]
		}
	}
	return -1
}

func equal[T comparable](t *testing.T, want, got T, what ...string) {
	t.Helper()
	if want != got {
		t.Fatalf("%s: want %v, got %v", strings.Join(what, " "), want, got)
	}
}

func equalSlices[T comparable](t *testing.T, want, got []T, what ...string) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("%s:\nwant %v\n got %v", strings.Join(what, " "), want, got)
	}
	for i := range want {
		if want[i] != got[i] {
			t.Fatalf("%s:\nwant %v\n got %v", strings.Join(what, " "), want, got)
		}
	}
}

func equalMaps[K, V comparable](t *testing.T, want, got map[K]V, what ...string) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("%s: want %v, got %v", strings.Join(what, " "), want, got)
	}
	for k, v := range want {
		if g, ok := got[k]; !ok || g != v {
			t.Fatalf("%s: want %v, got %v", strings.Join(what, " "), want, got)
		}
	}
}

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

package selfupdate

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// fakeDocker answers like the toolkit's testing.FakeDocker: scripted answers
// by verb (ps, inspect, image-inspect, image-rm, volume-rm, network-connect,
// run, run-rm, create, start, pull, rm, ...), optionally only for calls that
// carry an argument, else a small state model of containers and volumes. It
// records every argv without the binary, and a pull's --config directory's
// config.json as it was when docker ran.
type fakeDocker struct {
	mu         sync.Mutex
	calls      [][]string
	configs    []string
	answers    []answer
	containers map[string]map[string]string
	volumes    map[string]map[string]string
	deadlines  []time.Duration
	// wrap, when set, sees every call and may change its answer.
	wrap func(args []string, s docker.Separated) docker.Separated
}

type answer struct {
	verb, arg string
	s         docker.Separated
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{containers: map[string]map[string]string{}, volumes: map[string]map[string]string{}}
}

func (f *fakeDocker) docker(deadline time.Duration) *runner.Docker {
	return runner.NewFakeDocker("docker", deadline, f.run)
}

func (f *fakeDocker) answer(verb string, exit int, stdout, stderr string) {
	f.answerFor(verb, "", exit, stdout, stderr)
}

func (f *fakeDocker) answerFor(verb, arg string, exit int, stdout, stderr string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers = append(f.answers, answer{verb, arg, docker.Separated{ExitCode: exit, Stdout: stdout, StderrTail: stderr}})
}

func (f *fakeDocker) hang(verb string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers = append(f.answers, answer{verb: verb, s: docker.Separated{ExitCode: -1, TimedOut: true}})
}

func (f *fakeDocker) container(name string, labels map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containers[name] = labels
}

func (f *fakeDocker) volume(name string, labels map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.volumes[name] = labels
}

func (f *fakeDocker) allCalls() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]string(nil), f.calls...)
}

// callsOf is every call whose first word (after a --config) is verb.
func (f *fakeDocker) callsOf(verb string) [][]string {
	var out [][]string
	for _, c := range f.allCalls() {
		if len(c) > 0 && c[0] == verb {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeDocker) containerNames() []string { return f.keys(f.containers) }
func (f *fakeDocker) volumeNames() []string    { return f.keys(f.volumes) }

func (f *fakeDocker) keys(m map[string]map[string]string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []string{}
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// withoutConfig drops a leading --config <dir>.
func withoutConfig(args []string) []string {
	if len(args) >= 2 && args[0] == "--config" {
		return args[2:]
	}
	return args
}

func verbOf(args []string) string {
	if len(args) == 0 {
		return ""
	}
	switch args[0] {
	case "image", "volume", "network":
		if len(args) > 1 {
			return args[0] + "-" + args[1]
		}
	case "run":
		if len(args) > 1 && args[1] == "--rm" {
			return "run-rm"
		}
	}
	return args[0]
}

func (f *fakeDocker) run(_ context.Context, argv []string, deadline time.Duration) docker.Separated {
	raw := append([]string(nil), argv[1:]...)
	f.mu.Lock()
	if len(raw) >= 2 && raw[0] == "--config" {
		b, _ := os.ReadFile(raw[1] + "/config.json")
		f.configs = append(f.configs, string(b))
	}
	args := withoutConfig(raw)
	f.calls = append(f.calls, raw)
	f.deadlines = append(f.deadlines, deadline)
	verb := verbOf(args)
	var s docker.Separated
	found := false
	for i := len(f.answers) - 1; i >= 0; i-- {
		a := f.answers[i]
		if a.verb == verb && (a.arg == "" || contains(args, a.arg)) {
			s, found = a.s, true
			break
		}
	}
	if !found {
		s = f.model(args)
	} else if s.ExitCode == 0 && !s.TimedOut {
		f.apply(args)
	}
	wrap := f.wrap
	f.mu.Unlock()
	if wrap != nil {
		s = wrap(args, s)
	}
	return s
}

func contains(args []string, arg string) bool {
	for _, a := range args {
		if a == arg {
			return true
		}
	}
	return false
}

// apply makes a scripted success's removal real in the model.
func (f *fakeDocker) apply(args []string) {
	switch verbOf(args) {
	case "rm":
		for _, n := range args[2:] {
			delete(f.containers, n)
		}
	case "volume-rm":
		delete(f.volumes, args[len(args)-1])
	}
}

func ok(stdout string) docker.Separated { return docker.Separated{Stdout: stdout} }

func (f *fakeDocker) matching(m map[string]map[string]string, args []string) []string {
	var out []string
	for name, labels := range m {
		keep := true
		for i, a := range args {
			if a != "--filter" || i+1 >= len(args) {
				continue
			}
			if !strings.HasPrefix(args[i+1], "label=") {
				keep = false // ancestor= and the like: the model knows no images
				continue
			}
			kv := strings.SplitN(strings.TrimPrefix(args[i+1], "label="), "=", 2)
			if len(kv) != 2 || labels[kv[0]] != kv[1] {
				keep = false
			}
		}
		if keep {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func (f *fakeDocker) model(args []string) docker.Separated {
	switch verbOf(args) {
	case "ps":
		names := f.matching(f.containers, args)
		if len(names) == 0 {
			return ok("")
		}
		return ok(strings.Join(names, "\n") + "\n")
	case "volume-ls":
		names := f.matching(f.volumes, args)
		if len(names) == 0 {
			return ok("")
		}
		return ok(strings.Join(names, "\n") + "\n")
	case "rm":
		for _, n := range args[2:] {
			delete(f.containers, n)
		}
		return ok("")
	case "volume-rm":
		n := args[len(args)-1]
		if _, there := f.volumes[n]; !there {
			return docker.Separated{ExitCode: 1, StderrTail: "Error response from daemon: get " + n + ": no such volume"}
		}
		delete(f.volumes, n)
		return ok("")
	case "inspect":
		n := args[len(args)-1]
		if _, there := f.containers[n]; there {
			return ok("exited\n")
		}
		return docker.Separated{ExitCode: 1, StderrTail: "Error: No such object: " + n}
	case "image-inspect":
		return docker.Separated{ExitCode: 1, StderrTail: "Error: No such image"}
	case "run":
		return ok(strings.Repeat("e", 64) + "\n")
	case "create":
		return ok(strings.Repeat("c", 64) + "\n")
	}
	return ok("")
}

// --- shared helpers --------------------------------------------------------------------------------

type lines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (l *lines) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(l, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func equal(t *testing.T, want, got any, msg ...any) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("%v\nwant %#v\n got %#v", msg, want, got)
	}
}

func check(t *testing.T, cond bool, msg ...any) {
	t.Helper()
	if !cond {
		t.Fatal(msg...)
	}
}

// get is v, and a panic (a failed test) on err.
func get[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func index(calls [][]string, want []string) int {
	for i, c := range calls {
		if reflect.DeepEqual(c, want) {
			return i
		}
	}
	return -1
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

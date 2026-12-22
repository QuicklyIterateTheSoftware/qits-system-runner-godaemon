package edge

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// scripted is a docker answering per argv part, the Java suites' LinkedHashMap
// of answers: the first rule (in the order first put) whose part the joined
// argv starts with (prefix) or contains matches; else the fallback. It
// records every argv (with the binary) and its deadline.
type scripted struct {
	mu        sync.Mutex
	keys      []string
	rules     map[string]rule
	calls     [][]string
	deadlines []time.Duration
	fallback  runner.DockerResult
	panics    string
}

type rule struct {
	prefix bool
	r      runner.DockerResult
	fn     func(argv []string) runner.DockerResult
}

func newScripted() *scripted { return &scripted{rules: map[string]rule{}} }

func (s *scripted) put(part string, r rule) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.rules[part]; !ok {
		s.keys = append(s.keys, part)
	}
	s.rules[part] = r
}

func (s *scripted) prefix(part string, r runner.DockerResult)   { s.put(part, rule{prefix: true, r: r}) }
func (s *scripted) contains(part string, r runner.DockerResult) { s.put(part, rule{r: r}) }
func (s *scripted) answer(part string, stdout string)           { s.prefix(part, ok(stdout)) }

func ok(stdout string) runner.DockerResult { return runner.DockerResult{Stdout: stdout} }
func failed(code int, stderr string) runner.DockerResult {
	return runner.DockerResult{ExitCode: code, Stderr: stderr}
}
func timedOut() runner.DockerResult { return runner.DockerResult{ExitCode: -1, TimedOut: true} }

func (s *scripted) docker(deadline time.Duration) *runner.Docker {
	return runner.NewFakeDocker("docker", deadline, func(_ context.Context, argv []string, d time.Duration) docker.Separated {
		s.mu.Lock()
		s.calls = append(s.calls, slicesClone(argv))
		s.deadlines = append(s.deadlines, d)
		if s.panics != "" {
			msg := s.panics
			s.mu.Unlock()
			panic(msg)
		}
		joined := strings.Join(argv, " ")
		answer := s.fallback
		for _, k := range s.keys {
			r := s.rules[k]
			if (r.prefix && strings.HasPrefix(joined, k)) || (!r.prefix && strings.Contains(joined, k)) {
				answer = r.r
				if r.fn != nil {
					s.mu.Unlock()
					answer = r.fn(argv)
					s.mu.Lock()
				}
				break
			}
		}
		s.mu.Unlock()
		return docker.Separated{ExitCode: answer.ExitCode, Stdout: answer.Stdout, StderrTail: answer.Stderr, TimedOut: answer.TimedOut}
	})
}

func (s *scripted) recorded() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]string, len(s.calls))
	copy(out, s.calls)
	return out
}

func (s *scripted) callsWith(part string) [][]string {
	var out [][]string
	for _, c := range s.recorded() {
		if strings.Contains(strings.Join(c, " "), part) {
			out = append(out, c)
		}
	}
	return out
}

func slicesClone(a []string) []string { return append([]string(nil), a...) }

func eq(t *testing.T, want, got any, what ...any) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("%v\nwant %#v\n got %#v", what, want, got)
	}
}

func check(t *testing.T, cond bool, what ...any) {
	t.Helper()
	if !cond {
		t.Fatal(what...)
	}
}

// logBuffer is a logger whose text a test reads.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func newLog() (*slog.Logger, *logBuffer) {
	b := &logBuffer{}
	return slog.New(slog.NewTextHandler(b, &slog.HandlerOptions{Level: slog.LevelDebug})), b
}

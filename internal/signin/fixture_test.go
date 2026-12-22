package signin

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

const (
	testImage     = "registry.qits.example.eu/qits/workspace:2026.1023.1"
	dotClaude     = "qits-system-runner-dot-claude-r1"
	suffix        = "a1b2c3"
	probeBox      = "qits-system-runner-login-probe-r1-" + suffix
	firstRunBox   = "qits-system-runner-first-run-r1-" + suffix
	credentialBox = "qits-system-runner-claude-credential-r1-" + suffix
	owner         = "qits.system.runner=r1"
)

// logs captures every record whole: its message and every attribute, so a
// secret anywhere in a line is found.
type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) Enabled(context.Context, slog.Level) bool { return true }
func (l *logs) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(r.Level.String() + " " + r.Message)
	r.Attrs(func(a slog.Attr) bool {
		b.WriteString(" " + a.Key + "=" + a.Value.String())
		return true
	})
	l.mu.Lock()
	l.lines = append(l.lines, b.String())
	l.mu.Unlock()
	return nil
}
func (l *logs) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &attrLogs{logs: l, attrs: attrs}
}
func (l *logs) WithGroup(string) slog.Handler { return l }

type attrLogs struct {
	*logs
	attrs []slog.Attr
}

func (a *attrLogs) Handle(ctx context.Context, r slog.Record) error {
	r.AddAttrs(a.attrs...)
	return a.logs.Handle(ctx, r)
}

func (l *logs) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

func (l *logs) any(t *testing.T, parts ...string) {
	t.Helper()
	for _, line := range l.all() {
		all := true
		for _, p := range parts {
			if !strings.Contains(line, p) {
				all = false
				break
			}
		}
		if all {
			return
		}
	}
	t.Fatalf("no line with %q in %q", parts, l.all())
}

func (l *logs) none(t *testing.T, secrets ...string) {
	t.Helper()
	for _, line := range l.all() {
		for _, s := range secrets {
			if strings.Contains(line, s) {
				t.Fatalf("a secret logged: %s", line)
			}
		}
	}
}

// fakeDoor is qits-egress's credential doors as a suite scripts them: every PUT recorded, each answer set.
type fakeDoor struct {
	mu        sync.Mutex
	puts      []put
	putStatus int
	putErr    error
	getStatus int
	getBody   string
	getErr    error
	gets      int
	onPut     func()
}

type put struct{ mode, body string }

func newFakeDoor() *fakeDoor { return &fakeDoor{putStatus: 204, getStatus: 200, getBody: heldBody("")} }

// heldBody is GET's body: held, with lastRefreshError ("" for none).
func heldBody(refreshError string) string {
	e := "null"
	if refreshError != "" {
		e = `"` + refreshError + `"`
	}
	return `{"held":true,"expiresAt":"2026-12-01T00:00:00Z","scopes":["user:inference"],` +
		`"subscriptionType":"max","rateLimitTier":"default_claude_max_20x",` +
		`"source":"hand-over r1","lastRefreshAt":null,"lastRefreshError":` + e + `}`
}

const notHeldBody = `{"held":false,"expiresAt":null,"scopes":null,"lastRefreshError":null}`

func (d *fakeDoor) Put(_ context.Context, mode, body string) (Answer, error) {
	d.mu.Lock()
	d.puts = append(d.puts, put{mode, body})
	on := d.onPut
	d.mu.Unlock()
	if on != nil {
		on()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.putErr != nil {
		return Answer{}, d.putErr
	}
	return Answer{Status: d.putStatus}, nil
}

func (d *fakeDoor) Get(context.Context) (Answer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.gets++
	if d.getErr != nil {
		return Answer{}, d.getErr
	}
	return Answer{Status: d.getStatus, Body: d.getBody}, nil
}

func (d *fakeDoor) modes() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, p := range d.puts {
		out = append(out, p.mode)
	}
	return out
}

// node is one target's docker, volumes and names, as the area's parts take them.
type node struct {
	fake    *fakedocker.Fake
	docker  *runner.Docker
	helpers *volumes.Helpers
	volumes *volumes.Volumes
	names   names.Names
	logs    *logs
	log     *slog.Logger
}

func newNode(external settings.ExternalVolumes) *node {
	fake := fakedocker.New()
	d := fake.Docker(10 * time.Second)
	l := &logs{}
	log := slog.New(l)
	h := volumes.NewHelpers("r1", d, log)
	h.Suffix = func() string { return suffix }
	return &node{fake: fake, docker: d, helpers: h, volumes: volumes.New("r1", external), names: names.New("r1"),
		logs: l, log: log}
}

func (n *node) handOver(door Door, now time.Time) *HandOver {
	return NewHandOver(n.docker, n.helpers, n.volumes, n.names, door, func() time.Time { return now }, n.log)
}

func (n *node) probe(handOver *HandOver, now time.Time) *Probe {
	return NewProbe(n.docker, n.helpers, n.volumes, n.names, handOver, func() time.Time { return now }, n.log)
}

// runs is every docker run, the binary left out.
func (n *node) runs() [][]string { return n.fake.CallsOf("run") }

// lastArgs is the last argument of every docker run.
func (n *node) lastArgs() []string {
	var out []string
	for _, c := range n.runs() {
		out = append(out, c[len(c)-1])
	}
	return out
}

func (n *node) answerFor(key, object string, code int, out, err string) {
	n.fake.AnswerFor(key, object, code, out, err)
}

func eqStrings(t *testing.T, what string, want, got []string) {
	t.Helper()
	if fmt.Sprint(want) != fmt.Sprint(got) || len(want) != len(got) {
		t.Fatalf("%s:\nwant %q\ngot  %q", what, want, got)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

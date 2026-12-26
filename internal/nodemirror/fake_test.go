package nodemirror_test

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// The area is the leases area's node mirror port.
var _ leases.Mirror = (*nodemirror.Area)(nil)

// The fixture of NodeMirrorPlaneTest and NodeGitObjectsViewTest, against the
// leases area's fake docker. Java's FakeDocker answered the reachability probe
// as a `docker run --rm ... wget`; the Go probe is Options.Probe (qits-4386),
// answered by fakeProbe.

const (
	target     = "r1"
	mirrorName = "qits-system-runner-mirror-r1"
	stateVol   = "qits-system-runner-mirror-git-r1"
	nodeGitVol = "qits-system-runner-node-git-r1"
	artsVol    = "qits-system-runner-mirror-artifacts-r1"
	imagesVol  = "qits-system-runner-mirror-images-r1"
	buildNet   = "qits-system-runner-build-r1"
	writerBase = "qits-system-runner-node-git-write-r1"
	proberBase = "qits-system-runner-mirror-probe-r1"
	leaseNet   = "qits-system-runner-leases-r1"
	runnerImg  = "registry.example:5000/qits/qits-system-runner:1"
	mirrorImg  = "registry.example:5000/qits/qits-mirror-node:2026.1202.1"
	githost    = "https://githost.qits.example.eu/git"
	secret     = "s3cr3t-mirror-secret"
	gateway    = "172.30.0.1"
	buildGW    = "172.31.0.1"

	ready          = "http://172.30.0.1:47380/ready"
	readyGit       = "http://172.30.0.1:47380/ready/git"
	readyArtifacts = "http://172.30.0.1:47380/ready/artifacts"

	registryURL    = "https://registry.qits.example.eu"
	mirrorURL      = "https://mirror.qits.example.eu"
	imageMirrorURL = "https://mirror.qits.example.eu"

	staleStamp = "0123456789abcdef"

	routing = "[url \"http://172.30.0.1:47380/git/\"]\n" +
		"\tinsteadOf = https://githost.qits.example.eu/git/\n" +
		"[url \"https://githost.qits.example.eu/\"]\n" +
		"\tpushInsteadOf = https://githost.qits.example.eu/\n"

	artifactsEnv = "QITS_NODE_MAVEN_REPOSITORY_URL=http://172.30.0.1:47380/artifacts/registry/artifacts/maven/maven\n" +
		"QITS_NODE_MAVEN_CENTRAL_URL=http://172.30.0.1:47380/artifacts/registry/artifacts/maven/central\n" +
		"QITS_NODE_MAVEN_GOOGLE_URL=http://172.30.0.1:47380/artifacts/registry/artifacts/maven/google\n" +
		"QITS_NODE_NPM_REGISTRY_URL=http://172.30.0.1:47380/artifacts/registry/artifacts/npm/npm/\n" +
		"QITS_NODE_NPM_PROXY_URL=http://172.30.0.1:47380/artifacts/registry/artifacts/npm/npmjs/\n" +
		"QITS_NODE_GOPROXY=http://172.30.0.1:47380/artifacts/registry/artifacts/go/go," +
		"http://172.30.0.1:47380/artifacts/registry/artifacts/go/golang,off\n"
)

func p(s string) *string { return &s }

// on is Java's NodeMirror.on(...): git alone.
func on() protocol.NodeMirror {
	return protocol.NodeMirror{Git: true, Image: p(mirrorImg), ClientID: p("node-mirror-client"), ClientSecret: p(secret),
		TokenURL: p("https://idp.qits.example.eu/idp/token"), GithostURL: p(githost),
		EventsURL: p("https://events.qits.example.eu"), ProjectsURL: p("https://projects.qits.example.eu")}
}

func both() protocol.NodeMirror {
	m := on()
	m.Artifacts, m.RegistryURL, m.MirrorURL = true, p(registryURL), p(mirrorURL)
	return m
}

func artifactsOnly() protocol.NodeMirror {
	m := both()
	m.Git, m.GithostURL, m.EventsURL, m.ProjectsURL = false, nil, nil, nil
	return m
}

func imagesOnly() protocol.NodeMirror {
	m := on()
	m.Git, m.Images, m.GithostURL, m.EventsURL, m.ProjectsURL = false, true, nil, nil, nil
	m.RegistryURL, m.ImageMirrorURL = p(registryURL), p(imageMirrorURL)
	return m
}

func gitAndImages() protocol.NodeMirror {
	m := on()
	m.Images, m.RegistryURL, m.ImageMirrorURL = true, p(registryURL), p(imageMirrorURL)
	return m
}

func off() protocol.NodeMirror { return protocol.NodeMirror{} }

func withPrefix(m protocol.NodeMirror, prefix *string) protocol.NodeMirror {
	m.GoModulePrefix = prefix
	return m
}

// fakeProbe is Options.Probe: it records every url and answers OK unless told otherwise.
type fakeProbe struct {
	mu      sync.Mutex
	urls    []string
	answers map[string]nodemirror.ProbeAnswer
}

func (f *fakeProbe) probe(_ context.Context, url string) nodemirror.ProbeAnswer {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.urls = append(f.urls, url)
	if a, ok := f.answers[url]; ok {
		return a
	}
	return nodemirror.ProbeAnswer{OK: true}
}

func (f *fakeProbe) answer(url string, a nodemirror.ProbeAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[url] = a
}

func (f *fakeProbe) all() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.urls...)
}

func (f *fakeProbe) of(url string) int {
	n := 0
	for _, u := range f.all() {
		if u == url {
			n++
		}
	}
	return n
}

var (
	refused     = nodemirror.ProbeAnswer{Detail: "dial tcp 172.30.0.1:47380: connect: connection refused"}
	answered503 = nodemirror.ProbeAnswer{Detail: "http://172.30.0.1:47380/ready/artifacts answered 503 Service Unavailable"}
	timedOut    = nodemirror.ProbeAnswer{TimedOut: true, Detail: "context deadline exceeded"}
)

// fakePlane is the build plane: its network, and how often it was ensured.
type fakePlane struct {
	mu      sync.Mutex
	ensures int
	answer  string
}

func (f *fakePlane) BuildNetwork() string { return buildNet }
func (f *fakePlane) EnsureNetwork(context.Context) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensures++
	return f.answer
}
func (f *fakePlane) Recache() {}

// fakeRegistry is the runner's registry pull: the images it was asked for and its answer.
type fakeRegistry struct {
	mu     sync.Mutex
	pulled []string
	answer string
}

func (f *fakeRegistry) PullImage(_ context.Context, image string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulled = append(f.pulled, image)
	return f.answer
}

// logs captures every record as "LEVEL message".
type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) Enabled(context.Context, slog.Level) bool { return true }
func (l *logs) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, r.Level.String()+" "+r.Message)
	return nil
}
func (l *logs) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *logs) WithGroup(string) slog.Handler      { return l }

func (l *logs) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

func (l *logs) reset() {
	l.mu.Lock()
	l.lines = nil
	l.mu.Unlock()
}

type fixture struct {
	t        *testing.T
	fake     *fakedocker.Fake
	d        *runner.Docker
	stateDir string
	plane    *fakePlane
	registry *fakeRegistry
	probe    *fakeProbe
	logs     *logs
	helper   string
	mu       sync.Mutex
	seq      int
	// clock is the area's Now while set; kicked the leases it kicked; askAgain its Options.AskAgain.
	clock  time.Time
	kicked []runner.LeaseID
	// kickedAll is how often it kicked every lease.
	kickedAll int
	askAgain  time.Duration
	// dockerPulls has the area pull with docker itself, so a pull is among the fake's calls.
	dockerPulls bool
	a           *nodemirror.Area
}

const deadline = 10 * time.Second

func newFixture(t *testing.T) *fixture {
	return newFixtureWithin(t, deadline)
}

// newFixtureWithin is the fixture whose docker calls are bounded by within.
func newFixtureWithin(t *testing.T, within time.Duration) *fixture {
	f := &fixture{t: t, fake: fakedocker.New(), stateDir: t.TempDir(), plane: &fakePlane{},
		registry: &fakeRegistry{}, probe: &fakeProbe{answers: map[string]nodemirror.ProbeAnswer{}}, logs: &logs{},
		helper: runnerImg}
	f.d = f.fake.Docker(within)
	// the lease network's inspect: present (ensure) and its gateway, one answer for both
	f.fake.AnswerFor("network-inspect", leaseNet, 0, gateway+" \n", "")
	f.fake.AnswerFor("network-inspect", buildNet, 0, buildGW+" \n", "")
	f.a = f.area()
	return f
}

// area is a new area over the same node and state directory: a restarted runner.
func (f *fixture) area() *nodemirror.Area {
	env := runner.Env{Settings: settings.Settings{RunnerID: target, StateDir: f.stateDir}, Docker: f.d,
		Log: slog.New(f.logs), Now: f.now, Kick: f.kick}
	helpers := volumes.NewHelpers(target, f.d, nil)
	helpers.Suffix = func() string {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.seq++
		return fmt.Sprintf("s%03d", f.seq)
	}
	var registry nodemirror.Registry = f.registry
	if f.dockerPulls {
		registry = nil
	}
	a, err := nodemirror.New(env, nodemirror.Options{Plane: f.plane, Registry: registry,
		HelperImage: func(context.Context) string { return f.helper }, Probe: f.probe.probe, Helpers: helpers,
		LookEvery: -1, AskAgain: f.askAgain, CopyWithin: 50 * time.Millisecond})
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(a.Stop)
	return a
}

func (f *fixture) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.clock.IsZero() {
		return time.Now()
	}
	return f.clock
}

func (f *fixture) kick(ids ...runner.LeaseID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kicked = append(f.kicked, ids...)
	if len(ids) == 0 {
		f.kickedAll++
	}
}

func (f *fixture) kicks() []runner.LeaseID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]runner.LeaseID(nil), f.kicked...)
}

func (f *fixture) converge(m *protocol.NodeMirror, resets *protocol.NodeMirrorResets) {
	f.a.ConvergeNow(context.Background(), m, resets)
}

func (f *fixture) on(m protocol.NodeMirror) { f.converge(&m, nil) }

func (f *fixture) stamp(m protocol.NodeMirror, gw string) string {
	return f.a.Desired(m, gw, "").Stamp
}

func (f *fixture) stamp3(m protocol.NodeMirror, gw, bgw string) string {
	return f.a.Desired(m, gw, bgw).Stamp
}

func (f *fixture) mirrorIs(stamp, status, health string) {
	f.fake.AnswerFor("inspect", mirrorName, 0, stamp+"|"+status+"|"+health+"\n", "")
}

func (f *fixture) mirrorAbsent() {
	f.fake.AnswerFor("inspect", mirrorName, 1, "", "Error: No such object: "+mirrorName)
}

func (f *fixture) check(m *protocol.NodeMirror) runner.CheckResult {
	return f.a.Check(context.Background(), m)
}

func (f *fixture) runsWith(arg string) [][]string {
	var out [][]string
	for _, c := range f.fake.CallsOf("run") {
		if contains(c, arg) {
			out = append(out, c)
		}
	}
	return out
}

func (f *fixture) writes() [][]string          { return f.runsWith(nodemirror.WriterArg0) }
func (f *fixture) artifactsWrites() [][]string { return f.runsWith(nodemirror.ArtifactsArg0) }
func (f *fixture) opens() [][]string           { return f.runsWith(nodemirror.OpenerArg0) }

func envOf(call []string, env string) string {
	for i, a := range call {
		if a == "-e" && i+1 < len(call) && strings.HasPrefix(call[i+1], env+"=") {
			return strings.TrimPrefix(call[i+1], env+"=")
		}
	}
	return "<none>"
}

func (f *fixture) lastWritten() string {
	w := f.writes()
	if len(w) == 0 {
		f.t.Fatalf("nothing written: %v", f.fake.Calls())
	}
	return envOf(w[len(w)-1], nodemirror.ContentEnv)
}

func (f *fixture) lastWrittenArtifacts() string {
	w := f.artifactsWrites()
	if len(w) == 0 {
		f.t.Fatalf("nothing written: %v", f.fake.Calls())
	}
	return envOf(w[len(w)-1], nodemirror.ArtifactsEnv)
}

func (f *fixture) has(call ...string) bool {
	for _, c := range f.fake.Calls() {
		if reflect.DeepEqual(fakedocker.WithoutConfig(c), call) {
			return true
		}
	}
	return false
}

func (f *fixture) since(before int) [][]string {
	calls := f.fake.Calls()
	out := make([][]string, 0, len(calls)-before)
	for _, c := range calls[before:] {
		out = append(out, fakedocker.WithoutConfig(c))
	}
	return out
}

func (f *fixture) mirrorCreate() []string {
	for _, c := range f.fake.CallsOf("create") {
		if contains(c, mirrorName) {
			return c
		}
	}
	f.t.Fatalf("no create of %s: %v", mirrorName, f.fake.Calls())
	return nil
}

func indexOf(calls [][]string, which func([]string) bool) int {
	for i, c := range calls {
		if which(c) {
			return i
		}
	}
	return -1
}

func contains(call []string, arg string) bool {
	for _, a := range call {
		if a == arg {
			return true
		}
	}
	return false
}

func is(want ...string) func([]string) bool {
	return func(c []string) bool { return reflect.DeepEqual(c, want) }
}

// emptied is the git routing writer's call that writes the file empty.
func emptied(c []string) bool {
	return contains(c, nodemirror.WriterArg0) && contains(c, nodemirror.ContentEnv+"=")
}

func written(t *testing.T, s *string) string {
	t.Helper()
	if s == nil {
		return "<never written>"
	}
	return *s
}

func eq(t *testing.T, want, got any, msg ...any) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("%s\nwant %#v\n got %#v", fmt.Sprint(msg...), want, got)
	}
}

func truth(t *testing.T, ok bool, msg ...any) {
	t.Helper()
	if !ok {
		t.Fatal(msg...)
	}
}

func stringOf(v any) string { return fmt.Sprintf("%v", v) }

func nameOf(call []string) string {
	for i, a := range call {
		if a == "--name" && i+1 < len(call) {
			return call[i+1]
		}
	}
	return ""
}

// waitFor polls cond until it holds or 5 s passed.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	end := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

package signin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"
	"qits.wohlben.eu/qits-system-golib/protocol/goldenframes"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// The leases area takes its FirstRun from this area's value (leases.DepsOf):
// a change to either side that breaks the port fails the build here.
var _ leases.FirstRun = (*Area)(nil)

// SignInsTest: the state machine against a fake process seam (the login CLI
// is a fakeProcesses the suite prints into and exits) and the fake docker for
// every docker call around it. The slow work runs on the calling goroutine,
// so every transition a call makes is in order by the time it returns; the
// expiry and the probe's schedule are the After seam's, run by the test.

const (
	claudeBox  = "qits-system-runner-sign-in-claude-r1"
	kimiBox    = "qits-system-runner-sign-in-kimi-r1"
	agyBox     = "qits-system-runner-sign-in-agy-r1"
	claudeHome = "qits-system-runner-claude-sign-in-home-r1"
	s1         = "0b9c7a3e-5d1f-4e2a-9b8c-7d6e5f4a3b2c"
	s2         = "6a1f0e2d-3c4b-4a59-8e7f-6d5c4b3a2918"
	signInURL  = "https://claude.com/cai/oauth/authorize?code=true&client_id=9d1c&response_type=code&state=AbC"
	kimiURL    = "https://www.kimi.com/code/authorize_device?user_code=ABCD-1234"
	agyURL     = "https://accounts.google.com/o/oauth2/auth?access_type=offline&client_id=884354&response_type=code&state=AbC"
	theCode    = "c0de#st4te"
)

// fakeSession is the current session as the area sees it.
type fakeSession struct {
	mu        sync.Mutex
	frames    []protocol.Frame
	connected bool
}

func (s *fakeSession) Send(_ context.Context, f protocol.Frame) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.frames = append(s.frames, f)
	return nil
}
func (s *fakeSession) Taken(runner.LeaseID)    {}
func (s *fakeSession) Released(runner.LeaseID) {}
func (s *fakeSession) Held() []runner.LeaseID  { return nil }
func (s *fakeSession) Quarantined() bool       { return false }
func (s *fakeSession) Connected() bool         { s.mu.Lock(); defer s.mu.Unlock(); return s.connected }
func (s *fakeSession) Bearer(context.Context) (string, error) {
	return "the-runners-own-bearer", nil
}

func (s *fakeSession) progress() []protocol.SignInProgress {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []protocol.SignInProgress
	for _, f := range s.frames {
		if p, ok := f.(protocol.SignInProgress); ok {
			out = append(out, p)
		}
	}
	return out
}

func (s *fakeSession) logins() []protocol.LoginState {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []protocol.LoginState
	for _, f := range s.frames {
		if p, ok := f.(protocol.LoginState); ok {
			out = append(out, p)
		}
	}
	return out
}

// fakeProcesses is the login CLI as the suite plays it.
type fakeProcesses struct {
	mu      sync.Mutex
	started []*fakeRunning
	refuse  error
}

func (p *fakeProcesses) Start(argv []string, output func(string)) (Running, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.refuse != nil {
		return nil, p.refuse
	}
	r := &fakeRunning{argv: argv, output: output}
	p.started = append(p.started, r)
	return r, nil
}

func (p *fakeProcesses) last() *fakeRunning {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.started[len(p.started)-1]
}

func (p *fakeProcesses) count() int { p.mu.Lock(); defer p.mu.Unlock(); return len(p.started) }

type fakeRunning struct {
	argv   []string
	output func(string)
	mu     sync.Mutex
	stdin  strings.Builder
	exited bool
	code   int
	fns    []func(int)
	killed bool
}

func (r *fakeRunning) print(chunk string) { r.output(chunk) }

func (r *fakeRunning) exit(code int) {
	r.mu.Lock()
	if r.exited {
		r.mu.Unlock()
		return
	}
	r.exited, r.code = true, code
	fns := r.fns
	r.fns = nil
	r.mu.Unlock()
	for _, fn := range fns {
		fn(code)
	}
}

func (r *fakeRunning) Write(text string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stdin.WriteString(text)
	return nil
}

func (r *fakeRunning) written() string { r.mu.Lock(); defer r.mu.Unlock(); return r.stdin.String() }

func (r *fakeRunning) OnExit(fn func(int)) {
	r.mu.Lock()
	if r.exited {
		code := r.code
		r.mu.Unlock()
		fn(code)
		return
	}
	r.fns = append(r.fns, fn)
	r.mu.Unlock()
}

func (r *fakeRunning) Kill() {
	r.mu.Lock()
	r.killed = true
	r.mu.Unlock()
	r.exit(137)
}

// timers is the After seam: every timer kept, run when the test says.
type timers struct {
	mu  sync.Mutex
	all []*timer
}

type timer struct {
	d         time.Duration
	f         func()
	cancelled bool
}

func (ts *timers) after(d time.Duration, f func()) func() {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	t := &timer{d: d, f: f}
	ts.all = append(ts.all, t)
	return func() { ts.mu.Lock(); t.cancelled = true; ts.mu.Unlock() }
}

// pending is the timers of d not cancelled.
func (ts *timers) pending(d time.Duration) []*timer {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	var out []*timer
	for _, t := range ts.all {
		if t.d == d && !t.cancelled {
			out = append(out, t)
		}
	}
	return out
}

// scheduled is how many timers of d were ever set.
func (ts *timers) scheduled(d time.Duration) int {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	n := 0
	for _, t := range ts.all {
		if t.d == d {
			n++
		}
	}
	return n
}

type areaFixture struct {
	*node
	a         *Area
	session   *fakeSession
	processes *fakeProcesses
	timers    *timers
	door      *fakeDoor
}

type areaConfig struct {
	handover bool
	external settings.ExternalVolumes
	sync     bool
}

func newArea(t *testing.T, c areaConfig) *areaFixture {
	t.Helper()
	fake := fakedocker.New()
	l := &logs{}
	s := &fakeSession{}
	env := runner.Env{
		Settings: settings.Settings{URL: "https://system.qits.example.eu", RunnerID: "r1"},
		Runner:   settings.Runner{Volumes: c.external, ClaudeHandover: c.handover},
		Docker:   fake.Docker(10 * time.Second), Log: slog.New(l), Session: s,
		Now: func() time.Time { return probeNow },
	}
	ps := &fakeProcesses{}
	ts := &timers{}
	door := newFakeDoor()
	o := Options{Processes: ps, After: ts.after, Suffix: func() string { return suffix }, Door: door,
		Registry: registryFunc(func(context.Context, string) string { return "" })}
	if c.sync {
		o.Work = func(f func()) bool { f(); return true }
	}
	a := New(env, o)
	t.Cleanup(a.Stop)
	n := &node{fake: fake, docker: env.Docker, logs: l, log: env.Log}
	f := &areaFixture{node: n, a: a, session: s, processes: ps, timers: ts, door: door}
	f.answerFor("run", "status", 1, "{\"loggedIn\": false}\n", "")
	f.a.OnAck(context.Background(), protocol.Ack{ProbeImage: protocol.Ptr(testImage)})
	return f
}

type registryFunc func(ctx context.Context, image string) string

func (r registryFunc) PullImage(ctx context.Context, image string) string { return r(ctx, image) }

func (f *areaFixture) signIn(id, harness string) {
	f.a.SignIn(context.Background(), protocol.SignIn{SignInID: id, Harness: harness})
}
func (f *areaFixture) renew(id, harness string) {
	f.a.SignIn(context.Background(), protocol.SignIn{SignInID: id, Harness: harness, Renew: true})
}
func (f *areaFixture) code(id, code string) {
	f.a.Code(context.Background(), protocol.SignInCode{SignInID: id, Code: code})
}
func (f *areaFixture) cancel(id string) {
	f.a.Cancel(context.Background(), protocol.SignInCancel{SignInID: id})
}

// probed is how many probes a sign-in asked for (ScheduleProbe(0)).
func (f *areaFixture) probed() int { return f.timers.scheduled(0) }

func (f *areaFixture) sent() []string {
	var out []string
	for _, p := range f.session.progress() {
		out = append(out, show(p))
	}
	return out
}

func (f *areaFixture) last() protocol.SignInProgress {
	p := f.session.progress()
	return p[len(p)-1]
}

func show(p protocol.SignInProgress) string {
	o := func(s *string) string {
		if s == nil {
			return "-"
		}
		return *s
	}
	return fmt.Sprintf("%s %s %s url=%s code=%s detail=%s", p.SignInID, o(p.Harness), p.State, o(p.URL), o(p.UserCode), o(p.Detail))
}

func progress(id, harness string, state protocol.SignInState, url, code, detail string) string {
	or := func(s string) string {
		if s == "" {
			return "-"
		}
		return s
	}
	return fmt.Sprintf("%s %s %s url=%s code=%s detail=%s", id, harness, state, or(url), or(code), or(detail))
}

func (f *areaFixture) removalsOf(name string) int {
	n := 0
	for _, c := range f.fake.CallsOf("rm") {
		if contains(c, name) {
			n++
		}
	}
	return n
}

// --- claude ------------------------------------------------------------------------------------

func TestClaudeRelaysItsURLTakesTheCodeOnStdinAndSucceedsWithItsKeysThenTheProbe(t *testing.T) {
	f := newArea(t, areaConfig{sync: true})
	f.signIn(s1, "claude")
	claudeStarting := "Starting claude login in " + testImage + "..."
	eqStrings(t, "sent", []string{progress(s1, "claude", protocol.SignInStarting, "", "", claudeStarting)}, f.sent())
	eqStrings(t, "argv", []string{"docker", "run", "--rm", "--name", claudeBox, "-i", "--user", "1000",
		"--entrypoint", "claude", "-v", dotClaude + ":/claude-home", "-e", "HOME=/claude-home", "-e",
		"CLAUDE_CONFIG_DIR=/claude-home/.claude", testImage, "auth", "login"}, f.processes.last().argv)
	status := strings.Join([]string{"run", "--rm", "--name", probeBox, "--label", owner, "--user", "1000",
		"--entrypoint", "claude", "-v", dotClaude + ":/claude-home", "-e", "HOME=/claude-home", "-e",
		"CLAUDE_CONFIG_DIR=/claude-home/.claude", testImage, "auth", "status"}, " ")
	if !contains(f.fake.Joined(), status) {
		t.Fatalf("auth status first, as the probe asks it: %q", f.fake.Joined())
	}
	if f.removalsOf(claudeBox) == 0 {
		t.Fatal("a leftover under the harness's name is removed first")
	}

	login := f.processes.last()
	login.print("\x1b[2mOpening browser to sign in…\x1b[0m\n")
	beforeHalf := len(f.sent())
	login.print("If the browser didn't open, visit: " + signInURL[:40])
	if len(f.sent()) != beforeHalf {
		t.Fatal("half a url is not relayed")
	}
	login.print(signInURL[40:] + "\n")
	login.print("Paste code here if prompted > ")
	eqStrings(t, "awaiting", []string{
		progress(s1, "claude", protocol.SignInStarting, "", "", claudeStarting),
		progress(s1, "claude", protocol.SignInStarting, "", "", "Opening browser to sign in…"),
		progress(s1, "claude", protocol.SignInAwaitingCode, signInURL, "", ""),
	}, f.sent())

	f.code(s1, theCode)
	if login.written() != theCode+"\n" {
		t.Fatal(login.written())
	}
	if f.probed() != 0 {
		t.Fatal(f.probed())
	}
	login.exit(0)
	if got := show(f.last()); got != progress(s1, "claude", protocol.SignInSucceeded, signInURL, "", "") {
		t.Fatal(got)
	}
	if f.probed() != 1 {
		t.Fatal("the probe runs and sends its loginState")
	}
	if !contains(f.lastArgs(), "check") {
		t.Fatal("the first-run keys are made sure of")
	}
	if f.a.RunningFor("claude") != "" {
		t.Fatal("freed")
	}
	f.logs.none(t, theCode, signInURL)
}

func TestAnAlreadyLoggedInClaudeSucceedsAtOnceWithItsKeysAndNoBrowser(t *testing.T) {
	f := newArea(t, areaConfig{sync: true})
	f.answerFor("run", "status", 0, "{\"loggedIn\": true}\n", "")
	f.answerFor("run", "check", 1, "", "")
	f.answerFor("run", "apply", 0, "", "")
	f.signIn(s1, "claude")
	eqStrings(t, "sent", []string{progress(s1, "claude", protocol.SignInSucceeded, "", "", "already signed in")}, f.sent())
	if f.processes.count() != 0 {
		t.Fatal("no login runs")
	}
	eqStrings(t, "runs", []string{"status", "check", "apply"}, f.lastArgs())
	if f.probed() != 1 {
		t.Fatal(f.probed())
	}
}

func TestANonZeroExitFailsWithTheLastLineTheCliPrinted(t *testing.T) {
	f := newArea(t, areaConfig{sync: true})
	f.signIn(s1, "claude")
	login := f.processes.last()
	login.print("If the browser didn't open, visit: " + signInURL + "\nPaste code here if prompted > ")
	f.code(s1, "wrong")
	login.print("\x1b[31mLogin failed: Request failed with status code 400\x1b[39m\n")
	login.exit(1)
	if got := show(f.last()); got != progress(s1, "claude", protocol.SignInFailed, signInURL, "",
		"Login failed: Request failed with status code 400") {
		t.Fatal(got)
	}
	if f.probed() != 0 {
		t.Fatal(f.probed())
	}
	f.signIn(s2, "claude")
	f.processes.last().exit(2)
	if got := *f.last().Detail; got != "the claude login exited 2" {
		t.Fatal("silent: the exit code:", got)
	}
}

// --- kimi --------------------------------------------------------------------------------------

func TestKimiRelaysItsURLAndUserCodeAndSucceedsWithoutFirstRunKeys(t *testing.T) {
	f := newArea(t, areaConfig{sync: true})
	f.signIn(s1, "kimi")
	eqStrings(t, "argv", []string{"docker", "run", "--rm", "--name", kimiBox, "-i", "--user", "1000",
		"--entrypoint", "kimi", "-v", dotClaude + ":/claude-home", "-e", "KIMI_CODE_HOME=/claude-home/.kimi-code",
		testImage, "login"}, f.processes.last().argv)
	login := f.processes.last()
	login.print("Opening browser for Kimi device login: " + kimiURL + "\n")
	login.print("If the browser did not open, paste the URL above and enter code: ABCD-1234\n")
	login.print("Code expires in 1800s.\nWaiting for authorization to complete...\n")
	eqStrings(t, "sent", []string{progress(s1, "kimi", protocol.SignInStarting, "", "", "Starting kimi login in "+testImage+"..."),
		progress(s1, "kimi", protocol.SignInAwaitingBrowser, kimiURL, "ABCD-1234", "")}, f.sent())
	f.code(s1, "nothing-asks-for-this")
	if login.written() != "" {
		t.Fatal("a code goes only to a login awaiting one")
	}
	login.exit(0)
	if f.last().State != protocol.SignInSucceeded || f.probed() != 1 {
		t.Fatal(show(f.last()))
	}
	if len(f.runs()) != 0 {
		t.Fatal("no auth status, no first-run keys for kimi")
	}
}

// --- claude via qits-egress (qits-2665) ---------------------------------------------------------

func TestAClaudeLoginRunsAgainstAThrowawayVolumeGoesToQitsEgressAndLeavesThePlaceholder(t *testing.T) {
	f := newArea(t, areaConfig{sync: true, handover: true})
	f.answerFor("run", "read", 0, readOutput(realLogin), "")
	f.signIn(s1, "claude")
	eqStrings(t, "auth login never mounts the credential volume", []string{"docker", "run", "--rm", "--name", claudeBox,
		"-i", "--user", "1000", "--entrypoint", "claude", "-v", claudeHome + ":/claude-home", "-e", "HOME=/claude-home",
		"-e", "CLAUDE_CONFIG_DIR=/claude-home/.claude", testImage, "auth", "login"}, f.processes.last().argv)
	if _, made := f.fake.Volumes()[claudeHome]; !made {
		t.Fatal("the throwaway volume is made first")
	}
	login := f.processes.last()
	login.print("If the browser didn't open, visit: " + signInURL + "\nPaste code here > ")
	f.code(s1, theCode)
	login.exit(0)
	if f.last().State != protocol.SignInSucceeded {
		t.Fatal(f.sent())
	}
	eqStrings(t, "modes", []string{"replace"}, f.door.modes())
	var readHome, write []string
	for _, c := range f.runs() {
		switch c[len(c)-1] {
		case "read":
			readHome = c
		case "write":
			if write == nil {
				write = c
			}
		}
	}
	if !contains(readHome, claudeHome+":/claude-home") {
		t.Fatal("the login is read off the home")
	}
	if !contains(write, dotClaude+":/claude-home") {
		t.Fatal("the placeholder, to the shared one")
	}
	placed := false
	for _, a := range write {
		placed = placed || (strings.HasPrefix(a, "QITS_CLAUDE_CREDENTIAL=") && strings.Contains(a, Placeholder))
	}
	if !placed {
		t.Fatal(write)
	}
	for _, c := range f.fake.Joined() {
		if strings.Contains(c, realAccess) {
			t.Fatal("a token in", c)
		}
	}
	if _, left := f.fake.Volumes()[claudeHome]; left {
		t.Fatal("the throwaway volume is gone")
	}
	if f.probed() != 1 {
		t.Fatal(f.probed())
	}
	f.logs.none(t, realAccess, realRefresh, theCode, "the-runners-own-bearer")
}

func TestARefusedReplaceFailsTheSignInAndNeverWritesTheLoginToTheSharedVolume(t *testing.T) {
	f := newArea(t, areaConfig{sync: true, handover: true})
	f.door.putStatus = 500
	f.answerFor("run", "read", 0, readOutput(realLogin), "")
	f.signIn(s1, "claude")
	login := f.processes.last()
	login.print("If the browser didn't open, visit: " + signInURL + "\nPaste code here > ")
	f.code(s1, theCode)
	login.exit(0)
	last := f.last()
	if last.State != protocol.SignInFailed || *last.Detail != "qits-egress refused the new claude login: it answered 500" {
		t.Fatal(show(last))
	}
	for _, a := range f.lastArgs() {
		if a == "write" || a == "check" || a == "apply" {
			t.Fatal("nothing written, no first-run keys for a sign-in that failed:", f.lastArgs())
		}
	}
	if _, left := f.fake.Volumes()[claudeHome]; left {
		t.Fatal("the throwaway volume is gone")
	}
	if f.probed() != 0 || f.a.RunningFor("claude") != "" {
		t.Fatal(f.probed())
	}

	f.door.putStatus = 204
	f.door.putErr = errors.New("connection refused")
	f.signIn(s2, "claude")
	f.processes.last().exit(0)
	if got := show(f.last()); got != progress(s2, "claude", protocol.SignInFailed, "", "",
		"could not hand the new claude login to qits-egress: connection refused") {
		t.Fatal(got)
	}
	if contains(f.lastArgs(), "write") {
		t.Fatal("never a write")
	}
}

func TestAFailedOrCancelledClaudeLoginRemovesItsThrowawayVolume(t *testing.T) {
	f := newArea(t, areaConfig{sync: true, handover: true})
	f.answerFor("run", "read", 3, "", "")
	f.signIn(s1, "claude")
	f.processes.last().exit(1)
	if f.last().State != protocol.SignInFailed {
		t.Fatal(show(f.last()))
	}
	if _, left := f.fake.Volumes()[claudeHome]; left {
		t.Fatal("gone after a failure")
	}
	f.signIn(s2, "claude")
	if _, made := f.fake.Volumes()[claudeHome]; !made {
		t.Fatal("made again")
	}
	f.cancel(s2)
	if f.last().State != protocol.SignInCancelled {
		t.Fatal(show(f.last()))
	}
	if _, left := f.fake.Volumes()[claudeHome]; left {
		t.Fatal("gone after a cancel")
	}
	if len(f.door.puts) != 0 {
		t.Fatal(f.door.puts)
	}
}

func TestALoginQitsEgressHoldsIsAlreadySignedInAndOneWithARefreshErrorSignsInAgain(t *testing.T) {
	f := newArea(t, areaConfig{sync: true, handover: true})
	f.answerFor("run", "read", 0, readOutput(placeholderLogin), "")
	f.answerFor("run", "status", 0, "{\"loggedIn\": true}\n", "")
	f.signIn(s1, "claude")
	if got := show(f.last()); got != progress(s1, "claude", protocol.SignInSucceeded, "", "", "already signed in") {
		t.Fatal(got)
	}
	if f.processes.count() != 0 {
		t.Fatal("no login")
	}
	f.door.getBody = heldBody("invalid_grant")
	f.signIn(s2, "claude")
	if got := show(f.last()); got != progress(s2, "claude", protocol.SignInStarting, "", "", "Starting claude login in "+testImage+"...") {
		t.Fatal(got)
	}
	if f.processes.count() != 1 {
		t.Fatal("auth status's yes to a placeholder is not asked")
	}
}

func TestKimiStillSignsInOnTheCredentialVolumeWithTheHandOverOn(t *testing.T) {
	f := newArea(t, areaConfig{sync: true, handover: true})
	f.signIn(s1, "kimi")
	if !contains(f.processes.last().argv, dotClaude+":/claude-home") {
		t.Fatal(f.processes.last().argv)
	}
	f.processes.last().exit(0)
	if f.last().State != protocol.SignInSucceeded || len(f.runs()) != 0 {
		t.Fatal("no read, no write for kimi", f.lastArgs())
	}
}

// --- renewals (qits-4997) -----------------------------------------------------------------------

// heldLogin is a node where claude reads logged in and qits-egress holds the
// login: a sign-in without renew ends at once here. A file read is a real
// login, as auth login leaves one on the throwaway home.
func heldLogin(t *testing.T) *areaFixture {
	t.Helper()
	f := newArea(t, areaConfig{sync: true, handover: true})
	f.answerFor("run", "read", 0, readOutput(realLogin), "")
	f.answerFor("run", "status", 0, "{\"loggedIn\": true}\n", "")
	return f
}

// untouched: qits-egress got no PUT, no container mounted the credential
// volume, and the throwaway volume is gone.
func (f *areaFixture) untouched(t *testing.T) {
	t.Helper()
	if len(f.door.modes()) != 0 {
		t.Fatal("a PUT was sent:", f.door.modes())
	}
	for _, c := range f.runs() {
		if contains(c, dotClaude+":/claude-home") {
			t.Fatal("the credential volume was mounted:", c)
		}
	}
	for _, p := range f.processes.started {
		if contains(p.argv, dotClaude+":/claude-home") {
			t.Fatal("the login mounted the credential volume:", p.argv)
		}
	}
	if _, left := f.fake.Volumes()[claudeHome]; left {
		t.Fatal("the throwaway volume is left")
	}
	if f.probed() != 0 || f.a.RunningFor("claude") != "" {
		t.Fatal("probed", f.probed(), "running", f.a.RunningFor("claude"))
	}
}

func TestARenewalSignsInAlthoughQitsEgressHoldsALoginAndReplacesIt(t *testing.T) {
	f := heldLogin(t)
	f.renew(s1, "claude")
	eqStrings(t, "sent", []string{progress(s1, "claude", protocol.SignInStarting, "", "", "Starting claude login in "+testImage+"...")}, f.sent())
	if len(f.runs()) != 0 || f.door.gets != 0 {
		t.Fatal("nobody is asked whether claude is logged in:", f.lastArgs(), f.door.gets)
	}
	login := f.processes.last()
	if !contains(login.argv, claudeHome+":/claude-home") || contains(login.argv, dotClaude+":/claude-home") {
		t.Fatal("the login runs on the throwaway home:", login.argv)
	}
	login.print("If the browser didn't open, visit: " + signInURL + "\nPaste code here > ")
	f.code(s1, theCode)
	if len(f.door.modes()) != 0 {
		t.Fatal("nothing is sent before the login succeeded")
	}
	login.exit(0)
	if got := show(f.last()); got != progress(s1, "claude", protocol.SignInSucceeded, signInURL, "", "") {
		t.Fatal(got)
	}
	eqStrings(t, "modes", []string{"replace"}, f.door.modes())
	if _, left := f.fake.Volumes()[claudeHome]; left {
		t.Fatal("the throwaway volume is gone")
	}
	if f.probed() != 1 {
		t.Fatal(f.probed())
	}
	f.logs.none(t, realAccess, realRefresh, theCode, "the-runners-own-bearer")
}

func TestARenewalThatDoesNotSucceedLeavesTheLoginAsItWas(t *testing.T) {
	for name, c := range map[string]struct {
		end  func(f *areaFixture, login *fakeRunning)
		want protocol.SignInState
	}{
		"fails":     {func(_ *areaFixture, l *fakeRunning) { l.exit(1) }, protocol.SignInFailed},
		"cancelled": {func(f *areaFixture, _ *fakeRunning) { f.cancel(s1) }, protocol.SignInCancelled},
		"expires": {func(f *areaFixture, _ *fakeRunning) { f.timers.pending(10 * time.Minute)[0].f() },
			protocol.SignInExpired},
		"cancelled, then the cli exits 0": {func(f *areaFixture, l *fakeRunning) { f.cancel(s1); l.exit(0) },
			protocol.SignInCancelled},
	} {
		t.Run(name, func(t *testing.T) {
			f := heldLogin(t)
			f.renew(s1, "claude")
			if _, made := f.fake.Volumes()[claudeHome]; !made {
				t.Fatal("the throwaway volume is made")
			}
			login := f.processes.last()
			login.print("visit: " + signInURL + "\n")
			c.end(f, login)
			if f.last().State != c.want {
				t.Fatal(show(f.last()))
			}
			f.untouched(t)
		})
	}
}

// The CLI exited 0 and its login is being read off the throwaway home when the
// cancel comes: the login read is not sent.
func TestARenewalCancelledWhileItsLoginIsReadSendsNothing(t *testing.T) {
	f := newArea(t, areaConfig{handover: true})
	f.answerFor("run", "read", 0, readOutput(realLogin), "")
	f.renew(s1, "claude")
	waitFor(t, "the login", func() bool { return f.processes.count() == 1 })
	// The hand-over's own turn is taken, so the login's read waits for it.
	turn := &f.a.probe.HandOver().mu
	turn.Lock()
	f.processes.last().exit(0)
	time.Sleep(50 * time.Millisecond)
	f.cancel(s1)
	turn.Unlock()
	f.a.wg.Wait()
	if !contains(f.lastArgs(), "read") {
		t.Fatal("the login was not read, so the late cancel was not exercised:", f.lastArgs())
	}
	if f.last().State != protocol.SignInCancelled {
		t.Fatal(show(f.last()))
	}
	f.untouched(t)
}

func waitFor(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if is() {
			return
		}
	}
	t.Fatal("never:", what)
}

// With the hand-over off there is no throwaway home: the renewal logs in on
// the credential volume itself, and the runner restores nothing after a failure.
func TestARenewalWithoutTheHandOverLogsInOnTheCredentialVolume(t *testing.T) {
	f := newArea(t, areaConfig{sync: true})
	f.answerFor("run", "status", 0, "{\"loggedIn\": true}\n", "")
	f.renew(s1, "claude")
	if f.processes.count() != 1 || !contains(f.processes.last().argv, dotClaude+":/claude-home") {
		t.Fatal("the login runs, on the credential volume")
	}
	f.processes.last().exit(1)
	if f.last().State != protocol.SignInFailed || len(f.runs()) != 0 || len(f.door.modes()) != 0 {
		t.Fatal(show(f.last()), f.lastArgs(), f.door.modes())
	}
}

func TestARenewalChangesNothingForKimi(t *testing.T) {
	plain, renewed := newArea(t, areaConfig{sync: true, handover: true}), newArea(t, areaConfig{sync: true, handover: true})
	plain.signIn(s1, "kimi")
	renewed.renew(s1, "kimi")
	eqStrings(t, "argv", plain.processes.last().argv, renewed.processes.last().argv)
	plain.processes.last().exit(0)
	renewed.processes.last().exit(0)
	eqStrings(t, "sent", plain.sent(), renewed.sent())
	eqStrings(t, "docker", plain.fake.Joined(), renewed.fake.Joined())
}

// --- refusals ----------------------------------------------------------------------------------

func TestASecondSignInForARunningHarnessFailsNamingTheRunningOneAndTheOtherHarnessMayRun(t *testing.T) {
	f := newArea(t, areaConfig{sync: true})
	f.signIn(s1, "claude")
	f.signIn(s2, "claude")
	if got := show(f.last()); got != progress(s2, "claude", protocol.SignInFailed, "", "",
		"a sign-in for claude is already running ("+s1+")") {
		t.Fatal(got)
	}
	if f.a.RunningFor("claude") != s1 || f.processes.count() != 1 {
		t.Fatal(f.a.RunningFor("claude"))
	}
	f.signIn(s2, "kimi")
	if f.processes.count() != 2 || f.a.RunningFor("kimi") != s2 {
		t.Fatal(f.processes.count())
	}
}

func TestNoProbeImageAnUnknownHarnessAndAMissingExternalVolumeFailBeforeAnythingRuns(t *testing.T) {
	f := newArea(t, areaConfig{sync: true})
	f.a.OnAck(context.Background(), protocol.Ack{})
	f.signIn(s1, "claude")
	if got := show(f.last()); got != progress(s1, "claude", protocol.SignInFailed, "", "", "the host named no probe image") {
		t.Fatal(got)
	}
	f.a.OnAck(context.Background(), protocol.Ack{ProbeImage: protocol.Ptr(testImage)})
	f.signIn(s1, "gemini")
	if f.last().State != protocol.SignInFailed || !strings.HasPrefix(*f.last().Detail, "unknown harness gemini (claude, kimi, agy)") {
		t.Fatal(show(f.last()))
	}

	g := newArea(t, areaConfig{sync: true, external: settings.ExternalVolumes{Credential: "qits_shared_dot_claude"}})
	g.answerFor("volume-inspect", "qits_shared_dot_claude", 1, "", "Error: No such volume")
	g.signIn(s2, "kimi")
	last := g.last()
	if last.State != protocol.SignInFailed || !strings.Contains(*last.Detail, "qits_shared_dot_claude") ||
		!strings.Contains(*last.Detail, "does not exist") {
		t.Fatal(show(last))
	}
	if f.processes.count() != 0 || g.processes.count() != 0 {
		t.Fatal("nothing ran")
	}
	if _, made := g.fake.Volumes()["qits_shared_dot_claude"]; made {
		t.Fatal("never created")
	}
}

// --- cancel and expiry -------------------------------------------------------------------------

func TestACancelKillsTheLoginRemovesItsContainerAndFreesTheHarness(t *testing.T) {
	f := newArea(t, areaConfig{sync: true})
	f.signIn(s1, "kimi")
	login := f.processes.last()
	before := f.removalsOf(kimiBox)
	f.cancel(s1)
	if got := show(f.last()); got != progress(s1, "kimi", protocol.SignInCancelled, "", "", "") {
		t.Fatal(got)
	}
	if !login.killed || f.removalsOf(kimiBox) != before+1 {
		t.Fatal("killed, and docker rm -f of its container")
	}
	frames := len(f.sent())
	login.exit(0)
	if len(f.sent()) != frames || f.probed() != 0 {
		t.Fatal("nothing follows a terminal state")
	}
	f.cancel(s1)
	if len(f.sent()) != frames {
		t.Fatal("a second cancel is nobody's")
	}
	f.signIn(s2, "kimi")
	if got := show(f.last()); got != progress(s2, "kimi", protocol.SignInStarting, "", "", "Starting kimi login in "+testImage+"...") {
		t.Fatal(got)
	}
}

func TestASignInNobodyFinishesExpiresAndIsKilled(t *testing.T) {
	f := newArea(t, areaConfig{sync: true})
	f.signIn(s1, "claude")
	login := f.processes.last()
	login.print("visit: " + signInURL + "\n")
	expiries := f.timers.pending(10 * time.Minute)
	if len(expiries) != 1 {
		t.Fatal("the sign-in's deadline is scheduled, at 10 min:", len(expiries))
	}
	expiries[0].f()
	if f.last().State != protocol.SignInExpired || *f.last().Detail != "nobody finished the sign-in in time" {
		t.Fatal(show(f.last()))
	}
	if !login.killed || f.a.RunningFor("claude") != "" {
		t.Fatal("killed and freed")
	}
	f.code(s1, "too-late")
	if login.written() != "" {
		t.Fatal(login.written())
	}
}

// The runner's EXPIRED frame, with the login never having printed anything
// (url and userCode nil), is byte for byte the golden the golib publishes.
func TestASignInThatExpiresSendsTheGoldenExpiredFrame(t *testing.T) {
	f := newArea(t, areaConfig{sync: true})
	f.signIn(s1, "claude")
	expiries := f.timers.pending(10 * time.Minute)
	if len(expiries) != 1 {
		t.Fatal("the sign-in's deadline is scheduled, at 10 min:", len(expiries))
	}
	expiries[0].f()
	golden, err := goldenframes.Frame("sign-in-progress-expired")
	if err != nil {
		t.Fatal(err)
	}
	got, err := protocol.Encode(f.last())
	if err != nil {
		t.Fatal(err)
	}
	if want := bytes.TrimSuffix(golden, []byte("\n")); !bytes.Equal(got, want) {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestAFinishedSignInCancelsItsDeadline(t *testing.T) {
	f := newArea(t, areaConfig{sync: true})
	f.signIn(s1, "kimi")
	f.processes.last().exit(0)
	if len(f.timers.pending(10*time.Minute)) != 0 {
		t.Fatal("the deadline is cancelled")
	}
}

func TestStopAllCancelsEveryRunningSignInAndRefusesTheNext(t *testing.T) {
	f := newArea(t, areaConfig{sync: true})
	f.signIn(s1, "claude")
	f.signIn(s2, "kimi")
	f.a.StopAll("the target is being decommissioned")
	var terminal []protocol.SignInState
	for _, p := range f.session.progress() {
		if p.State.Terminal() {
			terminal = append(terminal, p.State)
		}
	}
	if fmt.Sprint(terminal) != fmt.Sprint([]protocol.SignInState{protocol.SignInCancelled, protocol.SignInCancelled}) {
		t.Fatal(terminal)
	}
	for _, r := range f.processes.started {
		if !r.killed {
			t.Fatal("every one killed")
		}
	}
	f.signIn("s3", "kimi")
	if got := show(f.last()); got != progress("s3", "kimi", protocol.SignInFailed, "", "", "the target is being decommissioned") {
		t.Fatal(got)
	}
	before := f.timers.scheduled(0)
	f.a.ScheduleProbe(0)
	if f.timers.scheduled(0) != before {
		t.Fatal("no probe after a decommission")
	}
}

func TestALoginThatCannotBeStartedFails(t *testing.T) {
	f := newArea(t, areaConfig{sync: true})
	f.processes.refuse = errors.New(`exec: "docker": executable file not found in $PATH`)
	f.signIn(s1, "kimi")
	last := f.last()
	if last.State != protocol.SignInFailed || *last.Detail != `could not start the kimi login: exec: "docker": executable file not found in $PATH` || last.URL != nil {
		t.Fatal(show(last))
	}
}

// --- off the caller's goroutine ----------------------------------------------------------------

// A sign-in's slow steps (here a docker that takes seconds to answer) run on
// the area's own goroutines: SignIn, Code and Cancel return at once, so the
// signin lane, and every lease lane, goes on.
func TestSignInWorkNeverHoldsTheCaller(t *testing.T) {
	f := newArea(t, areaConfig{})
	f.fake.Hang("image-inspect", 2*time.Second)
	start := time.Now()
	f.signIn(s1, "claude")
	f.code(s1, theCode)
	f.cancel(s1)
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Fatalf("the caller waited %v", took)
	}
	if f.last().State != protocol.SignInCancelled {
		t.Fatal(show(f.last()))
	}
	// a lease's first-run keys are not held up by a sign-in's slow docker either
	f.fake.Unanswer("image-inspect")
	done := make(chan runner.DockerResult, 1)
	go func() { done <- f.a.EnsureFirstRun(context.Background(), nil, testImage) }()
	select {
	case r := <-done:
		if !r.OK() {
			t.Fatal(r)
		}
	case <-time.After(time.Second):
		t.Fatal("EnsureFirstRun waited on the sign-in")
	}
}

// --- the probe's schedule, the login check, the teardown ---------------------------------------

func TestTheProbeSendsLoginStateAndComesBackInFiveMinutesOrAnHour(t *testing.T) {
	f := newArea(t, areaConfig{sync: true})
	f.answerFor("run", KimiCheck, 0, "", "")
	f.answerFor("run", AgyCheck, 0, "", "")
	f.a.ScheduleProbe(0)
	f.timers.pending(0)[0].f()
	if len(f.session.logins()) != 0 {
		t.Fatal("no probe while the session is not live")
	}
	f.session.mu.Lock()
	f.session.connected = true
	f.session.mu.Unlock()
	f.a.ScheduleProbe(0)
	f.timers.pending(0)[0].f()
	logins := f.session.logins()
	if len(logins) != 1 || logins[0].Claude != protocol.LoginAbsent || logins[0].Kimi != protocol.LoginPresent || logins[0].Agy != protocol.LoginPresent {
		t.Fatal(logins)
	}
	if len(f.timers.pending(5*time.Minute)) != 1 {
		t.Fatal("either login not PRESENT: again in 5 min")
	}
	check := f.a.Checks()
	if len(check) != 1 || check[0].Name() != "login" {
		t.Fatal(check)
	}
	r := check[0].Run(context.Background())
	if !r.OK || r.Detail != "claude ABSENT, kimi PRESENT, agy PRESENT on "+dotClaude+" at "+probeChecked ||
		fmt.Sprint(r.Data) != fmt.Sprint(map[string]any{"claude": "ABSENT", "kimi": "PRESENT", "agy": "PRESENT", "checkedAt": probeChecked, "volume": dotClaude}) {
		t.Fatal(r)
	}

	f.answerFor("run", "status", 0, "{\"loggedIn\": true}\n", "")
	f.timers.pending(5 * time.Minute)[0].f()
	if len(f.timers.pending(time.Hour)) != 1 || len(f.timers.pending(5*time.Minute)) != 0 {
		t.Fatal("all PRESENT: again in an hour, and the earlier schedule gone")
	}
}

func TestTheLoginCheckBeforeAnyProbeIsOkAndSaysSo(t *testing.T) {
	r := LoginCheck(nil)
	if !r.OK || r.Detail != "the login has not been probed yet" || len(r.Data) != 5 || r.Data["claude"] != nil || r.Data["agy"] != nil {
		t.Fatal(r)
	}
}

func TestTeardownNamesTheHelpersAndTheSignInContainers(t *testing.T) {
	f := newArea(t, areaConfig{})
	var got []string
	for _, i := range f.a.Teardown() {
		got = append(got, string(i.Kind)+" "+i.Name)
	}
	eqStrings(t, "teardown", []string{"CONTAINER qits-system-runner-first-run-r1", "CONTAINER qits-system-runner-claude-credential-r1",
		"CONTAINER " + claudeBox, "CONTAINER " + kimiBox, "CONTAINER " + agyBox}, got)
}

func TestTheLeasesFindTheFirstRunPortOnTheAreaValue(t *testing.T) {
	f := newArea(t, areaConfig{})
	var s SignIns = f.a
	deps := leases.DepsOf(s)
	if deps.FirstRun == nil {
		t.Fatal("DepsOf found no FirstRun")
	}
	if r := deps.FirstRun.EnsureFirstRun(context.Background(), docker.ContainersDriver(nil), testImage); !r.OK() {
		t.Fatal(r)
	}
	eqStrings(t, "the first-run check", []string{"check"}, f.lastArgs())
}

func TestTheHandOverIsOffWithTheKillSwitchOrWithoutAnEgressURL(t *testing.T) {
	f := newArea(t, areaConfig{handover: false})
	if f.a.probe.HandOver() != nil {
		t.Fatal("off")
	}
	f.logs.any(t, "keeps the claude login on its credential volume: QITS_SYSTEM_RUNNER_CLAUDE_HANDOVER is false")

	l := &logs{}
	a := New(runner.Env{Settings: settings.Settings{URL: "http://localhost:8080", RunnerID: "r1"},
		Runner: settings.Runner{ClaudeHandover: true}, Docker: fakedocker.New().Docker(time.Second), Log: slog.New(l)}, Options{})
	defer a.Stop()
	if a.probe.HandOver() != nil {
		t.Fatal("no egress URL derives")
	}
	l.any(t, "no qits-egress URL derives")
}

// qits-4834: a probe that got no answer is asked again in a minute, not five,
// so qits-system, which holds the last answer only for a while, hears one soon.
func TestAProbeWithNoAnswerComesBackInAMinute(t *testing.T) {
	f := newArea(t, areaConfig{sync: true})
	f.session.mu.Lock()
	f.session.connected = true
	f.session.mu.Unlock()
	f.answerFor("run", KimiCheck, 0, "", "")
	f.answerFor("run", "status", 125, "", "docker: error")
	f.a.ScheduleProbe(0)
	f.timers.pending(0)[0].f()
	logins := f.session.logins()
	if len(logins) != 1 || logins[0].Claude != protocol.LoginUnknown {
		t.Fatal(logins)
	}
	if len(f.timers.pending(time.Minute)) != 1 || len(f.timers.pending(5*time.Minute)) != 0 {
		t.Fatal("no answer: again in a minute")
	}
	f.answerFor("run", "status", 0, "{\"loggedIn\": true}\n", "")
	f.timers.pending(time.Minute)[0].f()
	if len(f.timers.pending(time.Hour)) != 1 {
		t.Fatal("all PRESENT after it: again in an hour")
	}
}

// --- agy ---------------------------------------------------------------------------------------

func TestAgyRelaysItsURLTakesTheCodeOnStdinAndSucceedsThenTheProbe(t *testing.T) {
	f := newArea(t, areaConfig{sync: true})
	f.answerFor("run", AgyCheck, 1, "", "")
	f.signIn(s1, "agy")
	agyStarting := "Starting agy login in " + testImage + "..."
	eqStrings(t, "sent", []string{progress(s1, "agy", protocol.SignInStarting, "", "", agyStarting)}, f.sent())
	eqStrings(t, "argv", []string{"docker", "run", "--rm", "--name", agyBox, "-i", "--user", "1000",
		"--entrypoint", "script", "-v", dotClaude + ":/claude-home", "-e", "HOME=/claude-home",
		"-e", "AGY_CLI_DISABLE_AUTO_UPDATE=true",
		testImage, "-qec", AgySignIn, "/dev/null"}, f.processes.last().argv)
	if f.removalsOf(agyBox) == 0 {
		t.Fatal("a leftover under the harness's name is removed first")
	}

	login := f.processes.last()
	login.print("Authentication required. Please visit the URL to log in:\r\n  " + agyURL[:40])
	eqStrings(t, "relayed startup line but not half url", []string{
		progress(s1, "agy", protocol.SignInStarting, "", "", agyStarting),
		progress(s1, "agy", protocol.SignInStarting, "", "", "Authentication required. Please visit the URL to log in:"),
	}, f.sent())
	login.print(agyURL[40:] + "\r\n\r\nWaiting for authentication (timeout 60s)...\r\nOr, paste the authorization code here and press Enter:\r\n")
	eqStrings(t, "awaiting", []string{
		progress(s1, "agy", protocol.SignInStarting, "", "", agyStarting),
		progress(s1, "agy", protocol.SignInStarting, "", "", "Authentication required. Please visit the URL to log in:"),
		progress(s1, "agy", protocol.SignInAwaitingCode, agyURL, "", ""),
	}, f.sent())

	f.code(s1, theCode)
	if login.written() != theCode+"\n" {
		t.Fatal(login.written())
	}
	login.exit(0)
	if got := show(f.last()); got != progress(s1, "agy", protocol.SignInSucceeded, agyURL, "", "") {
		t.Fatal(got)
	}
	if f.probed() != 1 {
		t.Fatal("the probe runs and sends its loginState")
	}
	if f.a.RunningFor("agy") != "" {
		t.Fatal("freed")
	}
	f.logs.none(t, theCode, agyURL)
}

func TestAnAlreadyLoggedInAgySucceedsAtOnceUnlessRenewed(t *testing.T) {
	f := newArea(t, areaConfig{sync: true})
	f.answerFor("run", AgyCheck, 0, "", "")
	f.signIn(s1, "agy")
	eqStrings(t, "sent", []string{progress(s1, "agy", protocol.SignInSucceeded, "", "", "already signed in")}, f.sent())
	if f.processes.count() != 0 {
		t.Fatal("already signed in: no browser login")
	}
	if f.probed() != 1 {
		t.Fatal("probed")
	}

	f.renew(s2, "agy")
	if f.processes.count() != 1 {
		t.Fatal("renew skips the already-signed-in check")
	}
	if got := show(f.last()); got != progress(s2, "agy", protocol.SignInStarting, "", "", "Starting agy login in "+testImage+"...") {
		t.Fatal(got)
	}
}

func TestSignInReportsPullProgressAndSkipsDockerHelpOnFailure(t *testing.T) {
	f := newArea(t, areaConfig{sync: true})
	f.answerFor("image-inspect", testImage, 1, "", "No such image")
	f.answerFor("run", AgyCheck, 1, "", "")
	f.signIn(s1, "agy")
	eqStrings(t, "pull then start", []string{
		progress(s1, "agy", protocol.SignInStarting, "", "", "Pulling image "+testImage+"..."),
		progress(s1, "agy", protocol.SignInStarting, "", "", "Starting agy login in "+testImage+"..."),
	}, f.sent())
	login := f.processes.last()
	login.print("docker: Error response from daemon: exec: \"agy\": executable file not found in $PATH.\n")
	login.print("Run 'docker run --help' for more information.\n")
	login.exit(127)
	if got := *f.last().Detail; got != `docker: Error response from daemon: exec: "agy": executable file not found in $PATH.` {
		t.Fatalf("want real docker error, got %q", got)
	}
}

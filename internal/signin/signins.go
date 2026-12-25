package signin

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// The harnesses a sign-in can run, in the order their containers are torn down.
const (
	HarnessClaude = "claude"
	HarnessKimi   = "kimi"
	HarnessAgy    = "agy"
)

// Harnesses is every harness, in teardown order.
var Harnesses = []string{HarnessClaude, HarnessKimi, HarnessAgy}

// Timing is the area's clocks. Java: SystemRunnerDomain.Timing's login
// clocks and SignIns.DEADLINE.
type Timing struct {
	// LoginAbsentEvery is the next probe's delay while either login is not PRESENT.
	LoginAbsentEvery time.Duration
	// LoginPresentEvery is the next probe's delay while both are.
	LoginPresentEvery time.Duration
	// LoginUnknownEvery is the next probe's delay after one that got no answer
	// (qits-4834): qits-system holds the last answer only for a while, so the
	// next answer should come soon.
	LoginUnknownEvery time.Duration
	// SignInDeadline is how long a sign-in may wait for its person: the server's own deadline too.
	SignInDeadline time.Duration
	// BearerWait bounds the wait for the runner's bearer.
	BearerWait time.Duration
}

// DefaultTiming is 5 min, 1 h, 10 min, as the Java, and 1 min after a probe with no answer.
func DefaultTiming() Timing {
	return Timing{LoginAbsentEvery: 5 * time.Minute, LoginPresentEvery: time.Hour, LoginUnknownEvery: time.Minute,
		SignInDeadline: 10 * time.Minute, BearerWait: time.Minute}
}

// Registry pulls an image under the runner's registry login: "" on success,
// else docker's words. selfupdate.RegistryLogin is one.
type Registry interface {
	PullImage(ctx context.Context, image string) string
}

// Options is what New takes beyond the environment; every field is optional.
type Options struct {
	// Registry pulls the probe image. Missing: a probe image that is not on the node cannot be pulled.
	Registry Registry
	// Door is qits-egress's credential doors. Missing: HTTPDoor at the egress
	// URL derived from the server's, with the session's bearer.
	Door Door
	// AgyDoor is qits-egress's Antigravity credential doors (qits-5265).
	AgyDoor Door
	// Processes runs a sign-in's login CLI. Missing: Forked.
	Processes Processes
	// Timing is the area's clocks. Zero: DefaultTiming.
	Timing *Timing
	// Work runs a slow step off the caller's goroutine; false when it would not
	// (the area stopped). Missing: a goroutine of the area's own per step.
	Work func(func()) bool
	// After runs f once d passed, answering its cancel. Missing: time.AfterFunc.
	After func(d time.Duration, f func()) (cancel func())
	// Suffix is the helpers' per-call random part (tests).
	Suffix func() string
}

// Area is the sign-in area: the login probe and its schedule, the sign-in
// flows the server drives, the Claude credential hand-over and first run, and
// the "login" health check. Java: the domain's login probe and SignIns.
//
// Every method returns at once: the probe runs on a timer goroutine of its
// own, and a sign-in's slow steps (the pull, the status run, the merge, the
// kill) on goroutines of the area's own, never on a lease lane or the
// session's goroutine. A lease's EnsureFirstRun (leases.FirstRun) is the one
// call made on a lease lane: it holds that lane only for the first-run
// helper's own runs (two docker runs under ProbeDeadline), joining one under
// way for the same image.
type Area struct {
	env       runner.Env
	log       *slog.Logger
	timing    Timing
	docker    *runner.Docker
	names     names.Names
	volumes   *volumes.Volumes
	probe     *Probe
	processes Processes
	registry  Registry
	after     func(time.Duration, func()) func()
	work      func(func()) bool

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu         sync.Mutex
	probeImage string
	acked      bool
	lastLogin  *protocol.LoginState
	nextProbe  func()
	running    map[string]*attempt
	// refusal is why no sign-in or probe runs any more ("" while they do).
	refusal string
	closed  bool
}

// New is the area over env.
func New(env runner.Env, o Options) *Area {
	timing := DefaultTiming()
	if o.Timing != nil {
		timing = *o.Timing
	}
	log := env.Logger(area)
	probeDocker := *env.Docker
	probeDocker.Deadline = ProbeDeadline
	targetID := env.Settings.RunnerID
	v := volumes.New(targetID, env.Runner.Volumes)
	n := names.New(targetID)
	helpers := volumes.NewHelpers(targetID, &probeDocker, log)
	if o.Suffix != nil {
		helpers.Suffix = o.Suffix
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := &Area{env: env, log: log, timing: timing, docker: &probeDocker, names: n, volumes: v,
		processes: o.Processes, registry: o.Registry, after: o.After, ctx: ctx, cancel: cancel,
		running: map[string]*attempt{}}
	if a.processes == nil {
		a.processes = Forked
	}
	if a.after == nil {
		a.after = func(d time.Duration, f func()) func() {
			t := time.AfterFunc(d, f)
			return func() { t.Stop() }
		}
	}
	a.work = o.Work
	if a.work == nil {
		a.work = a.goWork
	}
	var handOver *HandOver
	var agyHandOver *AgyHandOver
	door := o.Door
	agyDoor := o.AgyDoor
	switch {
	case !env.Runner.ClaudeHandover:
		log.Info("system-runner keeps the claude login on its credential volume: " +
			identity.Env("CLAUDE_HANDOVER") + " is false")
	case door == nil && egressBase(env.Settings.URL) == "":
		log.Info("system-runner keeps the claude login on its credential volume: its server URL is not" +
			" https://system.<platform domain>, so no qits-egress URL derives")
	default:
		if door == nil {
			door = HTTPDoor(egressBase(env.Settings.URL), a.bearer)
		}
		handOver = NewHandOver(&probeDocker, helpers, v, n, door, env.Clock, log)
		if agyDoor == nil && egressBase(env.Settings.URL) != "" {
			agyDoor = HTTPAgyDoor(egressBase(env.Settings.URL), a.bearer)
		}
		if agyDoor != nil {
			agyHandOver = NewAgyHandOver(&probeDocker, helpers, v, n, agyDoor, handOver.Guard, env.Clock, log)
		}
	}
	a.probe = NewProbe(&probeDocker, helpers, v, n, handOver, env.Clock, log)
	a.probe.SetAgyHandOver(agyHandOver)
	return a
}

var _ SignIns = (*Area)(nil)

// bearer is the runner's own bearer, for qits-egress's doors: the session's, never logged or kept.
func (a *Area) bearer(ctx context.Context) (string, error) {
	if a.env.Session == nil {
		return "", fmt.Errorf("no session, so no bearer")
	}
	wait := a.timing.BearerWait
	if wait <= 0 {
		wait = time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	return a.env.Session.Bearer(ctx)
}

// goWork runs f on a goroutine of the area's own; false once the area stopped.
func (a *Area) goWork(f func()) bool {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return false
	}
	a.wg.Add(1)
	a.mu.Unlock()
	go func() {
		defer a.wg.Done()
		defer func() {
			if r := recover(); r != nil {
				a.log.Error(fmt.Sprintf("system-runner's sign-in work failed: %v", r))
			}
		}()
		f()
	}()
	return true
}

// pull is the probe image's pull under the registry login.
func (a *Area) pull(ctx context.Context, image string) string {
	if a.registry == nil {
		return "no registry login to pull with"
	}
	return a.registry.PullImage(ctx, image)
}

// --- the Ack and the probe -------------------------------------------------------------------

// OnAck takes the Ack's probe image; the probe that follows hands the Claude credential over.
func (a *Area) OnAck(_ context.Context, ack protocol.Ack) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.probeImage = ""
	if ack.ProbeImage != nil {
		a.probeImage = strings.TrimSpace(*ack.ProbeImage)
	}
	a.acked = true
}

// ScheduleProbe probes the login after d, off the caller's goroutine (a pull can take minutes).
func (a *Area) ScheduleProbe(d time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.nextProbe != nil {
		a.nextProbe()
		a.nextProbe = nil
	}
	if a.closed || a.refusal != "" {
		return
	}
	a.nextProbe = a.after(d, a.probeLogin)
}

// probeLogin probes now, sends loginState, and schedules the next: in
// LoginAbsentEvery while either login is not PRESENT, else in LoginPresentEvery,
// and in LoginUnknownEvery when either probe got no answer.
func (a *Area) probeLogin() {
	if a.env.Session == nil || !a.env.Session.Connected() {
		return
	}
	a.mu.Lock()
	image, live := a.probeImage, a.acked && a.refusal == "" && !a.closed
	if live {
		a.wg.Add(1)
	}
	a.mu.Unlock()
	if !live {
		return
	}
	defer a.wg.Done()
	defer func() {
		if r := recover(); r != nil {
			a.log.Error(fmt.Sprintf("system-runner's login probe failed: %v", r))
		}
	}()
	state := a.probe.Probe(a.ctx, image, a.pull)
	a.mu.Lock()
	a.lastLogin = &state
	a.mu.Unlock()
	if err := a.env.Session.Send(a.ctx, state); err != nil {
		a.log.Debug("system-runner could not send its loginState: " + err.Error())
	}
	next := a.timing.LoginAbsentEvery
	if state.Claude == protocol.LoginPresent && state.Kimi == protocol.LoginPresent && state.Agy == protocol.LoginPresent {
		next = a.timing.LoginPresentEvery
	}
	if (state.Claude == protocol.LoginUnknown || state.Kimi == protocol.LoginUnknown || state.Agy == protocol.LoginUnknown) &&
		a.timing.LoginUnknownEvery > 0 && a.timing.LoginUnknownEvery < next {
		next = a.timing.LoginUnknownEvery
	}
	a.ScheduleProbe(next)
}

// LastLogin is the last probe's answer, nil before one.
func (a *Area) LastLogin() *protocol.LoginState {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastLogin
}

// Checks is "login": the last login probe's result, with no new probe.
// Always ok: it reports, and the server decides; an absent login must never
// hold a target in quarantine.
func (a *Area) Checks() []runner.HealthCheck {
	return []runner.HealthCheck{runner.HealthCheckFunc{CheckName: "login", Fn: func(context.Context) runner.CheckResult {
		return LoginCheck(a.LastLogin())
	}}}
}

// LoginCheck is the "login" check's answer for last (nil before a probe). Java: TargetHealthChecks.login.
func LoginCheck(last *protocol.LoginState) runner.CheckResult {
	if last == nil {
		return runner.CheckResult{OK: true, Detail: "the login has not been probed yet",
			Data: map[string]any{"claude": nil, "kimi": nil, "agy": nil, "checkedAt": nil, "volume": nil}}
	}
	data := map[string]any{"claude": string(presence(last.Claude)), "kimi": string(presence(last.Kimi)),
		"agy": string(presence(last.Agy)), "checkedAt": nil, "volume": nil}
	checkedAt, volume := "null", "null"
	if last.CheckedAt != nil {
		data["checkedAt"], checkedAt = *last.CheckedAt, *last.CheckedAt
	}
	if last.Volume != nil {
		data["volume"], volume = *last.Volume, *last.Volume
	}
	return runner.CheckResult{OK: true, Data: data,
		Detail: "claude " + string(presence(last.Claude)) + ", kimi " + string(presence(last.Kimi)) +
			", agy " + string(presence(last.Agy)) + " on " + volume + " at " + checkedAt}
}

func presence(p protocol.LoginPresence) protocol.LoginPresence {
	if p == "" {
		return protocol.LoginUnknown
	}
	return p
}

// EnsureFirstRun writes claude's first-run keys on the credential volume
// before an agent lease mounts it: the leases area's FirstRun port. The
// driver is the leases'; the helper runs through the area's own docker.
func (a *Area) EnsureFirstRun(ctx context.Context, _ docker.ContainersDriver, image string) runner.DockerResult {
	return a.probe.FirstRun().Ensure(ctx, image)
}

// Teardown is the first-run keys' container, the claude credential's and
// each harness's sign-in container, by the names a Java runner gave them (a
// Go runner's own helpers carry the owner label, which the decommission
// removes by).
func (a *Area) Teardown() []runner.TeardownItem {
	items := []runner.TeardownItem{
		{Kind: runner.TeardownContainer, Name: a.names.FirstRun()},
		{Kind: runner.TeardownContainer, Name: a.names.ClaudeCredential()},
	}
	for _, h := range Harnesses {
		if name, err := a.names.SignIn(h); err == nil {
			items = append(items, runner.TeardownItem{Kind: runner.TeardownContainer, Name: name})
		}
	}
	return items
}

// StopAll ends every running sign-in as CANCELLED (decommission); from now on
// a sign-in is refused with reason and no probe runs.
func (a *Area) StopAll(reason string) {
	a.mu.Lock()
	if a.refusal == "" {
		a.refusal = reason
	}
	if a.nextProbe != nil {
		a.nextProbe()
		a.nextProbe = nil
	}
	a.mu.Unlock()
	a.stopAll(reason)
}

func (a *Area) stopAll(reason string) {
	a.mu.Lock()
	all := make([]*attempt, 0, len(a.running))
	for _, at := range a.running {
		all = append(all, at)
	}
	a.mu.Unlock()
	for _, at := range all {
		at.stop(protocol.SignInCancelled, reason)
	}
}

// Stop ends the area: every sign-in CANCELLED, the probe's schedule off, and
// the work under way given a few seconds before its context ends.
func (a *Area) Stop() {
	a.stopAll("the runner stops")
	a.mu.Lock()
	if a.nextProbe != nil {
		a.nextProbe()
		a.nextProbe = nil
	}
	a.closed = true
	a.mu.Unlock()
	done := make(chan struct{})
	go func() {
		a.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		a.log.Warn("system-runner's sign-in work was still running 5s after it stopped; ending it")
	}
	a.cancel()
}

// --- the sign-ins ----------------------------------------------------------------------------

// SignIn starts a harness sign-in (qits-1593): refused at once when its
// harness is unknown or busy or no probe image is named, else started on the
// area's own goroutine. Java: SignIns.start.
//
//   - Claude Code: claude auth status first, as the probe asks it; already
//     logged in is SUCCEEDED at once, with the first-run keys merged. A frame
//     with renew (qits-4997) skips that question and signs in anyway, to
//     replace a login that is still valid. Else STARTING, then docker run
//     --rm --name <sign-in-claude> -i --user 1000 --entrypoint claude -v <credential>:/claude-home … <image> auth login;
//     the url on its visit: line is AWAITING_CODE, and the signInCode's code
//     goes to its stdin. With the hand-over on, the login mounts a fresh
//     throwaway volume (qits-system-runner-claude-sign-in-home-<id8>) instead;
//     on exit 0 what it wrote goes to qits-egress (PUT …?mode=replace), the
//     credential volume gets the placeholder, and the throwaway volume goes.
//     So a renewal that fails, is cancelled or expires leaves the login
//     qits-egress holds, and the credential volume, as they were. With the
//     hand-over off the login writes into the credential volume itself, and
//     what a failed renewal leaves there is up to claude auth login.
//   - Kimi Code: STARTING, then the same with --entrypoint kimi, -e
//     KIMI_CODE_HOME=/claude-home/.kimi-code and login; its url and user code
//     are AWAITING_BROWSER. It never asks whether it is logged in, so renew
//     changes nothing for it.
//   - Antigravity CLI (agy): checks the OAuth token file first as the probe
//     asks it (unless renew is set; already logged in is SUCCEEDED at once),
//     else STARTING, then docker run --rm --name <sign-in-agy> -i --user 1000
//     --entrypoint agy -v <credential>:/claude-home -e HOME=/claude-home
//     <image> login --no-browser; the Google OAuth url it prints is
//     AWAITING_CODE, and the signInCode's code goes to its stdin.
//
// Exit 0 is SUCCEEDED (after Claude Code's first-run keys are merged), then
// the login probe runs. Any other exit is FAILED with the last line the CLI
// printed. A signInCancel is CANCELLED and the deadline passing EXPIRED;
// either kills the process and removes its container.
//
// One sign-in per harness, and its container name is the harness's (a
// sign-in is no short helper: it is removed by name on its way out). The
// sign-in containers carry no owner label: the housekeeping would take one a
// person still reads the browser for as a stray.
func (a *Area) SignIn(_ context.Context, frame protocol.SignIn) {
	harness := frame.Harness
	if !slices.Contains(Harnesses, harness) {
		a.refuse(frame, "unknown harness "+harness+" ("+strings.Join(Harnesses, ", ")+")")
		return
	}
	a.mu.Lock()
	if a.refusal != "" {
		reason := a.refusal
		a.mu.Unlock()
		a.refuse(frame, reason)
		return
	}
	if busy := a.running[harness]; busy != nil {
		a.mu.Unlock()
		a.refuse(frame, "a sign-in for "+harness+" is already running ("+busy.id+")")
		return
	}
	image := a.probeImage
	if image == "" {
		a.mu.Unlock()
		a.refuse(frame, NoImage)
		return
	}
	at := &attempt{a: a, id: frame.SignInID, harness: harness, image: image, renew: frame.Renew,
		state: protocol.SignInStarting}
	a.running[harness] = at
	a.mu.Unlock()
	renewing := ""
	if at.renew {
		renewing = " (a renewal)"
	}
	a.log.Info(fmt.Sprintf("system-runner starts sign-in %s for %s%s", at.id, harness, renewing))
	cancel := a.after(a.timing.SignInDeadline, func() {
		at.stop(protocol.SignInExpired, "nobody finished the sign-in in time")
	})
	at.mu.Lock()
	at.expiry = cancel
	at.mu.Unlock()
	if !a.work(at.run) {
		at.finish(protocol.SignInFailed, "the runner is shutting down")
	}
}

// Code hands the sign-in it names its code, when that one awaits one. Never logs the code.
func (a *Area) Code(_ context.Context, frame protocol.SignInCode) {
	at := a.find(frame.SignInID)
	if at == nil {
		a.log.Info("system-runner has no sign-in " + frame.SignInID + " for a code")
		return
	}
	at.code(frame.Code)
}

// Cancel makes the sign-in it names CANCELLED, when it still runs.
func (a *Area) Cancel(_ context.Context, frame protocol.SignInCancel) {
	at := a.find(frame.SignInID)
	if at == nil {
		a.log.Debug("system-runner has no sign-in " + frame.SignInID + " to cancel")
		return
	}
	at.stop(protocol.SignInCancelled, "")
}

// RunningFor is the sign-in running for harness, "" when none.
func (a *Area) RunningFor(harness string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if at := a.running[harness]; at != nil {
		return at.id
	}
	return ""
}

func (a *Area) find(id string) *attempt {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, at := range a.running {
		if at.id == id {
			return at
		}
	}
	return nil
}

func (a *Area) forget(at *attempt) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running[at.harness] == at {
		delete(a.running, at.harness)
	}
}

func (a *Area) refuse(frame protocol.SignIn, detail string) {
	a.log.Info(fmt.Sprintf("system-runner refused sign-in %s: %s", frame.SignInID, detail))
	harness := frame.Harness
	a.send(protocol.SignInProgress{SignInID: frame.SignInID, Harness: &harness, State: protocol.SignInFailed, Detail: &detail})
}

func (a *Area) send(p protocol.SignInProgress) {
	if a.env.Session == nil {
		return
	}
	if err := a.env.Session.Send(a.ctx, p); err != nil {
		a.log.Debug("system-runner could not send sign-in progress: " + err.Error())
	}
}

// AgySignIn is the command `script` runs in a terminal of its own: agy -p refuses
// to sign in when its stdin is a pipe, which is what the runner gives it. Without
// echo, so the code a person pastes never lands in the transcript.
const AgySignIn = `stty -echo && exec agy --no-server --output-format text -p "Reply with OK"`

// SignInArgv is docker run --rm --name <sign-in-<harness>> -i --user 1000
// --entrypoint <harness> -v <home>:/claude-home <env> <image> <args>; for agy
// the entrypoint is `script`, which runs AgySignIn.
func (a *Area) SignInArgv(harness, image string) ([]string, error) {
	name, err := a.names.SignIn(harness)
	if err != nil {
		return nil, err
	}
	entrypoint := harness
	if harness == HarnessAgy {
		entrypoint = "script"
	}
	run := docker.HostRunRemovedSpec(image).Name(name).Interactive().User(ProbeUser).Entrypoint(entrypoint).
		Volume(a.home(harness) + ":" + ClaudeHome)
	switch harness {
	case HarnessClaude:
		run.Env("HOME", ClaudeHome).Env("CLAUDE_CONFIG_DIR", ClaudeConfigDir).Args("auth", "login")
	case HarnessAgy:
		// agy --no-server prints the Google OAuth URL for the Code Assist / Antigravity
		// CLI client (1071006060591-...) and writes ~/.gemini/antigravity-cli/antigravity-oauth-token;
		// `agy login --no-browser` uses the unified client (884354919052-...) whose token
		// `agy --no-server` ignores and daily-cloudcode-pa rejects (qits-5265).
		run.Env("HOME", ClaudeHome).Env("AGY_CLI_DISABLE_AUTO_UPDATE", "true").
			Args("-qec", AgySignIn, "/dev/null")
	default:
		run.Env("KIMI_CODE_HOME", KimiHome).Args("login")
	}
	return a.docker.Argv.HostRun(run.Build())
}

// home is the volume a harness's login writes into: for Claude with the
// hand-over on, the throwaway sign-in home (never the credential volume,
// qits-2665), else the credential volume.
func (a *Area) signInHome(harness string) string {
	if harness == HarnessAgy {
		return a.names.AgySignInHome()
	}
	return a.names.ClaudeSignInHome()
}

func (a *Area) home(harness string) string {
	if a.viaEgress(harness) {
		return a.signInHome(harness)
	}
	return a.volumes.Credential()
}

func (a *Area) viaEgress(harness string) bool {
	if harness == HarnessClaude {
		return a.probe.HandOver() != nil
	}
	if harness == HarnessAgy {
		return a.probe.AgyHandOver() != nil
	}
	return false
}

// attempt is one sign-in, from its signIn to its terminal state.
type attempt struct {
	a       *Area
	id      string
	harness string
	image   string
	// renew: sign in even when claude is logged in already.
	renew bool

	mu         sync.Mutex
	state      protocol.SignInState
	lastDetail string
	url        *string
	userCode   *string
	transcript Transcript
	process    Running
	expiry     func()
}

// run prepares, asks claude's status (not for a renewal), then runs the login; on the area's goroutine.
func (at *attempt) run() {
	a := at.a
	ctx := a.ctx
	if cannot := a.probe.PrepareProgress(ctx, at.image, a.pull, func(msg string) {
		at.announceDetail(protocol.SignInStarting, msg)
	}); cannot != "" {
		at.finish(protocol.SignInFailed, cannot)
		return
	}
	if at.harness == HarnessClaude && !at.renew && a.probe.ClaudeState(ctx, at.image, false) == protocol.LoginPresent {
		at.succeed("already signed in")
		return
	}
	if at.harness == HarnessAgy && !at.renew && a.probe.AgyState(ctx, at.image) == protocol.LoginPresent {
		at.succeed("already signed in")
		return
	}
	if !at.announceDetail(protocol.SignInStarting, "Starting "+at.harness+" login in "+at.image+"...") {
		return
	}
	at.removeContainer(ctx)
	if a.viaEgress(at.harness) {
		// A leftover of an earlier sign-in may hold its login: gone before this one writes.
		at.dropHome(ctx)
		home := a.volumes.EnsureNode(ctx, a.docker.Driver, a.signInHome(at.harness), a.docker.Deadline)
		if !home.OK {
			at.finish(protocol.SignInFailed, "no volume for the "+at.harness+" login: "+home.Detail)
			return
		}
	}
	argv, err := a.SignInArgv(at.harness, at.image)
	if err != nil {
		at.finish(protocol.SignInFailed, "could not start the "+at.harness+" login: "+err.Error())
		at.dropHome(ctx)
		return
	}
	at.mu.Lock()
	ended := at.state.Terminal()
	var process Running
	if !ended {
		process, err = a.processes.Start(argv, at.output)
		if err == nil {
			at.process = process
		}
	}
	at.mu.Unlock()
	if ended {
		at.dropHome(ctx)
		return
	}
	if err != nil {
		at.finish(protocol.SignInFailed, "could not start the "+at.harness+" login: "+err.Error())
		at.dropHome(ctx)
		return
	}
	process.OnExit(at.exited)
}

// dropHome removes the throwaway login volume; nothing for a sign-in that has none.
func (at *attempt) dropHome(ctx context.Context) {
	a := at.a
	if !a.viaEgress(at.harness) {
		return
	}
	home := a.signInHome(at.harness)
	gone, err := a.docker.Driver.RemoveVolume(ctx, home, a.docker.Deadline)
	if err != nil {
		gone = docker.OpResult{Detail: err.Error()}
	}
	if !gone.OK && !names.Absent(gone.Detail) {
		a.log.Warn(fmt.Sprintf("system-runner could not remove sign-in %s's login volume %s: %s", at.id, home, gone.Detail))
	}
}

func (at *attempt) removeContainer(ctx context.Context) docker.OpResult {
	a := at.a
	name, err := a.names.SignIn(at.harness)
	if err != nil {
		return docker.OpResult{Detail: err.Error()}
	}
	gone, err := a.docker.Driver.Remove(ctx, name, a.docker.Deadline)
	if err != nil {
		return docker.OpResult{Detail: err.Error()}
	}
	return gone
}

// output is a chunk of the CLI's output: the url (and code) relayed once whole.
func (at *attempt) output(chunk string) {
	var awaiting *protocol.SignInProgress
	at.mu.Lock()
	at.transcript.Append(chunk)
	if at.state == protocol.SignInStarting {
		switch at.harness {
		case HarnessClaude:
			if url, ok := at.transcript.ClaudeURL(); ok {
				at.url = &url
				at.state = protocol.SignInAwaitingCode
				at.lastDetail = ""
				p := at.progress("")
				awaiting = &p
			}
		case HarnessAgy:
			if url, ok := at.transcript.AgyURL(); ok {
				at.url = &url
				at.state = protocol.SignInAwaitingCode
				at.lastDetail = ""
				p := at.progress("")
				awaiting = &p
			}
		default:
			url, okURL := at.transcript.KimiURL()
			code, okCode := at.transcript.KimiUserCode()
			if okURL && okCode {
				at.url, at.userCode = &url, &code
				at.state = protocol.SignInAwaitingBrowser
				at.lastDetail = ""
				p := at.progress("")
				awaiting = &p
			}
		}
		if awaiting == nil {
			if line := at.transcript.LastCompleteLine(); line != "" && line != at.lastDetail {
				at.lastDetail = line
				p := at.progress(line)
				awaiting = &p
			}
		}
	}
	at.mu.Unlock()
	if awaiting != nil {
		if awaiting.State != protocol.SignInStarting {
			at.a.log.Info(fmt.Sprintf("system-runner's sign-in %s for %s is %s", at.id, at.harness, awaiting.State))
		}
		at.a.send(*awaiting)
	}
}

// code writes the person's code to stdin, only while the CLI waits for one. Never logged.
func (at *attempt) code(code string) {
	at.mu.Lock()
	if at.state != protocol.SignInAwaitingCode || at.process == nil {
		state := at.state
		at.mu.Unlock()
		at.a.log.Info(fmt.Sprintf("system-runner ignored a code for sign-in %s: it is %s, not AWAITING_CODE", at.id, state))
		return
	}
	to := at.process
	at.mu.Unlock()
	if err := to.Write(code + "\n"); err != nil {
		at.stop(protocol.SignInFailed, "could not hand the code to the "+at.harness+" login")
		return
	}
	at.a.log.Info("system-runner handed sign-in " + at.id + " its code")
}

// exited: the CLI ended; 0 is a login, anything else a failure in its own words.
func (at *attempt) exited(code int) {
	at.mu.Lock()
	terminal := at.state.Terminal()
	at.mu.Unlock()
	if terminal {
		return
	}
	if code == 0 {
		if !at.a.work(at.loggedIn) {
			at.loggedIn()
		}
		return
	}
	at.mu.Lock()
	last := at.transcript.LastLine()
	at.mu.Unlock()
	if last == "" {
		last = fmt.Sprintf("the %s login exited %d", at.harness, code)
	}
	at.finish(protocol.SignInFailed, last)
	at.dropHome(at.a.ctx)
}

// loggedIn: the CLI logged in. For Claude with the hand-over on, its login
// goes to qits-egress (mode=replace) and the credential volume gets the
// placeholder; a refused PUT fails the sign-in, and one that ended meanwhile
// (cancelled, expired) sends none. The throwaway volume goes either way.
func (at *attempt) loggedIn() {
	a := at.a
	if a.viaEgress(at.harness) {
		if at.ended() {
			at.dropHome(a.ctx)
			return
		}
		var refused string
		if at.harness == HarnessAgy {
			refused = a.probe.AgyHandOver().Replace(a.ctx, at.image, a.signInHome(at.harness), at.ended)
		} else {
			refused = a.probe.HandOver().Replace(a.ctx, at.image, a.signInHome(at.harness), at.ended)
		}
		at.dropHome(a.ctx)
		if refused != "" {
			at.finish(protocol.SignInFailed, refused)
			return
		}
	}
	at.succeed("")
}

// ended: whether the sign-in reached its terminal state.
func (at *attempt) ended() bool {
	at.mu.Lock()
	defer at.mu.Unlock()
	return at.state.Terminal()
}

// succeed is SUCCEEDED, with Claude Code's first-run keys merged first; then the probe.
func (at *attempt) succeed(detail string) {
	a := at.a
	if at.harness == HarnessClaude {
		if keys := a.probe.FirstRun().Ensure(a.ctx, at.image); !keys.OK() {
			a.log.Warn(fmt.Sprintf("system-runner's sign-in %s could not write claude's first-run keys (exit %d): %s",
				at.id, keys.ExitCode, names.Brief(keys.Detail())))
		}
	}
	if at.finish(protocol.SignInSucceeded, detail) {
		a.ScheduleProbe(0)
	}
}

// stop is CANCELLED, EXPIRED or FAILED from outside: the process killed and its container gone.
func (at *attempt) stop(terminal protocol.SignInState, detail string) {
	at.mu.Lock()
	if at.state.Terminal() {
		at.mu.Unlock()
		return
	}
	killed := at.process
	at.mu.Unlock()
	if !at.finish(terminal, detail) {
		return
	}
	kill := func() {
		if killed != nil {
			killed.Kill()
		}
		// The area's context may have ended (Stop): the removal still runs, under its own deadline.
		ctx, cancel := context.WithTimeout(context.Background(), at.a.docker.Deadline+time.Second)
		defer cancel()
		if gone := at.removeContainer(ctx); !gone.OK && !names.Absent(gone.Detail) {
			at.a.log.Warn(fmt.Sprintf("system-runner could not remove sign-in %s's container: %s", at.id, gone.Detail))
		}
		at.dropHome(ctx)
	}
	if !at.a.work(kill) {
		kill()
	}
}

// announceDetail sends a non-terminal state update with an optional progress detail;
// false when the sign-in already ended.
func (at *attempt) announceDetail(next protocol.SignInState, detail string) bool {
	at.mu.Lock()
	if at.state.Terminal() {
		at.mu.Unlock()
		return false
	}
	at.state = next
	at.lastDetail = detail
	p := at.progress(detail)
	at.mu.Unlock()
	at.a.send(p)
	return true
}

// finish sends the terminal state once; false when another one came first.
func (at *attempt) finish(terminal protocol.SignInState, detail string) bool {
	at.mu.Lock()
	if at.state.Terminal() {
		at.mu.Unlock()
		return false
	}
	at.state = terminal
	p := at.progress(detail)
	expiry := at.expiry
	at.mu.Unlock()
	if expiry != nil {
		expiry()
	}
	at.a.forget(at)
	suffix := ""
	if detail != "" {
		suffix = ": " + detail
	}
	at.a.log.Info(fmt.Sprintf("system-runner's sign-in %s for %s is %s%s", at.id, at.harness, terminal, suffix))
	at.a.send(p)
	return true
}

func (at *attempt) progress(detail string) protocol.SignInProgress {
	harness := at.harness
	p := protocol.SignInProgress{SignInID: at.id, Harness: &harness, State: at.state, URL: at.url, UserCode: at.userCode}
	if detail != "" {
		p.Detail = &detail
	}
	return p
}

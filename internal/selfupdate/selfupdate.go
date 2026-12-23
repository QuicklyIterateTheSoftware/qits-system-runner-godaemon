// Package selfupdate is the runner's own lifecycle on its node: the rollover to
// a new version, the orderly exit, the predecessor sweep and the
// decommission (with its helper container).
//
// Java classes this area ports (runner-toolkit): SelfUpdate (selfupdate.go),
// SelfSpec (selfspec.go), SelfContainer (housekeeping's DetectSelf/SelfFrom,
// reused; Same here), LifecycleArgv (argv.go), SuccessorNetworking (the value
// type is runner.SuccessorNetworking; edge computes it), Decommission
// (decommission.go), DecommissionHelper and RunnerLauncher.decommissionHelper
// (helper.go), RegistryLogin for the successor's pull (registry.go),
// InstallScript's container contract (installscript_test.go), NodeLifecycle
// (wiring.lifecycle composes this and housekeeping).
package selfupdate

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/housekeeping"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// SelfUpdate is the area's interface. The session calls it; see
// session.Lifecycle, which wiring.lifecycle builds from this and housekeeping.
type SelfUpdate interface {
	// Upgrade takes the host's pin. Another version starts the rollover: pull
	// while still serving (sha256 nil when the server sent ""), then say
	// UpgradeReady and drain intake, wait for Quiescent, start the successor,
	// watch for its Retire; it replaces a
	// rollover to a third version that has no successor yet. Its own version
	// calls a rollover without a successor off and serves intake again. Never
	// blocks: the docker work runs on the Updater's own goroutine.
	Upgrade(ctx context.Context, u protocol.Upgrade, intake runner.Intake)
	// Retire reports whether a SUPERSEDED Retire ends this process: true with no
	// upgrade asked for or with a successor running, false while an upgrade has
	// no successor yet.
	Retire(ctx context.Context, r protocol.Retire) bool
	// Leave takes this container's restart policy away before the exit.
	Leave(ctx context.Context)
	// Poke re-checks a rollover waiting for quiescence.
	Poke()
	// RemovePredecessors removes this runner's containers of other versions,
	// once per process, after the first Ack.
	RemovePredecessors(ctx context.Context)
	// Halt stops the rollover watch.
	Halt()
	// Decommission starts the helper container that removes everything under
	// the owner label, then teardown in order, then the state volume.
	Decommission(ctx context.Context, teardown []runner.TeardownItem)
}

// Helper is the decommission helper's mode (QITS_SYSTEM_RUNNER_DECOMMISSION=<id>):
// the process is the helper, not a runner. It reads DOCKER_BINARY,
// DECOMMISSION_VOLUME and DECOMMISSION_TEARDOWN from env, writes plain lines
// prefixed "qits-system-runner decommission: " to out (its docker logs are the
// whole record), and returns the exit code (1 on failure).
type Helper func(ctx context.Context, env settings.Env, runnerID string, out io.Writer) int

// Timing is the rollover's clocks. Java: SelfUpdate.Settings.
type Timing struct {
	FirstRetry time.Duration
	MaxRetry   time.Duration
	// Successor is how long a started successor has to take over (ROLLOVER_TIMEOUT).
	Successor time.Duration
	// PredecessorWait is how long a running predecessor has to exit on its own Retire.
	PredecessorWait time.Duration
	// Poll is how often quiescence and a container's state are asked again.
	Poll time.Duration
}

// DefaultTiming is production's: 30 s doubling to 10 min, the watch as
// configured, a minute for a predecessor to leave, a look every second. New
// gives a predecessor longer when its grace is (PredecessorWaitFor).
func DefaultTiming(successor time.Duration) Timing {
	return Timing{FirstRetry: 30 * time.Second, MaxRetry: 10 * time.Minute, Successor: successor,
		PredecessorWait: time.Minute, Poll: time.Second}
}

// PredecessorWaitFor is how long a successor waits for its predecessor to
// exit on its own before docker rm -f (qits-4294 second review, N5): longer
// than the predecessor's grace, which lets the work of its lease, work volume
// and purge lanes finish for one docker deadline (dockerTimeout), and then
// gives its closing and its log shipping 10 s each (wiring.Run). The Java's
// minute cut that work on a slow docker, and a replacement cut between its
// stop and its removal is what the replacement marks are for. A minute at
// least; dockerTimeout 0 is the runner's 2 minutes.
func PredecessorWaitFor(dockerTimeout time.Duration) time.Duration {
	if dockerTimeout <= 0 {
		dockerTimeout = 2 * time.Minute
	}
	return max(time.Minute, dockerTimeout+30*time.Second)
}

// Option changes what New builds.
type Option func(*Updater)

// WithSelf names this process's container ("" is not in one) instead of detecting it.
func WithSelf(id string) Option { return func(u *Updater) { u.self = id; u.selfSet = true } }

// WithTiming replaces DefaultTiming (tests).
func WithTiming(t Timing) Option { return func(u *Updater) { u.timing = t } }

// WithClient replaces the client pair read from client.json (tests).
func WithClient(c ClientPair) Option { return func(u *Updater) { u.client = c } }

// WithSender replaces env.Session as where UpgradeReady goes (tests).
func WithSender(s runner.Sender) Option { return func(u *Updater) { u.sender = s } }

// Updater is the self-update: a runner is a container, and becoming another
// version is starting another container and getting out of its way. Docker's
// restart policy supervises. Java: the toolkit's SelfUpdate and Decommission.leave.
//
//	Upgrade{version, image, sha256} -> pull under a throwaway login, check the digest, still serving
//	the pull worked                 -> UpgradeReady{version} to the host, then intake drains
//	Upgrade{its own version}        -> a rollover with no successor yet is called off; intake serves
//	the domain is quiescent         -> docker run the successor: own parameters, new image/name/label
//	Retire within the watch         -> Leave (docker update --restart=no self), exit 0
//	no Retire within the watch      -> docker rm -f the successor, stay draining, retry later
//
// and, in the successor, after its first Ack: the predecessors go, then their images.
//
// All docker work of the rollover runs on one goroutine of its own, in order;
// retries back off from 30 s to every ten minutes. There is one rollover at a
// time and one retry chain: every new target, and every call-off, moves the
// generation, stops the pending timers, and a job of an older generation that
// is already due does nothing.
type Updater struct {
	env        runner.Env
	docker     *runner.Docker
	runnerID   string
	self       string
	selfSet    bool
	timing     Timing
	client     ClientPair
	login      *RegistryLogin
	quiescent  func() bool
	networking func(context.Context) runner.SuccessorNetworking
	images     *housekeeping.RunnerImages
	sender     runner.Sender // UpgradeReady's way to the host: env.Session
	log        *slog.Logger
	swept      atomic.Bool
	work       *worker

	mu         sync.Mutex
	ctx        context.Context
	target     *protocol.Upgrade
	pulled     bool
	successor  string
	watch      *time.Timer
	recheckDue bool
	failures   int
	// gen is the rollover's generation; every timer and attempt carries the one it was for.
	gen     uint64
	retryT  *time.Timer // the retry chain's next attempt, nil for none
	recheck *time.Timer // the next look at quiescence, nil for none
	// intake is the session's, handed in by the target's Upgrade; drained when
	// this rollover has closed it, so a call-off knows to open it again.
	intake  runner.Intake
	drained bool
}

var _ SelfUpdate = (*Updater)(nil)

// New is the self-update for env: quiescent is the domain's
// (Dispatcher.Quiescent), networking the successor's resolvers and networks
// (Dispatcher.SuccessorNetworking, from edge), asked afresh at each rollover.
func New(env runner.Env, quiescent func() bool, networking func(context.Context) runner.SuccessorNetworking,
	opts ...Option) *Updater {
	u := &Updater{env: env, docker: env.Docker, runnerID: env.Settings.RunnerID,
		timing: DefaultTiming(env.Settings.RolloverTimeout), quiescent: quiescent, networking: networking,
		log: env.Logger(area)}
	u.timing.PredecessorWait = PredecessorWaitFor(env.Settings.DockerTimeout)
	for _, o := range opts {
		o(u)
	}
	if !u.selfSet {
		u.self = housekeeping.DetectSelf()
	}
	if u.client == nil {
		u.client = StateClient(env.Settings.StateDir)
	}
	if u.sender == nil && env.Session != nil {
		u.sender = env.Session
	}
	u.login = NewRegistryLogin(u.docker, u.client, u.log)
	u.images = housekeeping.NewRunnerImages(u.docker, u.self, u.log)
	u.work = newWorker(u.log)
	return u
}

// Self is this process's container id, "" when it is not in one.
func (u *Updater) Self() string { return u.self }

func str(p *string) string {
	if p == nil {
		return "null"
	}
	return *p
}

// Upgrade asks for u.Version. A repeat of the version under way (the host
// sends one on every reconnect) changes nothing; another version replaces a
// rollover with no successor yet; its own version calls one off.
func (u *Updater) Upgrade(ctx context.Context, up protocol.Upgrade, intake runner.Intake) {
	who := identity.LogName
	if !u.env.Settings.SelfUpdate {
		u.log.Info(fmt.Sprintf("%s ignored an upgrade to %s: it is deployer-managed (%s=false), and its deployer, not the runner, replaces it",
			who, str(up.Version), identity.Env(settings.SelfUpdate)))
		return
	}
	var err error
	switch {
	case up.Version == nil:
		err = refused("invalid runner version: 'null'")
	case up.Image == nil:
		err = refused("invalid image: 'null'")
	default:
		if _, err = RequireVersion(*up.Version); err == nil {
			_, err = RequireImage(*up.Image)
		}
	}
	if err != nil {
		u.log.Warn(fmt.Sprintf("%s cannot act on an Upgrade: %s; it stays draining", who, err))
		if intake != nil {
			intake.Drain()
		}
		return
	}
	if up.SHA256 != nil && strings.TrimSpace(*up.SHA256) == "" {
		up.SHA256 = nil // qits-system sends "": blank is no digest
	}
	version := *up.Version
	if version == u.env.Version {
		u.callOff()
		return
	}
	u.mu.Lock()
	if u.target != nil && *u.target.Version == version {
		// The host sends it again on every reconnect: an UpgradeReady the old
		// socket lost is said again on this one.
		again, gen := u.pulled && u.drained && u.successor == "", u.gen
		u.mu.Unlock()
		if again {
			u.work.execute(func() { u.ready(gen) })
		}
		return
	}
	if u.successor != "" {
		name := u.successor
		u.mu.Unlock()
		u.log.Info(fmt.Sprintf("%s ignored an upgrade to %s: its successor %s is taking over", who, version, name))
		return
	}
	replaced := u.target
	u.stopTimers()
	u.gen++
	target := up
	u.target = &target
	// The session's ctx ends with its socket; the rollover outlives a reconnect
	// (Java pokes it on a close). Every docker call is under its own deadline.
	u.ctx = context.WithoutCancel(ctx)
	u.pulled = false
	u.failures = 0
	if intake != nil {
		u.intake = intake
	}
	u.mu.Unlock()
	if replaced != nil {
		u.log.Info(fmt.Sprintf("%s's rollover to %s is replaced by one to %s", who, *replaced.Version, version))
	}
	u.log.Info(fmt.Sprintf("%s upgrade to %s requested; pulling it while it still serves", who, version))
	// Intake closes only once the pull worked: ready, from attempt.
	if u.self == "" {
		u.log.Warn(fmt.Sprintf("%s is not running in a docker container, so it cannot start a successor; it pulls nothing and serves until it is replaced by hand", who))
		return
	}
	u.Poke()
}

// Poke: something that could let the rollover proceed happened.
func (u *Updater) Poke() { u.work.execute(func() { u.attempt(u.generation()) }) }

func (u *Updater) generation() uint64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.gen
}

// ready is the pull of generation gen done: UpgradeReady to the host (which
// stops giving this runner work), then intake drains. A rollover replaced or
// called off since says nothing. A lost frame is said again on the host's
// next Upgrade of the same version (it sends one on every reconnect).
func (u *Updater) ready(gen uint64) {
	u.mu.Lock()
	if gen != u.gen || u.target == nil {
		u.mu.Unlock()
		return
	}
	version, ctx := *u.target.Version, u.ctx
	u.mu.Unlock()
	if u.sender != nil {
		sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := u.sender.Send(sendCtx, protocol.UpgradeReady{Version: protocol.Ptr(version)})
		cancel()
		if err != nil {
			u.log.Warn(fmt.Sprintf("%s could not tell the host it is ready to roll over to %s: %s; it says so again on the next Upgrade",
				identity.LogName, version, err))
		}
	}
	if u.drain(gen) {
		u.log.Info(fmt.Sprintf("%s is ready to roll over to %s; draining", identity.LogName, version))
	}
}

// drain closes the session's intake for the rollover of generation gen, once.
// Under u.mu, so a call-off cannot serve between the check and the drain.
// False when the rollover is no longer gen's.
func (u *Updater) drain(gen uint64) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if gen != u.gen || u.target == nil {
		return false
	}
	if u.intake != nil {
		u.intake.Drain()
		u.drained = true
	}
	return true
}

// callOff is the pin back at this runner's own version: a rollover with no
// successor yet stops (its timers, its target) and intake serves again; one
// whose successor is starting goes on, as it is too late to stop.
func (u *Updater) callOff() {
	who, own := identity.LogName, u.env.Version
	u.mu.Lock()
	if u.target == nil {
		u.mu.Unlock()
		u.log.Info(fmt.Sprintf("%s was asked to upgrade to %s, which it already is", who, own))
		return
	}
	pending := *u.target.Version
	if u.successor != "" {
		name := u.successor
		u.mu.Unlock()
		u.log.Warn(fmt.Sprintf("%s's pin is back at %s, but it is too late to call off the rollover to %s: its successor %s is taking over",
			who, own, pending, name))
		return
	}
	u.stopTimers()
	u.gen++
	u.target = nil
	u.pulled = false
	u.failures = 0
	if u.drained && u.intake != nil {
		u.intake.Serve()
	}
	u.drained = false
	u.mu.Unlock()
	u.log.Info(fmt.Sprintf("%s: the rollover to %s was called off: the pin is back at %s; it takes work again", who, pending, own))
}

// stopTimers drops the pending retry and quiescence look. Under u.mu.
func (u *Updater) stopTimers() {
	u.work.cancel(u.retryT)
	u.work.cancel(u.recheck)
	u.retryT, u.recheck, u.recheckDue = nil, nil, false
}

// Retire reports whether this process should leave now: yes when no upgrade
// was ever asked for (an operator's retirement) or when its successor runs;
// no while an upgrade has no successor alive.
func (u *Updater) Retire(_ context.Context, r protocol.Retire) bool {
	who := identity.LogName
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.target == nil {
		u.log.Info(fmt.Sprintf("%s retired by the host (%s)", who, str(r.Reason)))
		return true
	}
	if u.successor != "" {
		if u.watch != nil {
			u.watch.Stop()
			u.watch = nil
		}
		u.log.Info(fmt.Sprintf("%s retired by the host (%s); %s has taken over", who, str(r.Reason), u.successor))
		return true
	}
	u.log.Warn(fmt.Sprintf("%s ignored a Retire (%s): its upgrade to %s has no successor running",
		who, str(r.Reason), *u.target.Version))
	return false
}

// Leave takes this container's restart policy away, so the exit that follows
// is its last. A failure is logged and the exit goes ahead.
func (u *Updater) Leave(ctx context.Context) {
	if u.self == "" {
		return
	}
	ctx = context.WithoutCancel(ctx) // the session's: it may be closing as this runs
	argv, err := NoRestart(u.docker.Argv, u.self)
	if err != nil {
		u.log.Warn(fmt.Sprintf("%s could not take its own restart policy away: %s", identity.LogName, err))
		return
	}
	if r := u.docker.Run(ctx, argv); !r.OK() {
		u.log.Warn(fmt.Sprintf("%s could not take its own restart policy away: %s", identity.LogName, r.Detail()))
	}
}

// RemovePredecessors removes, once per process, this runner's containers of
// any other version; a running one is given PredecessorWait to exit on its
// own Retire first. Never this process's own container (its version, its
// id). Then each removed predecessor's image, best-effort.
func (u *Updater) RemovePredecessors(ctx context.Context) {
	if !u.swept.CompareAndSwap(false, true) {
		return
	}
	// The session's ctx: a socket that drops must not cut the once-per-process sweep short.
	ctx = context.WithoutCancel(ctx)
	who := identity.LogName
	argv, err := PsProcess(u.docker.Argv, u.runnerID)
	if err != nil {
		u.log.Warn(fmt.Sprintf("%s could not list its predecessors: %s", who, err))
		return
	}
	listed := u.docker.Run(ctx, argv)
	if !listed.OK() {
		u.log.Warn(fmt.Sprintf("%s could not list its predecessors: %s", who, listed.Detail()))
		return
	}
	var images []string
	seen := map[string]bool{}
	for _, line := range strings.Split(listed.Stdout, "\n") {
		fields := strings.Split(strings.TrimSpace(line), "|")
		if len(fields) < 3 || strings.TrimSpace(fields[0]) == "" {
			continue
		}
		id := strings.TrimSpace(fields[0])
		version := strings.TrimSpace(fields[1])
		state := strings.TrimSpace(fields[2])
		if version == u.env.Version || Same(u.self, id) {
			continue
		}
		rm, err := Rm(u.docker.Argv, id)
		if err != nil {
			u.log.Warn(fmt.Sprintf("%s ignored a line docker ps answered: %s", who, err))
			continue
		}
		if state == "running" || state == "restarting" {
			state = awaitExit(ctx, u.docker, id, u.timing.PredecessorWait, u.timing.Poll, u.log)
		}
		if gone := u.docker.Run(ctx, rm); gone.OK() {
			u.log.Info(fmt.Sprintf("%s removed its predecessor %s (%s, %s)", who, id, version, state))
			if len(fields) > 3 {
				if image := strings.TrimSpace(fields[3]); image != "" && !seen[image] {
					seen[image] = true
					images = append(images, image)
				}
			}
		} else {
			u.log.Warn(fmt.Sprintf("%s could not remove its predecessor %s: %s", who, id, gone.Detail()))
		}
	}
	for _, image := range images {
		u.images.Remove(ctx, image, "its predecessor's image")
	}
}

// Halt stops the rollover: no attempt, retry or watch starts after this, and
// an attempt in flight starts no successor. Never an interrupt: the docker
// call in flight finishes under its deadline.
func (u *Updater) Halt() {
	u.work.shutdown()
	u.mu.Lock()
	if u.watch != nil {
		u.watch.Stop()
		u.watch = nil
	}
	u.mu.Unlock()
}

// AwaitHalted waits up to d for the attempt in flight after Halt; true when done.
func (u *Updater) AwaitHalted(d time.Duration) bool { return u.work.await(d) }

// Successor is the successor being watched, "" for none.
func (u *Updater) Successor() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.successor
}

// Same reports whether candidate (as docker ps prints it, 12 hex) is the
// container self names (12 to 64 hex): either may be a prefix of the other.
// Java: SelfContainer.same.
func Same(self, candidate string) bool {
	if self == "" || candidate == "" {
		return false
	}
	return strings.HasPrefix(self, candidate) || strings.HasPrefix(candidate, self)
}

// awaitExit waits up to wait for a runner container to stop running, polling
// its state; the last state seen ("gone" when docker no longer knows it).
// Shared with the decommission helper.
func awaitExit(ctx context.Context, d *runner.Docker, id string, wait, poll time.Duration, log *slog.Logger) string {
	deadline := time.Now().Add(wait)
	state := "running"
	argv, err := State(d.Argv, id)
	if err != nil {
		return state
	}
	for time.Now().Before(deadline) {
		answered := d.Run(ctx, argv)
		state = "gone"
		if answered.OK() {
			state = strings.TrimSpace(answered.Stdout)
		}
		if state != "running" && state != "restarting" {
			return state
		}
		select {
		case <-ctx.Done():
			return state
		case <-time.After(poll):
		}
	}
	if log != nil {
		log.Warn(fmt.Sprintf("%s container %s is still %s after %ds; removing it anyway",
			identity.LogName, id, state, int64(wait/time.Second)))
	}
	return state
}

// attempt moves the rollover of generation gen on; one of an older generation
// (replaced or called off since) does nothing.
func (u *Updater) attempt(gen uint64) {
	u.mu.Lock()
	if gen != u.gen || u.target == nil || u.successor != "" || u.self == "" {
		u.mu.Unlock()
		return
	}
	up, pulled, ctx := u.target, u.pulled, u.ctx
	u.mu.Unlock()
	who := identity.LogName
	if !pulled {
		if failure := u.pull(ctx, *up); failure != "" {
			u.retry(gen, up, failure)
			return
		}
		u.mu.Lock()
		current := gen == u.gen
		if current {
			u.pulled = true
		}
		u.mu.Unlock()
		if !current {
			return // replaced or called off while the pull ran
		}
		u.log.Info(fmt.Sprintf("%s pulled %s", who, *up.Image))
		u.ready(gen)
	}
	if u.work.stopped() {
		return // halted, or the process is ending, while the pull ran
	}
	if !u.isQuiescent() {
		u.log.Debug(fmt.Sprintf("%s waits for its domain to be quiescent before starting %s", who, *up.Version))
		u.schedule(gen)
		return
	}
	if failure := u.startSuccessor(ctx, gen, *up); failure != "" {
		u.retry(gen, up, failure)
	}
}

func (u *Updater) isQuiescent() (q bool) {
	defer func() {
		if p := recover(); p != nil {
			u.log.Warn(fmt.Sprintf("%s's domain could not say whether it is quiescent: %v", identity.LogName, p))
			q = false
		}
	}()
	if u.quiescent == nil {
		return true
	}
	return u.quiescent()
}

func (u *Updater) schedule(gen uint64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if gen != u.gen || u.recheckDue {
		return
	}
	var t *time.Timer
	t = u.work.after(u.timing.Poll, func() {
		u.mu.Lock()
		if u.recheck == t {
			u.recheck, u.recheckDue = nil, false
		}
		u.mu.Unlock()
		u.attempt(gen)
	})
	if t != nil {
		u.recheck, u.recheckDue = t, true
	}
}

// retry backs the rollover of generation gen off. The one retry chain: a
// pending retry is replaced, never joined.
func (u *Updater) retry(gen uint64, up *protocol.Upgrade, why string) {
	u.mu.Lock()
	if gen != u.gen || u.target != up {
		u.mu.Unlock()
		return
	}
	u.failures++
	doubled := u.timing.FirstRetry << min(u.failures-1, 20)
	delay := min(u.timing.MaxRetry, max(time.Millisecond, doubled))
	still := "serving"
	if u.drained || u.pulled { // pulled: UpgradeReady is said, the host drains it
		still = "draining"
	}
	u.work.cancel(u.retryT)
	var t *time.Timer
	t = u.work.after(delay, func() {
		u.mu.Lock()
		if u.retryT == t {
			u.retryT = nil
		}
		u.mu.Unlock()
		u.attempt(gen)
	})
	u.retryT = t
	u.mu.Unlock()
	u.log.Warn(fmt.Sprintf("%s could not roll over to %s: %s; still %s, retrying in %ds",
		identity.LogName, *up.Version, why, still, max(1, int64(delay/time.Second))))
}

// pull pulls the image under the runner's own login and checks its digest when the host sent one.
func (u *Updater) pull(ctx context.Context, up protocol.Upgrade) string {
	if failure := u.login.Pull(ctx, *up.Image); failure != "" {
		return failure
	}
	return u.verifyDigest(ctx, up)
}

func (u *Updater) verifyDigest(ctx context.Context, up protocol.Upgrade) string {
	if up.SHA256 == nil || strings.TrimSpace(*up.SHA256) == "" {
		return ""
	}
	expected := strings.ToLower(strings.TrimSpace(*up.SHA256))
	if !strings.HasPrefix(expected, "sha256:") {
		expected = "sha256:" + expected
	}
	argv, err := RepoDigests(u.docker.Argv, *up.Image)
	if err != nil {
		return err.Error()
	}
	digests := u.docker.Run(ctx, argv)
	if !digests.OK() {
		return "could not read the pulled image's digest: " + digests.Detail()
	}
	var known []any
	if err := json.Unmarshal([]byte(strings.TrimSpace(digests.Stdout)), &known); err != nil {
		return "docker answered no digest list for " + *up.Image
	}
	for _, d := range known {
		if s, ok := d.(string); ok && strings.HasSuffix(s, "@"+expected) {
			return ""
		}
	}
	encoded, _ := json.Marshal(known)
	return "the pulled image is not " + expected + " (docker knows it as " + string(encoded) + ")"
}

func (u *Updater) startSuccessor(ctx context.Context, gen uint64, up protocol.Upgrade) string {
	who := identity.LogName
	inspectArgv, err := InspectSelf(u.docker.Argv, u.self)
	if err != nil {
		return "could not inspect its own container: " + err.Error()
	}
	inspected := u.docker.Run(ctx, inspectArgv)
	if !inspected.OK() || inspected.StdoutTruncated {
		return "could not inspect its own container: " + inspected.Detail()
	}
	version, image := *up.Version, *up.Image
	name, err := ContainerName(u.runnerID, version)
	if err != nil {
		return "could not derive its successor's parameters: " + err.Error()
	}
	placement := u.successorNetworking(ctx)
	created := len(placement.Networks) > 0
	argv, failure := u.successorArgv(ctx, inspected.Stdout, up, placement)
	if failure != "" {
		return failure
	}
	if u.work.stopped() {
		return ""
	}
	u.mu.Lock()
	if gen != u.gen {
		u.mu.Unlock()
		return "" // replaced or called off while its parameters were derived
	}
	// Recorded before the run, not after: the successor can say Hello, and the
	// host send this process Retire, before docker run -d has even returned.
	u.successor = name
	u.mu.Unlock()
	// A leftover under the name (an earlier attempt docker created and could
	// not start) is this runner's by the naming contract.
	if rm, err := Rm(u.docker.Argv, name); err == nil {
		u.docker.Run(ctx, rm)
	}
	started := u.docker.Run(ctx, argv)
	if !started.OK() {
		u.clearSuccessor()
		verb := "run"
		if created {
			verb = "create"
		}
		return "docker " + verb + " of its successor failed: " + started.Detail()
	}
	if created {
		if notStarted := u.joinAndStart(ctx, started.Stdout, placement.Networks); notStarted != "" {
			// It never ran: removed, so no restart policy brings it up behind this runner's back.
			if rm, err := Rm(u.docker.Argv, name); err == nil {
				u.docker.Run(ctx, rm)
			}
			u.clearSuccessor()
			return notStarted
		}
	}
	u.mu.Lock()
	if u.successor != "" && u.watch == nil {
		u.watch = u.work.after(u.timing.Successor, u.timedOut)
	}
	u.mu.Unlock()
	joined := ""
	if created {
		joined = ", joined to [" + strings.Join(placement.Networks, ", ") + "]"
	}
	u.log.Info(fmt.Sprintf("%s started its successor %s on %s%s; waiting up to %ds for it to take over",
		who, name, image, joined, int64(u.timing.Successor/time.Second)))
	return ""
}

func (u *Updater) clearSuccessor() {
	u.mu.Lock()
	u.successor = ""
	u.mu.Unlock()
}

// successorArgv is the successor's run (no network to join: today's docker
// run -d, byte for byte) or create (with one: a create, the joins, a start,
// so its process never runs before its joins, qits-2775).
func (u *Updater) successorArgv(ctx context.Context, inspected string, up protocol.Upgrade,
	placement runner.SuccessorNetworking) ([]string, string) {
	underivable := func(err error) ([]string, string) {
		return nil, "could not derive its successor's parameters: " + err.Error()
	}
	imageID, err := ImageIDOf(inspected)
	if err != nil {
		return underivable(err)
	}
	configArgv, err := ImageConfig(u.docker.Argv, imageID)
	if err != nil {
		return underivable(err)
	}
	config := u.docker.Run(ctx, configArgv)
	if !config.OK() || config.StdoutTruncated {
		return nil, "could not inspect its own image: " + config.Detail()
	}
	spec, err := ParseSelfSpec(inspected, config.Stdout)
	if err != nil {
		return underivable(err)
	}
	s := Successor{RunnerID: u.runnerID, Version: *up.Version, Image: *up.Image, DNS: placement.DNS}
	// Asked only when it can change the argv: a container that lacks the device.
	s.NodeGivesKernelLog = !spec.KernelLog && u.probe(ctx, KernelLogProbe, *up.Image, "its kernel log",
		"kernel log", "--device "+KernelLogDevice, KernelLog)
	// Likewise kvm (qits-2397), asked of the node's docker, not the container's /dev.
	s.NodeGivesKVM = !spec.KVM && u.probe(ctx, KVMProbe, *up.Image, "kvm", "kvm", "--device "+KVM, KVM)
	var argv []string
	if len(placement.Networks) == 0 {
		argv, err = RunSuccessor(u.docker.Argv, s, spec)
	} else {
		argv, err = CreateSuccessor(u.docker.Argv, s, spec)
	}
	if err != nil {
		return underivable(err)
	}
	return argv, ""
}

// probe is whether this node can hand the successor a device: one probe run
// of the pulled image under the ordinary docker deadline. Anything but exit 0
// is no, said in one line, and the successor starts without it.
func (u *Updater) probe(ctx context.Context, build func(a docker.Argv, image string) ([]string, error), image,
	gives, givesNo, with, without string) bool {
	who := identity.LogName
	var r runner.DockerResult
	if argv, err := build(u.docker.Argv, image); err != nil {
		r = runner.DockerResult{ExitCode: -1, Stderr: err.Error()}
	} else {
		r = u.docker.Run(ctx, argv)
	}
	if r.OK() {
		u.log.Info(fmt.Sprintf("%s's node gives %s: its successor starts with %s", who, gives, with))
		return true
	}
	u.log.Info(fmt.Sprintf("%s's node gives no %s (%s); its successor starts without %s", who, givesNo, brief(r), without))
	return false
}

// brief is docker's first line, and not much of it.
func brief(r runner.DockerResult) string {
	first := ""
	for _, line := range strings.Split(r.Detail(), "\n") {
		if l := strings.TrimSpace(line); l != "" {
			first = l
			break
		}
	}
	if first == "" {
		return fmt.Sprintf("docker exited %d", r.ExitCode)
	}
	if runes := []rune(first); len(runes) > 200 {
		return string(runes[:200]) + "…"
	}
	return first
}

// joinAndStart joins the created successor, by the id docker create printed,
// to each network in order, then starts it; "" when it runs, else why not.
func (u *Updater) joinAndStart(ctx context.Context, createOutput string, networks []string) string {
	id := ""
	for _, line := range strings.Split(createOutput, "\n") {
		if l := strings.TrimSpace(line); l != "" {
			id = l
		}
	}
	var joins [][]string
	for _, network := range networks {
		argv, err := JoinSuccessor(u.docker.Argv, network, id)
		if err != nil {
			return "could not join or start its created successor: " + err.Error()
		}
		joins = append(joins, argv)
	}
	start, err := StartSuccessor(u.docker.Argv, id)
	if err != nil {
		return "could not join or start its created successor: " + err.Error()
	}
	for i, argv := range joins {
		if joined := u.docker.Run(ctx, argv); !joined.OK() {
			return "docker could not join its successor to " + networks[i] + ": " + joined.Detail()
		}
	}
	if started := u.docker.Run(ctx, start); !started.OK() {
		return "docker start of its successor failed: " + started.Detail()
	}
	return ""
}

// successorNetworking is the seam's answer for this rollover; one that panics is none.
func (u *Updater) successorNetworking(ctx context.Context) (n runner.SuccessorNetworking) {
	defer func() {
		if p := recover(); p != nil {
			u.log.Warn(fmt.Sprintf("%s could not decide its successor's resolvers and networks (%v); it starts it with none",
				identity.LogName, p))
			n = runner.SuccessorNetworking{None: true}
		}
	}()
	if u.networking == nil {
		return runner.SuccessorNetworking{None: true}
	}
	n = u.networking(ctx)
	if n.None {
		return runner.SuccessorNetworking{None: true}
	}
	return n
}

func (u *Updater) timedOut() {
	u.mu.Lock()
	if u.successor == "" {
		u.mu.Unlock()
		return
	}
	name, up, ctx, gen := u.successor, u.target, u.ctx, u.gen
	u.successor = ""
	u.watch = nil
	u.mu.Unlock()
	if rm, err := Rm(u.docker.Argv, name); err == nil {
		if gone := u.docker.Run(ctx, rm); !gone.OK() {
			u.log.Warn(fmt.Sprintf("%s could not remove its successor %s: %s", identity.LogName, name, gone.Detail()))
		}
	}
	u.retry(gen, up, fmt.Sprintf("its successor %s did not take over within %ds and was removed",
		name, int64(u.timing.Successor/time.Second)))
}

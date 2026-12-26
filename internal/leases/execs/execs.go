// Package execs runs commands in a running RELEASE lease (qits-3601): the exec
// frame's START, STATES, LOG_PAGE and CANCEL, and the looks a smaller memory
// limit waits on (qits-4348). Java: LeaseExecs.
//
// How a command runs: a START is one docker exec -i of Start. The command, its
// workdir and its environment reach it on stdin as base64 of their UTF-8
// bytes, never on a command line and never in a file; the script starts the
// command in the background in its own process group under the container's
// init, writing stdout and stderr to <dir>/log and then "<exit code> <oom
// kills>" to <dir>/exit. A START with secretFiles writes each secret variable
// to /dev/shm/qits-exec.<execId>/<KEY> instead and exports <KEY>_FILE
// (qits-3510), refused with exit 73 when /dev/shm is no tmpfs.
//
// States are read for the commands qits-system names, never by listing /tmp.
// A log page is redacted and fails closed. Only into a RUNNING RELEASE lease of
// the estate, by the name the runner derives from the lease id.
//
// Concurrency: Exec is called on the lease's exec lane and Look/Set from its
// lease lane. Everything shared is per lease (a Limit per lease id, behind a
// short mutex of the map); no lock is ever held across another lease's docker
// call, so one lease's slow docker exec never delays another's.
package execs

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/containers"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

const (
	// Base is where each command's files live in the container: <Base><execId>/.
	Base = "/tmp/qits-exec."
	// Shm is where a command's secret files live: <Shm><execId>/ (qits-3510).
	Shm = "/dev/shm/qits-exec."
	// NoTmpfs is START's exit code when a secret file would not land in a tmpfs.
	NoTmpfs = 73
	// PageBytes is a log page's cap.
	PageBytes = 256 * 1024
	// CancelGraceSeconds is how long a cancel waits after TERM before KILL.
	CancelGraceSeconds = 10
	// CancelSettleSeconds is how long a cancel waits after KILL (qits-4348).
	CancelSettleSeconds = 2
	// LookDeadline is how long docker may take over one look before a smaller limit.
	LookDeadline = 8 * time.Second
	// LongerLooks is how many times a look before a preparer's replacement
	// is given twice the time of the last when that one timed out: up to 16
	// times LookDeadline, two minutes, as long as docker's own deadline
	// (qits-4294 second review, N7). A slow docker answers one in the end, so
	// a kept preparer is replaced once nothing is seen to run in it, never
	// because docker is slow.
	LongerLooks = 4
	// Backoff is how long a lease whose look timed out is left alone, doubled up to BackoffMax.
	Backoff    = 30 * time.Second
	BackoffMax = 5 * time.Minute
	// LookValid is how old a look may be and still allow a smaller limit.
	LookValid = 5 * time.Second
	// StartWait is how long a START waits for a smaller limit being set in its lease.
	StartWait = 10 * time.Second
	// HoldMax is how long a lease whose container is to be replaced takes no
	// new command while the last ones end and their logs are read (qits-5044);
	// when that was not enough it takes them again, until HoldEvery after the
	// hold began. So one long command never keeps the others out for longer.
	HoldMax   = time.Minute
	HoldEvery = 10 * time.Minute
	// LogKept is how long after a command's end its unread log keeps its
	// container: qits-release tries a log no longer than that.
	LogKept = 10 * time.Minute
	// LogSettle is how long after a log was read its container goes at the
	// earliest: the reader may ask once more, or a person read it first.
	LogSettle = 5 * time.Second
	// ShrinkMargin is what must stay free below a smaller limit (qits-4348).
	ShrinkMargin = int64(32) << 20
	// Marker is the variable START marks a command's processes with (qits-4348).
	Marker = "QITS_EXEC_DIR"
	// Cgroup is the container's own cgroup v2 directory.
	Cgroup = "/sys/fs/cgroup"
	// Redacted is what a redacted secret reads as. Java: DockerOperations.REDACTED.
	Redacted = "***"
	// MinSecret is the shortest value redacted. Java: DockerOperations.MIN_SECRET.
	MinSecret = 6
	// CutDetail is a command's end that says nothing of the command: it failed
	// and had been marked, as the node mirror was stopped while it ran (qits-5199).
	CutDetail = "the node mirror was replaced while it ran"
	// FileSuffix is what a secret's variable becomes when it is a file.
	FileSuffix = "_FILE"
)

var (
	// ExecID is an exec id: a word that can be a directory name.
	ExecID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	// EnvKey is an environment key a shell can export.
	EnvKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
)

// ShrinkWait is why a smaller memory limit waits (qits-4348). ByWork: it
// waits only for a command that runs or starts, which is no fault.
// Unanswered: the look into the container got no answer of docker's at all
// (it timed out, docker was not reached, or it is backed off after a
// timeout), so nothing is known of what runs in it (qits-4294 review, 13).
// Java: LeaseLauncher.ShrinkWait.
type ShrinkWait struct {
	Why        string
	ByWork     bool
	Unanswered bool
}

// Look is what a look before a smaller limit found: why the limit waits (nil:
// it may go down); Starts and At say what it is still good for (Set).
type Look struct {
	Waits  *ShrinkWait
	Kept   bool
	Starts int64
	At     time.Time
}

// RunStdin runs argv with stdin fed to it: the only way a value reaches a START.
type RunStdin func(ctx context.Context, argv []string, stdin string, deadline time.Duration) runner.DockerResult

// Forked is the production RunStdin: the docker CLI through integrations-golib's RunSeparate.
func Forked(ctx context.Context, argv []string, stdin string, deadline time.Duration) runner.DockerResult {
	ran := docker.RunSeparate(ctx, argv, nil, &stdin, deadline, docker.StdoutCap)
	if ran.TimedOut {
		return runner.DockerResult{ExitCode: -1, Stdout: ran.Stdout, TimedOut: true, StdoutTruncated: ran.StdoutTruncated,
			Stderr: "docker exec did not answer within " + strconv.FormatInt(int64(deadline/time.Second), 10) + "s"}
	}
	return runner.DockerResult{ExitCode: ran.ExitCode, Stdout: ran.Stdout, Stderr: ran.StderrTail, StdoutTruncated: ran.StdoutTruncated}
}

// WatchRun runs a watcher's docker exec until it ends or ctx does, telling
// pid its process id once it started; ok is exit 0.
type WatchRun func(ctx context.Context, argv []string, pid func(int)) (stdout string, ok bool)

// watchCap bounds what a watcher keeps of its stdout: one States line.
const watchCap = 64 * 1024

// Watched is the production WatchRun: the docker CLI forked directly, as the
// Java's ProcessBuilder, so its pid is known (Watches) and it is killed when
// ctx ends. Stderr is discarded.
func Watched(ctx context.Context, argv []string, pid func(int)) (string, bool) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	out := &capped{max: watchCap}
	cmd.Stdout = out
	if err := cmd.Start(); err != nil {
		return "", false
	}
	pid(cmd.Process.Pid)
	err := cmd.Wait()
	return out.String(), err == nil
}

type capped struct {
	bytes.Buffer
	max int
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - c.Len(); room > 0 {
		c.Buffer.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// Deps is what Execs needs; nil funcs read as "none".
type Deps struct {
	Docker     *runner.Docker
	Names      names.Names
	Containers *containers.Containers
	// Entry is the latest estate's entry for a lease id.
	Entry func(leaseID string) (protocol.LeaseEntry, bool)
	// Bound reports whether a work key's volume is held, bound into the release work volume.
	Bound func(workKey string) bool
	// NodeArtifacts is the node mirror's live values for a lease type's NodeArtifacts.
	NodeArtifacts func(names.NodeArtifacts) map[string]string
	// Policy is SlotPolicy.of(entry).nodeArtifacts and its imageBuilder(entry.spec).
	Policy func(protocol.LeaseEntry) (artifacts names.NodeArtifacts, imageBuilder bool)
	// MirrorWaits is why a release command waits for the node mirror now; nil: it may start (qits-3986).
	MirrorWaits func() *string
	// BuilderRegistries is the shared builder's registry tables now; "": none.
	BuilderRegistries func() string
	// Shared is the image builds on the node's shared builder (qits-5447); nil: none.
	Shared SharedBuilds
	// Exited is told a watched command's terminal state (the exec-exited frame).
	Exited func(leaseID string, report protocol.ExecReport)
	// RunStdin runs a START; Forked when nil.
	RunStdin RunStdin
	// WatchRun runs a watcher's docker exec; Watched when nil.
	WatchRun WatchRun
	Log      *slog.Logger
	Now      func() time.Time
	// Base, Shm, Cgroup and Work are a suite's; "" is the production default
	// (Work "" syncs the lease's work directory).
	Base, Shm, Cgroup, Work string
	// LookDeadline is a suite's; 0 is LookDeadline.
	LookDeadline time.Duration
}

// SharedBuilds is the node's shared image builder as a command uses it
// (buildplane.Keeper). exec is the lease and command id.
type SharedBuilds interface {
	Refusal(ctx context.Context) string
	Begin(ctx context.Context, exec, request, image, container string) (address, why string)
	Abandon(exec string)
	Runs(exec string) bool
	End(ctx context.Context, exec string)
}

// An image build that asks for the shared builder names its image in
// EnvSharedImage; the runner answers with the builder's address in
// EnvBuildkitHost, or leaves it unset, and the build uses its request's own.
const (
	EnvSharedImage  = "QITS_IMAGE_BUILD_SHARED"
	EnvBuildkitHost = "QITS_IMAGE_BUILD_BUILDKIT_HOST"
)

// limit keeps a START and a held shrink of one lease apart (qits-4348): a
// START holds the read lock until its command runs, and is counted; a held
// shrink takes the write lock for its docker update alone, and only when no
// START was counted since its look. A START is counted as it ends, under its
// lock: one under way during the look has the lock still, or is counted since
// (qits-5044).
type limit struct {
	lock     sync.RWMutex
	mu       sync.Mutex
	starts   int64
	timeouts int
	notAfter time.Time
	// the container's replacement (qits-5044): no START until held, nor while
	// replacing; the next hold not before next. read: when a log was read last.
	held, next, read time.Time
	replacing        bool
}

// refuses reports whether the lease takes no command now, as its container is to be replaced.
func (l *limit) refuses(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.replacing || now.Before(l.held)
}

// hold begins a hold when one is due.
func (l *limit) hold(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Before(l.next) {
		return false
	}
	l.held, l.next = now.Add(HoldMax), now.Add(HoldEvery)
	return true
}

// replace runs act with every START refused, and ends the hold.
func (l *limit) replace(act func()) {
	set := func(on bool) { l.mu.Lock(); l.replacing, l.held = on, time.Time{}; l.mu.Unlock() }
	set(true)
	defer set(false)
	act()
}

func (l *limit) logRead(now time.Time) { l.mu.Lock(); l.read = now; l.mu.Unlock() }

func (l *limit) settled(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return !now.Before(l.read.Add(LogSettle))
}

func (l *limit) startsNow() int64 { l.mu.Lock(); defer l.mu.Unlock(); return l.starts }

func (l *limit) started() { l.mu.Lock(); l.starts++; l.mu.Unlock() }

func (l *limit) backedOff(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.timeouts > 0 && now.Before(l.notAfter)
}

func (l *limit) answered() { l.mu.Lock(); l.timeouts = 0; l.mu.Unlock() }

// longer is look doubled for each look that timed out since the last answer, LongerLooks times at most.
func (l *limit) longer(look time.Duration) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return look << min(l.timeouts, LongerLooks)
}

func (l *limit) timedOut(now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	rest := Backoff * time.Duration(int64(1)<<min(l.timeouts, 10))
	if rest > BackoffMax {
		rest = BackoffMax
	}
	l.timeouts++
	l.notAfter = now.Add(rest)
	return rest
}

// Execs answers exec frames. Java: LeaseExecs.
type Execs struct {
	d    Deps
	log  *slog.Logger
	look time.Duration

	mu      sync.Mutex
	secrets map[string][]string
	limits  map[string]*limit
	// unread is the commands whose log was not read to its end since they
	// ended, and when that was; zero: not known to have ended (qits-5044).
	unread   map[string]time.Time
	watchers map[string]context.CancelFunc
	pids     map[string]int
	closed   bool
	// starting is how many STARTs are under way, counted before they are told
	// of a hold; late is until when one that timed out may still begin (qits-5199).
	starting int
	late     time.Time
}

// New is the execs over d.
func New(d Deps) *Execs {
	if d.Base == "" {
		d.Base = Base
	}
	if d.Shm == "" {
		d.Shm = Shm
	}
	if d.Cgroup == "" {
		d.Cgroup = Cgroup
	}
	if d.RunStdin == nil {
		d.RunStdin = Forked
	}
	if d.WatchRun == nil {
		d.WatchRun = Watched
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	log := d.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	look := d.LookDeadline
	if look <= 0 {
		look = LookDeadline
	}
	return &Execs{d: d, log: log, look: look, secrets: map[string][]string{}, limits: map[string]*limit{}, unread: map[string]time.Time{}, watchers: map[string]context.CancelFunc{}, pids: map[string]int{}}
}

func result(requestID string, status protocol.DockerStatus, detail string) protocol.ExecResult {
	return protocol.ExecResult{RequestID: requestID, Status: status, Detail: &detail, Execs: []protocol.ExecReport{}}
}

func refused(r protocol.Exec, why string) *protocol.ExecResult {
	res := result(r.RequestID, protocol.StatusRefused, why)
	return &res
}

func failed(r protocol.Exec, why string) protocol.ExecResult {
	return result(r.RequestID, protocol.StatusFailed, names.Brief(why))
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// Exec is the one answer to request; it never panics.
func (e *Execs) Exec(ctx context.Context, request protocol.Exec) (answer protocol.ExecResult) {
	defer func() {
		if p := recover(); p != nil {
			e.log.Warn(fmt.Sprintf("system-runner's exec %s in lease %s failed: %v", request.Op, request.LeaseID, p))
			answer = result(request.RequestID, protocol.StatusFailed, fmt.Sprintf("exec %s failed: %v", request.Op, p))
		}
	}()
	if request.Op == protocol.ExecStart {
		e.startsBy(1)
		defer e.startsBy(-1)
	}
	if r := e.refusal(request); r != nil {
		return *r
	}
	entry, _ := e.entry(request.LeaseID)
	container, err := e.d.Names.Container(request.LeaseID)
	if err == nil {
		var seen containers.Seen
		var ok bool
		seen, ok, err = e.d.Containers.Inspect(ctx, container)
		if err == nil && (!ok || !seen.Running()) {
			return result(request.RequestID, protocol.StatusNotFound,
				"lease "+request.LeaseID+" has no running container on this target")
		}
	}
	if err != nil {
		e.log.Warn(fmt.Sprintf("system-runner's exec %s in lease %s failed: %v", request.Op, request.LeaseID, err))
		return result(request.RequestID, protocol.StatusFailed, fmt.Sprintf("exec %s failed: %v", request.Op, err))
	}
	switch request.Op {
	case protocol.ExecStart:
		return e.start(ctx, request, entry, container)
	case protocol.ExecStates:
		return e.states(ctx, request, container, request.ExecIDs)
	case protocol.ExecLogPage:
		return e.page(ctx, request, entry, container)
	case protocol.ExecCancel:
		return e.cancel(ctx, request, container)
	}
	return *refused(request, "not an exec op: "+string(request.Op))
}

func (e *Execs) entry(leaseID string) (protocol.LeaseEntry, bool) {
	if e.d.Entry == nil {
		return protocol.LeaseEntry{}, false
	}
	return e.d.Entry(leaseID)
}

func (e *Execs) policy(entry protocol.LeaseEntry) (names.NodeArtifacts, bool) {
	if e.d.Policy == nil {
		return names.ArtifactsSpec, false
	}
	return e.d.Policy(entry)
}

func (e *Execs) refusal(r protocol.Exec) *protocol.ExecResult {
	if r.ExecID != nil && !ExecID.MatchString(*r.ExecID) {
		return refused(r, "not an exec id: "+*r.ExecID)
	}
	for _, id := range r.ExecIDs {
		if !ExecID.MatchString(id) {
			return refused(r, "not an exec id: "+id)
		}
	}
	if r.Op != protocol.ExecStates && r.ExecID == nil {
		return refused(r, "an exec "+string(r.Op)+" names no exec id")
	}
	entry, ok := e.entry(r.LeaseID)
	if !ok || entry.Desired != protocol.DesiredRunning || entry.SlotType != protocol.SlotRelease {
		res := result(r.RequestID, protocol.StatusNotFound, "no running RELEASE lease "+r.LeaseID+" on this target")
		return &res
	}
	if r.Op == protocol.ExecStart && entry.Preparer() && r.WorkVolume != nil {
		if !names.WorkKey.MatchString(*r.WorkVolume) {
			return refused(r, "not a release work key: "+*r.WorkVolume)
		}
		if e.d.Bound == nil || !e.d.Bound(*r.WorkVolume) {
			return refused(r, "the work volume of "+*r.WorkVolume+" is not held on this target")
		}
	}
	for _, key := range sortedKeys(r.Env) {
		if !EnvKey.MatchString(key) {
			return refused(r, "not an environment key: "+key)
		}
	}
	if r.Op == protocol.ExecStart {
		if artifacts, _ := e.policy(entry); artifacts == names.ArtifactsLeaseNetwork && e.d.MirrorWaits != nil {
			// qits-3986: never the platform's URLs while the node's mirror is on but not routed yet
			if waits := e.d.MirrorWaits(); waits != nil {
				return refused(r, *waits)
			}
		}
	}
	if r.Workdir != nil && !strings.HasPrefix(*r.Workdir, "/") {
		return refused(r, "the workdir is not absolute: "+*r.Workdir)
	}
	for _, a := range r.Argv {
		if strings.ContainsRune(a, 0) {
			return refused(r, "the command holds a null or a NUL")
		}
	}
	for _, v := range r.Env {
		if strings.ContainsRune(v, 0) {
			return refused(r, "an environment value is null or holds a NUL")
		}
	}
	if r.Op == protocol.ExecStart && r.SecretFiles {
		for _, key := range sortedKeys(r.Env) {
			if _, both := r.Env[key+FileSuffix]; both && IsSecret(key) {
				return refused(r, "the environment names both "+key+" and "+key+FileSuffix+", which its secret file would take")
			}
		}
	}
	return nil
}

func (e *Execs) limitOf(leaseID string) *limit {
	e.mu.Lock()
	defer e.mu.Unlock()
	l := e.limits[leaseID]
	if l == nil {
		l = &limit{}
		e.limits[leaseID] = l
	}
	return l
}

func (e *Execs) start(ctx context.Context, r protocol.Exec, entry protocol.LeaseEntry, container string) protocol.ExecResult {
	execID := deref(r.ExecID)
	workdir := deref(r.Workdir)
	if r.Workdir == nil {
		workdir = WorkdirOf(r, entry)
	}
	command := []string{"sh", "-c", Start, "qits-exec", Inner, e.dir(execID), e.secretsDir(execID), e.d.Cgroup}
	env := e.EnvOf(r, entry)
	delete(env.Env, EnvBuildkitHost)
	l := e.limitOf(r.LeaseID)
	locked := false
	for until := time.Now().Add(StartWait); ; {
		if l.refuses(e.d.Now()) {
			// refused, not waited for: the lease's lane must go on reading logs
			return *refused(r, "the container of lease "+r.LeaseID+" is about to be replaced; it takes commands again after that")
		}
		if locked = l.lock.TryRLock(); locked || !time.Now().Before(until) {
			break
		}
		select {
		case <-ctx.Done():
			return failed(r, "the runner is stopping")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if !locked {
		e.log.Warn(fmt.Sprintf("system-runner starts exec %s in lease %s while its memory limit is still being set", execID, r.LeaseID))
	}
	shared := false
	if image := env.Env[EnvSharedImage]; image != "" && e.d.Shared != nil && !e.d.Shared.Runs(key2(r.LeaseID, execID)) {
		if _, builder := e.policy(entry); builder {
			why := e.d.Shared.Refusal(ctx)
			if why != "" {
				if locked {
					l.lock.RUnlock()
				}
				return *refused(r, why)
			}
			address := ""
			if address, why = e.d.Shared.Begin(ctx, key2(r.LeaseID, execID), deref(entry.WorkVolume), image, container); address != "" {
				env.Env[EnvBuildkitHost], shared = address, true
			} else {
				e.log.Warn(fmt.Sprintf("system-runner's exec %s in lease %s builds with its request's own builder: %s", execID, r.LeaseID, why))
			}
		}
	}
	ran := e.d.RunStdin(ctx, e.execArgv(container, true, command), StdinOf(env.Env, env.Unset, workdir, r.Argv, r.SecretFiles), e.d.Docker.Deadline)
	if ran.OK() || ran.TimedOut { // timed out, the command may run
		e.mu.Lock()
		e.unread[key2(r.LeaseID, execID)] = time.Time{}
		if ran.TimedOut {
			e.late = e.d.Now().Add(e.d.Docker.Deadline)
		}
		e.mu.Unlock()
	}
	l.started()
	if locked {
		l.lock.RUnlock()
	}
	if shared && !ran.OK() && !ran.TimedOut {
		e.d.Shared.Abandon(key2(r.LeaseID, execID))
	}
	if ran.ExitCode == 71 {
		return *refused(r, "exec "+execID+" exists already")
	}
	if ran.ExitCode == NoTmpfs {
		return *refused(r, "exec "+execID+" was not started: the lease's /dev/shm is not a tmpfs, so its secret files would reach a disk ("+names.Brief(ran.Detail())+")")
	}
	if !ran.OK() {
		return failed(r, "the command did not start: "+ran.Detail())
	}
	for key := range r.Env {
		if IsSecret(key) {
			e.mu.Lock()
			e.secrets[key2(r.LeaseID, execID)] = SecretsOf(r.Env)
			e.mu.Unlock()
			break
		}
	}
	for_ := ""
	if r.WorkVolume != nil {
		for_ = " for " + *r.WorkVolume
	}
	e.log.Info(fmt.Sprintf("system-runner started exec %s in lease %s%s", execID, r.LeaseID, for_))
	e.watch(r.LeaseID, execID, container)
	return protocol.ExecResult{RequestID: r.RequestID, Status: protocol.StatusOK,
		Execs: []protocol.ExecReport{{ExecID: execID, State: protocol.ExecStateRunning}}}
}

// watch waits for a started command's end in its container, on a goroutine of
// its own, and tells Exited its terminal state. Best-effort: the STATES poll
// settles a command the watcher missed.
func (e *Execs) watch(leaseID, execID, container string) {
	if e.d.Exited == nil {
		return
	}
	key := key2(leaseID, execID)
	ctx, cancel := context.WithCancel(context.Background())
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		cancel()
		return
	}
	if prior := e.watchers[key]; prior != nil {
		prior()
		delete(e.pids, key)
	}
	e.watchers[key] = cancel
	e.mu.Unlock()
	argv := e.execArgv(container, false, []string{"sh", "-c", Wait, "qits-exec", e.d.Base, execID})
	go func() {
		defer func() {
			if p := recover(); p != nil {
				e.log.Debug(fmt.Sprintf("system-runner exec watch for %s in lease %s ended: %v", execID, leaseID, p))
			}
			cancel()
		}()
		stdout, ok := e.d.WatchRun(ctx, argv, func(pid int) {
			e.mu.Lock()
			if ctx.Err() == nil {
				e.pids[key] = pid
			}
			e.mu.Unlock()
		})
		e.mu.Lock()
		closed := e.closed || ctx.Err() != nil
		if ctx.Err() == nil {
			delete(e.watchers, key)
			delete(e.pids, key)
		}
		e.mu.Unlock()
		if closed || !ok {
			return
		}
		for _, line := range ParseLines(stdout) {
			if line.Report.ExecID == execID && line.Report.State != protocol.ExecStateRunning {
				e.ended(leaseID, execID)
				e.d.Exited(leaseID, line.Report)
				return
			}
		}
	}()
}

// WorkdirOf is where a command runs when its frame names no workdir: in a
// request's lease /work/<its key> (where the preparer made its worktrees), else
// /workspace; in the preparer /work/<work key>, or /tmp for no request.
func WorkdirOf(r protocol.Exec, entry protocol.LeaseEntry) string {
	if !entry.Preparer() {
		if alias := names.WorkAlias(entry.WorkVolume); alias != "" {
			return alias
		}
		return names.WorkspaceTarget
	}
	if r.WorkVolume == nil {
		return "/tmp"
	}
	return protocol.PreparerWorkDir + "/" + *r.WorkVolume
}

func (e *Execs) states(ctx context.Context, r protocol.Exec, container string, ids []string) protocol.ExecResult {
	lines, err := e.statesOf(ctx, container, ids)
	if err != nil {
		return failed(r, err.Error())
	}
	reports := make([]protocol.ExecReport, 0, len(lines))
	for _, l := range lines {
		if l.Report.State != protocol.ExecStateRunning {
			e.ended(r.LeaseID, l.Report.ExecID)
		}
		reports = append(reports, l.Report)
	}
	return protocol.ExecResult{RequestID: r.RequestID, Status: protocol.StatusOK, Execs: reports}
}

// Line is one line of States: a command's report and its user.
type Line struct {
	Report protocol.ExecReport
	UID    string
}

func (e *Execs) statesOf(ctx context.Context, container string, ids []string) ([]Line, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	command := append([]string{"sh", "-c", States, "qits-exec", e.d.Base}, ids...)
	ran := e.d.Docker.RunWithin(ctx, e.execArgv(container, false, command), e.d.Docker.Deadline)
	if !ran.OK() {
		return nil, fmt.Errorf("the states were not read: %s", ran.Detail())
	}
	asked := map[string]bool{}
	for _, id := range ids {
		asked[id] = true
	}
	seen := map[string]bool{}
	var out []Line
	for _, l := range ParseLines(ran.Stdout) {
		id := l.Report.ExecID
		if !asked[id] || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, l)
	}
	return out, nil
}

// ParseStates is States' reports alone.
func ParseStates(output string) []protocol.ExecReport {
	var out []protocol.ExecReport
	for _, l := range ParseLines(output) {
		out = append(out, l.Report)
	}
	return out
}

func ptr[T any](v T) *T { return &v }

// ParseLines reads States' lines, sorted by exec id; a line it cannot read is skipped.
func ParseLines(output string) []Line {
	var lines []Line
	for _, text := range strings.Split(output, "\n") {
		f := strings.Fields(text)
		if len(f) < 3 || !ExecID.MatchString(f[0]) {
			continue
		}
		if _, err := strconv.Atoi(f[1]); err != nil {
			continue
		}
		var report *protocol.ExecReport
		switch f[2] {
		case "RUNNING":
			report = &protocol.ExecReport{ExecID: f[0], State: protocol.ExecStateRunning}
		case "CANCELLED":
			report = &protocol.ExecReport{ExecID: f[0], State: protocol.ExecStateCancelled, Detail: ptr("cancelled")}
		case "FAILED":
			report = &protocol.ExecReport{ExecID: f[0], State: protocol.ExecStateFailed, Detail: ptr("its shell ended without an exit code")}
		case "EXITED":
			var rc *int
			if len(f) > 3 {
				if n, err := strconv.Atoi(f[3]); err == nil {
					rc = &n
				}
			}
			var before, after *int64
			if len(f) > 4 {
				if n, err := strconv.ParseInt(f[4], 10, 64); err == nil {
					before = &n
				}
			}
			if len(f) > 5 {
				if n, err := strconv.ParseInt(f[5], 10, 64); err == nil {
					after = &n
				}
			}
			oom := rc != nil && *rc == 137 && before != nil && after != nil && *after > *before
			if len(f) > 6 && f[6] == "cut" && rc != nil && *rc != 0 && !oom {
				report = &protocol.ExecReport{ExecID: f[0], State: protocol.ExecStateFailed, Detail: ptr(CutDetail)}
				break
			}
			report = &protocol.ExecReport{ExecID: f[0], State: protocol.ExecStateExited, ExitCode: rc, OOMKilled: ptr(oom)}
			if oom {
				report.Detail = ptr("the kernel's OOM killer ended it: the lease's memory was too small")
			}
		}
		if report != nil {
			lines = append(lines, Line{Report: *report, UID: f[1]})
		}
	}
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].Report.ExecID < lines[j].Report.ExecID })
	return lines
}

func (e *Execs) page(ctx context.Context, r protocol.Exec, entry protocol.LeaseEntry, container string) protocol.ExecResult {
	execID := deref(r.ExecID)
	e.mu.Lock()
	own, held := e.secrets[key2(r.LeaseID, execID)]
	ended := !e.unread[key2(r.LeaseID, execID)].IsZero()
	e.mu.Unlock()
	if !held && (r.SecretEnv == nil || *r.SecretEnv) {
		return *refused(r, "the log of exec "+execID+" is withheld: it was started with a secret this runner no longer holds (it restarted), so it cannot be redacted")
	}
	if entry.Spec == nil {
		// qits-4809: a lease whose spec this runner cannot read
		return *refused(r, "the log of exec "+execID+" is withheld: this runner has no readable spec of its lease, so its secrets cannot be redacted")
	}
	var hide [][]byte
	for _, s := range SecretsOf(entry.Spec.Env) {
		hide = append(hide, []byte(s))
	}
	for _, s := range own {
		hide = append(hide, []byte(s))
	}
	reach := 0
	for _, s := range hide {
		reach = max(reach, len(s)-1)
	}
	offset := int64(0)
	if r.Offset != nil {
		offset = *r.Offset
	}
	from := max(0, offset-int64(reach))
	count := (offset - from) + PageBytes + int64(reach)
	ran := e.d.Docker.RunWithin(ctx, e.execArgv(container, false, []string{"sh", "-c", Page, "qits-exec", e.dir(execID),
		strconv.FormatInt(from, 10), strconv.FormatInt(count, 10)}), e.d.Docker.Deadline)
	if ran.ExitCode == 3 {
		return e.noSuchExec(r)
	}
	if !ran.OK() {
		return failed(r, "the log was not read: "+ran.Detail())
	}
	out := ran.Stdout
	nl := strings.IndexByte(out, '\n')
	if nl < 0 {
		return failed(r, "the log page was not readable")
	}
	size, err := strconv.ParseInt(strings.TrimSpace(out[:nl]), 10, 64)
	if err != nil {
		return failed(r, "the log page was not readable")
	}
	window, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(out[nl+1:]), ""))
	if err != nil {
		return failed(r, "the log page was not readable")
	}
	p := Cut(window, int(min(offset-from, int64(len(window)))), from, size, hide)
	if ended && !p.More {
		e.limitOf(r.LeaseID).logRead(e.d.Now())
		e.mu.Lock()
		delete(e.unread, key2(r.LeaseID, execID))
		e.mu.Unlock()
	}
	return protocol.ExecResult{RequestID: r.RequestID, Status: protocol.StatusOK, Text: p.Text, Offset: &p.Next, More: p.More, Execs: []protocol.ExecReport{}}
}

// PageOf is one page of a log: its redacted text, the offset after it, and whether more follows.
type PageOf struct {
	Text string
	Next int64
	More bool
}

// Cut is the page of window (the log's bytes from from, of size in all) that
// starts start bytes in: at most PageBytes, ending after its last whole line
// when more follows (else after its last whole character), never inside a
// secret, and every secret of hide found anywhere in the window replaced by
// Redacted.
func Cut(window []byte, start int, from, size int64, hide [][]byte) PageOf {
	masked := make([]bool, len(window))
	for _, secret := range hide {
		if len(secret) == 0 {
			continue
		}
		for i := 0; i+len(secret) <= len(window); i++ {
			if string(window[i:i+len(secret)]) == string(secret) {
				for j := i; j < i+len(secret); j++ {
					masked[j] = true
				}
			}
		}
	}
	maxEnd := min(len(window), start+PageBytes)
	more := from+int64(maxEnd) < size
	end := maxEnd
	if more {
		line := -1
		for i := maxEnd - 1; i >= start; i-- {
			if window[i] == '\n' {
				line = i
				break
			}
		}
		if line >= 0 {
			end = line + 1
		} else {
			for end > start && end < len(window) && window[end]&0xC0 == 0x80 {
				end--
			}
			if end == start {
				end = maxEnd
			}
		}
	}
	for end > start && end < len(window) && masked[end-1] && masked[end] {
		end++
	}
	var text strings.Builder
	var plain []byte
	inSecret := false
	for i := start; i < end; i++ {
		if masked[i] {
			if !inSecret {
				text.WriteString(utf8String(plain))
				plain = plain[:0]
				text.WriteString(Redacted)
				inSecret = true
			}
		} else {
			inSecret = false
			plain = append(plain, window[i])
		}
	}
	text.WriteString(utf8String(plain))
	next := from + int64(end)
	return PageOf{Text: text.String(), Next: next, More: next < size}
}

// utf8String is b decoded as the Java decodes it: a malformed sequence is U+FFFD.
func utf8String(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	return strings.ToValidUTF8(string(b), "�")
}

func (e *Execs) cancel(ctx context.Context, r protocol.Exec, container string) protocol.ExecResult {
	execID := deref(r.ExecID)
	ran := e.d.Docker.RunWithin(ctx, e.execArgv(container, false, []string{"sh", "-c", Cancel, "qits-exec", e.dir(execID),
		strconv.Itoa(CancelGraceSeconds), e.secretsDir(execID), strconv.Itoa(CancelSettleSeconds)}),
		e.d.Docker.Deadline+time.Duration(CancelGraceSeconds+CancelSettleSeconds)*time.Second)
	if ran.ExitCode == 3 {
		return e.noSuchExec(r)
	}
	if !ran.OK() {
		return failed(r, "the command was not cancelled: "+ran.Detail())
	}
	e.log.Info(fmt.Sprintf("system-runner cancelled exec %s in lease %s", execID, r.LeaseID))
	if said := strings.TrimSpace(ran.Stdout); strings.HasPrefix(said, "left ") {
		e.log.Warn(fmt.Sprintf("system-runner cancelled exec %s in lease %s, but %s of its processes outlived the kill: the lease keeps its memory until they are gone",
			execID, r.LeaseID, strings.TrimPrefix(said, "left ")))
	}
	states := e.states(ctx, r, container, []string{execID})
	states.Text, states.Offset, states.More = "", nil, false
	return states
}

// Look reports whether container's memory limit may go down to wanted bytes
// now (qits-4348): not while a cancelled command still has processes, nor
// while the memory the kernel cannot drop, and ShrinkMargin above it, is more
// than that. A look that fails is a reason too, and one that timed out keeps
// the next ones away for a while (Backoff). When the container may have kept a
// larger limit, a command that runs and started under more than wanted, or
// under a limit nobody noted, is a reason as well. With clear, a RELEASE lease
// held by memory alone is helped along: unwritten pages are written (Write)
// and, with no command running, what ended commands left behind is ended
// (Leftovers). Every docker call has LookDeadline.
func (e *Execs) Look(ctx context.Context, leaseID, container string, wanted int64, kept, clear bool) Look {
	l := e.limitOf(leaseID)
	starts := l.startsNow()
	if l.backedOff(e.d.Now()) {
		return Look{Waits: &ShrinkWait{Why: "the last look into it timed out"}, Kept: kept, Starts: starts, At: e.d.Now()}
	}
	mayClear := false
	if clear {
		entry, ok := e.entry(leaseID)
		mayClear = ok && entry.SlotType == protocol.SlotRelease
	}
	wrote, ended := false, false
	for {
		at := e.d.Now()
		f := e.read(ctx, l, leaseID, container)
		waits := f.waits(wanted, kept)
		if mayClear && waits != nil && f.byMemory(wanted) {
			if f.need-f.unwritten+ShrinkMargin <= wanted {
				if !wrote {
					wrote = true
					e.write(ctx, l, leaseID, container)
					continue
				}
			} else if !ended && len(f.runs) == 0 {
				ended = true
				if e.endLeftovers(ctx, l, starts, leaseID, container) {
					continue
				}
			}
		}
		return Look{Waits: waits, Kept: kept, Starts: starts, At: at}
	}
}

// Set runs set when look still allows it, else answers why not (qits-4348).
// When the container may have kept a larger limit, no command may have
// started since the look, and none starts during set.
func (e *Execs) Set(leaseID string, look Look, set func()) *ShrinkWait {
	if look.Waits != nil {
		return look.Waits
	}
	if e.d.Now().Sub(look.At) > LookValid {
		return &ShrinkWait{Why: "the look into it is too old", ByWork: true}
	}
	if !look.Kept {
		set()
		return nil
	}
	l := e.limitOf(leaseID)
	if !l.lock.TryLock() {
		return &ShrinkWait{Why: "a command starts in it", ByWork: true}
	}
	defer l.lock.Unlock()
	if l.startsNow() != look.Starts {
		return &ShrinkWait{Why: "a command started in it", ByWork: true}
	}
	set()
	return nil
}

// ended notes that a command is known to have ended: only a log read after that is its whole log.
func (e *Execs) ended(leaseID, execID string) {
	if key := key2(leaseID, execID); e.d.Shared != nil && e.d.Shared.Runs(key) {
		go e.d.Shared.End(context.Background(), key)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if at, ok := e.unread[key2(leaseID, execID)]; ok && at.IsZero() {
		e.unread[key2(leaseID, execID)] = e.d.Now()
	}
}

// unreadLog is a command of the lease whose log its container is still kept
// for, "" when there is none. Only when no command runs in it.
func (e *Execs) unreadLog(leaseID string) string {
	now := e.d.Now()
	e.mu.Lock()
	defer e.mu.Unlock()
	for key, at := range e.unread {
		lease, execID, _ := strings.Cut(key, "/")
		if lease != leaseID {
			continue
		}
		if at.IsZero() {
			at = now
			e.unread[key] = at
		}
		if now.Before(at.Add(LogKept)) {
			return execID
		}
		delete(e.unread, key)
	}
	return ""
}

// WhenIdle runs act while no command runs in container and none starts in it,
// and the logs of those that ended were read (qits-5044), else answers why not
// (qits-4734): ByWork when it is for a command, not so when the look failed.
// Then the lease takes no new command for HoldMax, as one that is often busy
// would never be idle; nor does it during act. Only this lease's limit is
// held, and only around act. Each look after one that timed out has twice its
// time (LongerLooks).
func (e *Execs) WhenIdle(ctx context.Context, leaseID, container string, act func()) *ShrinkWait {
	l := e.limitOf(leaseID)
	starts := l.startsNow()
	busy := func(why string) *ShrinkWait {
		if l.hold(e.d.Now()) {
			e.log.Info(fmt.Sprintf("system-runner starts no command in lease %s for %d s at most, as its container is to be replaced: %s",
				leaseID, int(HoldMax/time.Second), why))
		}
		return &ShrinkWait{Why: why, ByWork: true}
	}
	if l.backedOff(e.d.Now()) {
		return &ShrinkWait{Why: "the last look into it timed out", Unanswered: true}
	}
	f := e.readWithin(ctx, l, leaseID, container, l.longer(e.look))
	if f.unread != nil {
		return &ShrinkWait{Why: "what runs in it could not be read: " + *f.unread, Unanswered: f.silent}
	}
	if len(f.runs) > 0 {
		return busy("exec " + f.runs[0].id + " runs in it")
	}
	if !l.lock.TryLock() {
		return busy("a command starts in it")
	}
	defer l.lock.Unlock()
	if l.startsNow() != starts {
		return busy("a command started in it")
	}
	if id := e.unreadLog(leaseID); id != "" {
		return busy("the log of exec " + id + " is not read yet")
	}
	if !l.settled(e.d.Now()) {
		return busy("a log was read just now")
	}
	l.replace(act)
	return nil
}

func (e *Execs) startsBy(n int) { e.mu.Lock(); e.starting += n; e.mu.Unlock() }

// Starting reports whether a START is under way, or may yet begin its command
// as docker did not answer it. Asked before Running, so that a start is seen by
// one of the two (qits-5199).
func (e *Execs) Starting() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.starting > 0 || e.d.Now().Before(e.late)
}

// Running is the commands that run in container, read there; marked when cut.
func (e *Execs) Running(ctx context.Context, container string, cut bool) ([]string, error) {
	mark := ""
	if cut {
		mark = "cut"
	}
	ran := e.d.Docker.RunWithin(ctx, e.execArgv(container, false, []string{"sh", "-c", Runs, "qits-exec", e.d.Base, mark}), e.look)
	var ids []string
	done := false
	for _, line := range linesOf(ran) {
		if id, ok := strings.CutPrefix(line, "runs "); ok {
			ids = append(ids, id)
		}
		done = done || line == "done"
	}
	if !ran.OK() || !done {
		return ids, fmt.Errorf("docker did not say: %s", ran.Detail())
	}
	return ids, nil
}

type run struct {
	id    string
	under *int64
}

type found struct {
	unread *string
	// silent: unread because docker gave no answer at all
	silent          bool
	left            string
	runs            []run
	need, unwritten int64
}

func (f found) byMemory(wanted int64) bool {
	return f.unread == nil && f.left == "" && f.need > 0 && f.need+ShrinkMargin > wanted
}

func (f found) waits(wanted int64, kept bool) *ShrinkWait {
	if f.unread != nil {
		return &ShrinkWait{Why: "what runs in it could not be read: " + *f.unread}
	}
	if f.left != "" {
		id, count, _ := strings.Cut(f.left, " ")
		return &ShrinkWait{Why: "cancelled exec " + id + " still has " + count + " process(es)"}
	}
	if f.byMemory(wanted) {
		return &ShrinkWait{Why: strconv.FormatInt(f.need, 10) + " bytes in use cannot be reclaimed"}
	}
	if kept {
		for _, r := range f.runs {
			if r.under == nil || *r.under > wanted {
				return &ShrinkWait{Why: "exec " + r.id + " started under a larger limit", ByWork: true}
			}
		}
	}
	return nil
}

func (e *Execs) read(ctx context.Context, l *limit, leaseID, container string) found {
	return e.readWithin(ctx, l, leaseID, container, e.look)
}

func (e *Execs) readWithin(ctx context.Context, l *limit, leaseID, container string, deadline time.Duration) found {
	ran := e.scriptWithin(ctx, l, leaseID, container, deadline, Shrink, e.d.Base, e.d.Cgroup)
	lines := linesOf(ran)
	done := false
	for _, line := range lines {
		done = done || line == "done"
	}
	if !ran.OK() || !done {
		why := names.Brief(ran.Detail())
		return found{unread: &why, silent: ran.TimedOut || runner.DockerSilent(ran.Detail())}
	}
	var f found
	for _, line := range lines {
		p := strings.Split(line, " ")
		switch {
		case p[0] == "left" && len(p) == 3 && f.left == "":
			f.left = p[1] + " " + p[2]
		case p[0] == "runs" && len(p) == 3:
			r := run{id: p[1]}
			if n, err := strconv.ParseInt(p[2], 10, 64); err == nil {
				r.under = &n
			}
			f.runs = append(f.runs, r)
		case p[0] == "need" && len(p) == 2:
			if n, err := strconv.ParseInt(p[1], 10, 64); err == nil {
				f.need = n
			}
		case p[0] == "unwritten" && len(p) == 2:
			if n, err := strconv.ParseInt(p[1], 10, 64); err == nil {
				f.unwritten = n
			}
		}
	}
	return f
}

func (e *Execs) write(ctx context.Context, l *limit, leaseID, container string) {
	where := e.d.Work
	if where == "" {
		where = names.WorkspaceTarget
		if entry, ok := e.entry(leaseID); ok && entry.Preparer() {
			where = protocol.PreparerWorkDir
		}
	}
	e.script(ctx, l, leaseID, container, Write, e.d.Base, where, "4")
}

// endLeftovers ends what ended commands left behind (2 s after TERM, 1 s
// after KILL), and says whether there was any; not when a command starts or
// started since starts.
func (e *Execs) endLeftovers(ctx context.Context, l *limit, starts int64, leaseID, container string) bool {
	if !l.lock.TryLock() {
		return false
	}
	if l.startsNow() != starts {
		l.lock.Unlock()
		return false
	}
	lines := linesOf(e.script(ctx, l, leaseID, container, Leftovers, e.d.Base, "2", "1"))
	l.lock.Unlock()
	var order []string
	ended := map[string]int{}
	for _, line := range lines {
		if id, ok := strings.CutPrefix(line, "ended "); ok {
			if ended[id] == 0 {
				order = append(order, id)
			}
			ended[id]++
		} else if n, ok := strings.CutPrefix(line, "stay "); ok {
			e.log.Warn(fmt.Sprintf("system-runner could not end %s process(es) left behind in lease %s", n, leaseID))
		}
	}
	for _, id := range order {
		e.log.Info(fmt.Sprintf("system-runner ended %d process(es) that exec %s left behind in lease %s: they kept its memory from going down", ended[id], id, leaseID))
	}
	return len(order) > 0
}

func (e *Execs) script(ctx context.Context, l *limit, leaseID, container, script string, args ...string) runner.DockerResult {
	return e.scriptWithin(ctx, l, leaseID, container, e.look, script, args...)
}

func (e *Execs) scriptWithin(ctx context.Context, l *limit, leaseID, container string, deadline time.Duration, script string,
	args ...string) runner.DockerResult {
	command := append([]string{"sh", "-c", script, "qits-exec"}, args...)
	ran := e.d.Docker.RunWithin(ctx, e.execArgv(container, false, command), deadline)
	if ran.TimedOut {
		e.log.Warn(fmt.Sprintf("system-runner's look into lease %s did not answer within %ds; the next one is in %ds",
			leaseID, int(deadline/time.Second), int(l.timedOut(e.d.Now())/time.Second)))
	} else {
		l.answered()
	}
	return ran
}

func linesOf(r runner.DockerResult) []string {
	var out []string
	for _, l := range strings.Split(r.Stdout, "\n") {
		out = append(out, strings.TrimSpace(l))
	}
	return out
}

// execArgv is docker exec [-i] <container> <command...>: -i only for a START,
// whose environment comes on stdin; no -t, and no value of the environment.
func (e *Execs) execArgv(container string, stdin bool, command []string) []string {
	argv := []string{e.d.Docker.Binary, "exec"}
	if stdin {
		argv = append(argv, "-i")
	}
	argv = append(argv, container)
	return append(argv, command...)
}

// ExecEnv is the environment to export and the container variables to unset.
type ExecEnv struct {
	Env   map[string]string
	Unset []string
}

// EnvOf is the environment a START feeds to the command: request.Env with the
// node mirror's live artifacts and git addresses in place of any registry
// variable the lease's spec or the command declares (qits-3545); a caller's
// own QITS_NODE_GOPROXY or QITS_NODE_GIT_URL is dropped, and either is unset
// while the mirror routes none. A lease with its own image builder gets the
// shared builder's registry tables of now (qits-3986).
func (e *Execs) EnvOf(r protocol.Exec, entry protocol.LeaseEntry) ExecEnv {
	artifacts, imageBuilder := e.policy(entry)
	if !artifacts.InEnvironment() {
		return ExecEnv{Env: r.Env}
	}
	var node map[string]string
	if e.d.NodeArtifacts != nil {
		node = e.d.NodeArtifacts(artifacts)
	}
	specEnv := map[string]string{}
	if entry.Spec != nil && entry.Spec.Env != nil {
		specEnv = entry.Spec.Env
	}
	env := map[string]string{}
	for k, v := range r.Env {
		if k == names.NodeGoproxy || k == names.NodeGitURL {
			continue
		}
		env[k] = v
	}
	for _, key := range names.ArtifactsVariables() {
		_, inSpec := specEnv[key]
		_, inEnv := env[key]
		if inSpec || inEnv {
			if v, ok := node[key]; ok {
				env[key] = v
			} else if !inEnv && inSpec {
				env[key] = specEnv[key]
			}
		}
	}
	var unset []string
	_, specGo := specEnv["GOPROXY"]
	_, envGo := env["GOPROXY"]
	if v, ok := node["GOPROXY"]; ok && (specGo || envGo) {
		env[names.NodeGoproxy] = v
	} else {
		unset = append(unset, names.NodeGoproxy)
	}
	if v, ok := node[names.NodeGitURL]; ok {
		env[names.NodeGitURL] = v
	} else {
		unset = append(unset, names.NodeGitURL)
	}
	if imageBuilder {
		delete(env, protocol.EnvReleaseBuildkitRegistryConfig)
		if e.d.BuilderRegistries != nil {
			if tables := e.d.BuilderRegistries(); tables != "" {
				env[protocol.EnvReleaseBuildkitRegistryConfig] = base64.StdEncoding.EncodeToString([]byte(tables))
			}
		}
	}
	return ExecEnv{Env: env, Unset: unset}
}

// StdinOf is what START reads on stdin, one ASCII line each, every value as
// base64 of its UTF-8 bytes: "@w <workdir>", "@a <argument>" per argument in
// order, "@u <key>" per variable to unset, then "KEY=<value>" per variable in
// key order ("@s KEY=<value>" for a secret one when secretFiles, qits-3510).
func StdinOf(env map[string]string, unset []string, workdir string, argv []string, secretFiles bool) string {
	var b strings.Builder
	b.WriteString("@w " + b64(workdir) + "\n")
	for _, a := range argv {
		b.WriteString("@a " + b64(a) + "\n")
	}
	for _, k := range unset {
		b.WriteString("@u " + k + "\n")
	}
	for _, k := range sortedKeys(env) {
		if secretFiles && IsSecret(k) {
			b.WriteString("@s ")
		}
		b.WriteString(k + "=" + b64(env[k]) + "\n")
	}
	return b.String()
}

func b64(v string) string { return base64.StdEncoding.EncodeToString([]byte(v)) }

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// SecretsOf is the values of env's secret variables that are long enough to redact.
func SecretsOf(env map[string]string) []string {
	var out []string
	for _, k := range sortedKeys(env) {
		if v := env[k]; utf8.RuneCountInString(v) >= MinSecret && IsSecret(k) {
			out = append(out, v)
		}
	}
	return out
}

// Retain keeps what is known of the commands of the leases in running alone:
// a command's log is redacted as long as its lease runs, and its secrets are
// forgotten when it ends; the watchers of the others are stopped.
func (e *Execs) Retain(running []string) {
	keep := map[string]bool{}
	for _, id := range running {
		keep[id] = true
	}
	lease := func(key string) string { l, _, _ := strings.Cut(key, "/"); return l }
	e.mu.Lock()
	defer e.mu.Unlock()
	for k := range e.secrets {
		if !keep[lease(k)] {
			delete(e.secrets, k)
		}
	}
	for k := range e.unread {
		if !keep[lease(k)] {
			delete(e.unread, k)
		}
	}
	for k := range e.limits {
		if !keep[k] {
			delete(e.limits, k)
		}
	}
	for k, cancel := range e.watchers {
		if !keep[lease(k)] {
			cancel()
			delete(e.watchers, k)
			delete(e.pids, k)
		}
	}
}

// Held is how many commands' secrets are held.
func (e *Execs) Held() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.secrets)
}

// Close stops every watcher.
func (e *Execs) Close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closed = true
	for k, cancel := range e.watchers {
		cancel()
		delete(e.watchers, k)
		delete(e.pids, k)
	}
}

// Watches reports whether pid is a watcher's docker exec, open for as long as
// its command runs: the slow-call log skips it (wiring.ExecWatchers).
func (e *Execs) Watches(pid int) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, p := range e.pids {
		if p == pid {
			return true
		}
	}
	return false
}

func (e *Execs) dir(execID string) string        { return e.d.Base + execID }
func (e *Execs) secretsDir(execID string) string { return e.d.Shm + execID }

func key2(leaseID, execID string) string { return leaseID + "/" + execID }

// noSuchExec: qits-system reads the "no exec " prefix as a log that is gone (qits-3969).
func (e *Execs) noSuchExec(r protocol.Exec) protocol.ExecResult {
	return result(r.RequestID, protocol.StatusNotFound, "no exec "+deref(r.ExecID)+" in lease "+r.LeaseID)
}

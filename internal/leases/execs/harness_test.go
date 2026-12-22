package execs

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/testexec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/containers"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Java: LeaseExecsTest and LeaseExecsBashTest. Commands in a lease with the
// real scripts: a "docker" that runs docker exec <container> <command...> as
// the command itself on this machine, and answers the container's inspect from
// a file. So START, STATES, PAGE and CANCEL run as they run in a container.
// Each test runs with dash and with bash as the container's sh.

const (
	target = "r1"
	l1     = "8273c743-e0bb-4d93-90d4-391aa10d9151"
	image  = "registry.example/qits/build-images/ci-slot:1"
	secret = "lease-token-0123456789"
	idle   = int64(128) << 20
)

// slots bounds how many suites run their shells at once: the host is shared.
var slots = make(chan struct{}, 4)

const dockerScript = `#!/bin/sh
if [ -f "@FAIL@" ]; then echo "docker broke" >&2; exit 1; fi
case "$1" in
  exec)
    shift
    u=default
    while :; do
      case "$1" in
        -i) shift ;;
        -u) u=$2; shift 2 ;;
        *) break ;;
      esac
    done
    shift
    printf '%s %s\n' "$u" "$*" >> "@CALLS@"
    # a node whose processes no signal ends: the scripts' kill is one that does nothing
    if [ -f "@IMMORTAL@" ]; then
      script=$3; shift 3
      set -- sh -c "kill() { :; }
$script" "$@"
    fi
    case "$*" in *"for id in"*) [ -f "@FAILSTATES@" ] && { echo "states broke" >&2; exit 1; } ;; esac
    case "$*" in *"/memory.stat"*) [ -f "@HANG@" ] && exec sleep 30 ;; esac
    exec env -i PATH="@BIN@:$PATH" "$@" ;;
  inspect) cat "@INSPECT@" 2>/dev/null; exit 0 ;;
esac
exit 0
`

type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) Enabled(context.Context, slog.Level) bool { return true }
func (l *logs) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	l.lines = append(l.lines, r.Level.String()+" "+r.Message)
	l.mu.Unlock()
	return nil
}
func (l *logs) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *logs) WithGroup(string) slog.Handler      { return l }
func (l *logs) has(fn func(string) bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.lines {
		if fn(s) {
			return true
		}
	}
	return false
}

type harness struct {
	t                                             *testing.T
	shell                                         string
	dir, base, work, inspect, fail, calls, failSt string
	shmRoot                                       string
	mu                                            sync.Mutex
	estate                                        map[string]protocol.LeaseEntry
	held                                          map[string]bool
	execs                                         *Execs
	log                                           *logs
	mine                                          []int
}

func shells(t *testing.T, fn func(t *testing.T, h *harness)) {
	if runtime.GOOS != "linux" {
		t.Skip("the scripts read /proc")
	}
	t.Parallel()
	for _, shell := range []string{"/bin/dash", "/bin/bash"} {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			if _, err := os.Stat(shell); err != nil {
				t.Skip(shell + " is not here")
			}
			slots <- struct{}{}
			defer func() { <-slots }()
			fn(t, newHarness(t, shell))
		})
	}
}

func (h *harness) docker(path string) *runner.Docker {
	return runner.NewFakeDocker(path, 20*time.Second, func(ctx context.Context, argv []string, deadline time.Duration) docker.Separated {
		return docker.RunSeparate(ctx, argv, nil, nil, deadline, docker.StdoutCap)
	})
}

func writeExec(t *testing.T, path, text string) {
	t.Helper()
	if err := testexec.Write(path, []byte(text), 0o700); err != nil {
		t.Fatal(err)
	}
}

func newHarness(t *testing.T, shell string) *harness {
	dir := t.TempDir()
	h := &harness{t: t, shell: shell, dir: dir, base: filepath.Join(dir, "x."), work: filepath.Join(dir, "work"),
		inspect: filepath.Join(dir, "inspect"), fail: filepath.Join(dir, "fail"), calls: filepath.Join(dir, "calls"),
		failSt: filepath.Join(dir, "fail-states"), estate: map[string]protocol.LeaseEntry{},
		held: map[string]bool{"rel-me": true, "rel-b": true}, log: &logs{}}
	must(t, os.MkdirAll(h.work, 0o755))
	bin := filepath.Join(dir, "bin")
	must(t, os.MkdirAll(bin, 0o755))
	must(t, os.Symlink(shell, filepath.Join(bin, "sh")))
	script := strings.NewReplacer("@FAIL@", h.fail, "@INSPECT@", h.inspect, "@CALLS@", h.calls, "@FAILSTATES@", h.failSt,
		"@IMMORTAL@", filepath.Join(dir, "immortal"), "@HANG@", filepath.Join(dir, "hang"), "@BIN@", bin).Replace(dockerScript)
	writeExec(t, filepath.Join(dir, "docker"), script)
	h.running(l1)
	h.estate[l1] = release(l1, nil)
	shm, err := os.MkdirTemp("/dev/shm", "qits-exec-test-")
	if err == nil {
		h.shmRoot = shm
		t.Cleanup(func() { _ = os.RemoveAll(shm) })
	}
	t.Cleanup(h.awaitDetachedShells)
	t.Cleanup(func() {
		for _, pid := range h.mine {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	h.execs = h.newExecs(filepath.Join(dir, "docker"), func(d *Deps) {})
	t.Cleanup(h.execs.Close)
	return h
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (h *harness) entry(id string) (protocol.LeaseEntry, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.estate[id]
	return e, ok
}

func (h *harness) put(e protocol.LeaseEntry) {
	h.mu.Lock()
	h.estate[e.LeaseID] = e
	h.mu.Unlock()
}

func policy(e protocol.LeaseEntry) (names.NodeArtifacts, bool) {
	if e.SlotType != protocol.SlotRelease {
		return names.ArtifactsSpec, false
	}
	builder := e.Spec != nil && e.Spec.Env[protocol.EnvReleaseImageBuilder] == protocol.ImageBuilderRootless
	return names.ArtifactsLeaseNetwork, builder
}

func (h *harness) newExecs(dockerPath string, with func(d *Deps)) *Execs {
	d := h.docker(dockerPath)
	deps := Deps{Docker: d, Names: names.New(target), Containers: containers.New(target, d, nil),
		Entry: h.entry, Bound: func(k string) bool { return h.held[k] }, Policy: policy,
		Log: slog.New(h.log), Base: h.base, Cgroup: filepath.Join(h.dir, "no-cgroup"), LookDeadline: 5 * time.Second}
	if h.shmRoot != "" {
		deps.Shm = filepath.Join(h.shmRoot, "x.")
	}
	with(&deps)
	return New(deps)
}

// awaitDetachedShells waits for each command's detached shell: it writes exit after the answer has
// gone, and the temp dir must not be deleted under it (qits-3671).
func (h *harness) awaitDetachedShells() {
	entries, _ := os.ReadDir(h.dir)
	for _, e := range entries {
		d := filepath.Join(h.dir, e.Name())
		if !strings.HasPrefix(e.Name(), "x.") {
			continue
		}
		if _, err := os.Stat(filepath.Join(d, "pid")); err != nil {
			continue
		}
		waitFor(func() bool { return exists(filepath.Join(d, "exit")) || !h.shellAlive(d) }, 20*time.Second)
	}
}

func (h *harness) shellAlive(d string) bool {
	b, err := os.ReadFile(filepath.Join(d, "pid"))
	if err != nil {
		return true
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return true
	}
	return alive(pid)
}

func alive(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	s := string(b)
	i := strings.LastIndex(s, ") ")
	return i < 0 || !(strings.HasPrefix(s[i+2:], "Z") || strings.HasPrefix(s[i+2:], "X"))
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func waitFor(cond func() bool, d time.Duration) bool {
	until := time.Now().Add(d)
	for !cond() {
		if time.Now().After(until) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
	return true
}

func (h *harness) await(cond func() bool) {
	h.t.Helper()
	if !waitFor(cond, 20*time.Second) {
		h.t.Fatal("not within 20 s")
	}
}

func (h *harness) ed(execID string) string { return h.base + execID }

func (h *harness) running(leaseID string) {
	h.writeFile(h.inspect, "c1|running|0|"+leaseID+"|RELEASE|h|m|false|null|0|net |1073741824\n")
}

func (h *harness) writeFile(p, text string) {
	h.t.Helper()
	must(h.t, os.WriteFile(p, []byte(text), 0o644))
}

func (h *harness) read(p string) string {
	h.t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		h.t.Fatal(err)
	}
	return string(b)
}

func release(leaseID string, role *string) protocol.LeaseEntry {
	return protocol.LeaseEntry{LeaseID: leaseID, SlotType: protocol.SlotRelease, Desired: protocol.DesiredRunning,
		Spec: &protocol.LeaseSpec{Image: image, Env: map[string]string{"QITS_TOKEN": secret}, User: ptr("1001"),
			Limits: protocol.Limits{Memory: ptr("1g")}},
		SpecHash: ptr("h"), WorkVolume: ptr("rel-r1"), Role: role}
}

func (h *harness) preparer() { h.put(release(l1, ptr(protocol.RolePreparer))) }

func opt(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

var reqSeq struct {
	sync.Mutex
	n int
}

func requestID() string {
	reqSeq.Lock()
	defer reqSeq.Unlock()
	reqSeq.n++
	return "req-" + strconv.Itoa(reqSeq.n)
}

type ask struct {
	op        protocol.ExecOp
	execID    string
	argv      []string
	env       map[string]string
	workdir   string
	offset    *int64
	workKey   string
	secretEnv *bool
	files     bool
	ids       []string
	lease     string
}

func (h *harness) askOn(x *Execs, a ask) protocol.ExecResult {
	lease := a.lease
	if lease == "" {
		lease = l1
	}
	if a.env == nil {
		a.env = map[string]string{}
	}
	if a.op == protocol.ExecLogPage && a.secretEnv == nil {
		a.secretEnv = ptr(false)
	}
	return x.Exec(context.Background(), protocol.Exec{RequestID: requestID(), Op: a.op, LeaseID: lease, ExecID: opt(a.execID),
		Argv: a.argv, Env: a.env, Workdir: opt(a.workdir), Offset: a.offset, WorkVolume: opt(a.workKey),
		SecretEnv: a.secretEnv, ExecIDs: a.ids, SecretFiles: a.files})
}

func (h *harness) ask(a ask) protocol.ExecResult { return h.askOn(h.execs, a) }

func (h *harness) states(ids ...string) protocol.ExecResult {
	return h.ask(ask{op: protocol.ExecStates, ids: ids})
}

// start is a command in the preparer for request rel-me, or in a request's lease.
func (h *harness) start(execID string, env map[string]string, argv ...string) protocol.ExecResult {
	e, _ := h.entry(l1)
	key := ""
	if e.Preparer() {
		key = "rel-me"
	}
	return h.ask(ask{op: protocol.ExecStart, execID: execID, argv: argv, env: env, workdir: h.work, workKey: key})
}

func (h *harness) startFiles(execID string, env map[string]string, argv ...string) protocol.ExecResult {
	return h.ask(ask{op: protocol.ExecStart, execID: execID, argv: argv, env: env, workdir: h.work, files: true})
}

func (h *harness) page(execID string, offset int64, secretEnv bool) protocol.ExecResult {
	return h.ask(ask{op: protocol.ExecLogPage, execID: execID, offset: &offset, secretEnv: &secretEnv})
}

func (h *harness) cancel(execID string) protocol.ExecResult {
	return h.ask(ask{op: protocol.ExecCancel, execID: execID})
}

func (h *harness) state(execID string) protocol.ExecReport {
	h.t.Helper()
	for _, r := range h.states(execID).Execs {
		if r.ExecID == execID {
			return r
		}
	}
	h.t.Fatalf("no %s", execID)
	return protocol.ExecReport{}
}

func (h *harness) awaitEnd(execID string) protocol.ExecReport {
	h.t.Helper()
	h.await(func() bool { return h.state(execID).State != protocol.ExecStateRunning })
	return h.state(execID)
}

func (h *harness) pidIn(file string) int {
	h.t.Helper()
	h.await(func() bool { b, _ := os.ReadFile(file); return len(strings.TrimSpace(string(b))) > 0 })
	pid, err := strconv.Atoi(strings.TrimSpace(h.read(file)))
	must(h.t, err)
	return pid
}

func (h *harness) mineIn(file string) int {
	pid := h.pidIn(file)
	h.mine = append(h.mine, pid)
	return pid
}

func stays(file string) string { return "echo $$ > " + file + "; exec sleep 300" }

// leaveBehind is a command that ends at once and leaves a process with no
// parent and a session of its own behind; how goes before its shell.
func (h *harness) leaveBehind(execID, how string) int {
	h.t.Helper()
	file := filepath.Join(h.dir, execID+"-left")
	h.start(execID, nil, "sh", "-c", "("+how+" setsid sh -c \"$1\" &)", "x", stays(file))
	pid := h.mineIn(file)
	if s := h.awaitEnd(execID).State; s != protocol.ExecStateExited {
		h.t.Fatal(s)
	}
	return pid
}

// using is a container whose memory in use, mib, cannot be reclaimed.
func (h *harness) using(mib int64) string {
	cg := filepath.Join(h.dir, "cgroup")
	must(h.t, os.MkdirAll(cg, 0o755))
	h.execs.d.Cgroup = cg
	h.writeFile(filepath.Join(cg, "memory.current"), strconv.FormatInt(mib<<20, 10)+"\n")
	h.writeFile(filepath.Join(cg, "memory.stat"), "inactive_file 0\nactive_file 0\n")
	return cg
}

func (h *harness) cgroup() string {
	cg := filepath.Join(h.dir, "cgroup")
	must(h.t, os.MkdirAll(cg, 0o755))
	h.execs.d.Cgroup = cg
	return cg
}

func memoryStat(h *harness, cg string, fileMiB, dirtyMiB int64) {
	h.writeFile(filepath.Join(cg, "memory.stat"), fmt.Sprintf(
		"anon 1\ninactive_file %d\nactive_file %d\nfile_dirty %d\nfile_writeback 0\nslab_reclaimable %d\n",
		(fileMiB-100)<<20, int64(100)<<20, dirtyMiB<<20, int64(20)<<20))
}

func (h *harness) looks() int {
	b, _ := os.ReadFile(h.calls)
	n := 0
	for _, l := range strings.Split(string(b), "\n") {
		if strings.Contains(l, `echo "need $need"`) {
			n++
		}
	}
	return n
}

func (h *harness) waits() string {
	w := h.execs.Look(context.Background(), l1, "c1", idle, false, false).Waits
	if w == nil {
		return ""
	}
	return w.Why
}

func (h *harness) heldShrinkOn(x *Execs, set *int) *ShrinkWait {
	return x.Set(l1, x.Look(context.Background(), l1, "c1", idle, true, false), func() { *set++ })
}

func (h *harness) clearing() string {
	w := h.execs.Look(context.Background(), l1, "c1", idle, true, true).Waits
	if w == nil {
		return ""
	}
	return w.Why
}

func perms(t *testing.T, p string) string {
	t.Helper()
	fi, err := os.Stat(p)
	must(t, err)
	return fi.Mode().Perm().String()[1:]
}

// processesHolding is every process of this user whose environment or command line holds value.
func processesHolding(value string) []string {
	var out []string
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		for _, part := range []string{"environ", "cmdline"} {
			b, err := os.ReadFile("/proc/" + e.Name() + "/" + part)
			if err == nil && strings.Contains(string(b), value) {
				out = append(out, e.Name()+"/"+part)
			}
		}
	}
	return out
}

func (h *harness) runScript(script string, args ...string) string {
	h.t.Helper()
	out, _ := exec.Command(h.shell, append([]string{"-c", script, "qits-exec"}, args...)...).Output()
	return string(out)
}

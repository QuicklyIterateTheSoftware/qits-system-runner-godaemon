package facts

import (
	"context"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/logging"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/otlp"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// What the leases area picks out of this one through leases.DepsOf: a change
// that breaks one fails the build instead of silently dropping kvm.
var (
	_ Facts                   = (*Area)(nil)
	_ leases.KVMDevices       = (*Area)(nil)
	_ interface{ KVM() bool } = (*Area)(nil)
	_ NodeRecorder            = (*otlp.Area)(nil)
)

const runnerID = "1a2b3c4d-0000-4000-8000-000000000001"

type fakeDocker struct {
	mu     sync.Mutex
	argvs  [][]string
	answer func(argv []string) docker.Separated
}

func (f *fakeDocker) run(_ context.Context, argv []string, _ time.Duration) docker.Separated {
	f.mu.Lock()
	f.argvs = append(f.argvs, argv)
	answer := f.answer
	f.mu.Unlock()
	if answer == nil {
		return docker.Separated{}
	}
	return answer(argv)
}

func envOf(tr *tree, f *fakeDocker) runner.Env {
	if f == nil {
		f = &fakeDocker{}
	}
	return runner.Env{
		Settings: settings.Settings{RunnerID: runnerID, StateDir: filepath.Join(tr.tmp, "state"), DockerBinary: "docker"},
		Runner: settings.Runner{Cgroup: settings.Cgroup{HostCgroup: tr.root, Vmstat: tr.vmstat},
			KernelLog: settings.KernelLog{}},
		Docker: runner.NewFakeDocker("docker", 30*time.Second, f.run),
		Log:    logging.Discard(),
	}
}

func TestTheListingIsPsOfThisRunnersLeaseContainersWithFullIds(t *testing.T) {
	argv, err := ListArgv(runner.NewFakeDocker("docker", time.Second, nil), runnerID)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"docker", "ps", "-a", "--filter", "label=qits.system.runner=" + runnerID,
		"--filter", "label=qits.system.runner.lease",
		"--format", `{{.ID}}|{{.State}}|{{.Label "qits.system.runner.lease"}}|{{.Label "qits.system.runner.slot-type"}}`,
		"--no-trunc"}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("%q", argv)
	}
}

func TestEnrichSamplesEveryListedLeaseAndAddsItsMemoryFactsToItsReport(t *testing.T) {
	tr := newTree(t)
	scope := tr.scope(id1)
	tr.events(scope, 1, 2)
	tr.peak(scope, 512*mib)
	f := &fakeDocker{answer: func([]string) docker.Separated {
		return docker.Separated{Stdout: id1 + "|running|l1|IMAGE_BUILD\n" + id2 + "|exited|l2|WORKSPACE\n"}
	}}
	a := New(envOf(tr, f), Options{})
	a.CgroupDriver("systemd")
	killed := true
	limit := int64(1 << 30)
	reports := a.Enrich(context.Background(), []protocol.LeaseReport{
		{LeaseID: "l1", State: protocol.LeaseRunning, MemoryLimitBytes: &limit},
		{LeaseID: "l2", State: protocol.LeaseExited, OOMKilled: &killed},
		{LeaseID: "l3", State: protocol.LeaseStarting},
	})
	eq(t, []any{reports[0].OOMKills, reports[0].OOMEvents, reports[0].MemoryPeakBytes}, []any{i64(2), i64(1), i64(512 * mib)})
	eq(t, reports[0].MemoryLimitBytes, &limit, "docker's limit, as the look read it")
	eq(t, reports[1].OOMKilled, &killed, "docker's OOMKilled, as the look read it")
	eq(t, []any{reports[1].OOMKills, reports[2].OOMKills}, []any{(*int64)(nil), (*int64)(nil)})
	eq(t, len(f.argvs), 1)
	if node := a.NodeMemory(context.Background()); node == nil || *node.KernelOOMKills != 297 {
		t.Fatalf("%s", show(node))
	}

	// a listing docker did not answer samples nothing: the last samples stand
	f.answer = func([]string) docker.Separated { return docker.Separated{ExitCode: 1, StderrTail: "Cannot connect"} }
	tr.events(scope, 9, 9)
	reports = a.Enrich(context.Background(), []protocol.LeaseReport{{LeaseID: "l1", State: protocol.LeaseRunning}})
	eq(t, reports[0].OOMKills, i64(2))
}

type fakeFS struct {
	exists, char, writable bool
	gid                    int
	fail                   bool
}

func (f fakeFS) Exists(string) bool { return f.exists }
func (f fakeFS) CharacterDevice(string) (bool, error) {
	if f.fail {
		return false, errFake
	}
	return f.char, nil
}
func (f fakeFS) GID(string) (int, error) { return f.gid, nil }
func (f fakeFS) OpenReadWrite(string) error {
	if !f.writable {
		return errFake
	}
	return nil
}

type fakeErr string

func (e fakeErr) Error() string { return string(e) }

const errFake = fakeErr("permission denied")

// Java: KvmProbeTest.
func TestTheKVMProbe(t *testing.T) {
	d, ok := ProbeOf(KVMDevicePath, fakeFS{exists: true, char: true, writable: true, gid: 994})()
	eq(t, []any{d, ok}, []any{KVMDevice{Path: "/dev/kvm", GID: 994}, true}, "a character device that opens read-write")
	for name, fs := range map[string]fakeFS{
		"no device":                 {exists: false, char: true, writable: true},
		"not a character device":    {exists: true, char: false, writable: true},
		"cannot open it read-write": {exists: true, char: true, writable: false},
		"a read that fails":         {exists: true, fail: true},
	} {
		if _, ok := ProbeOf(KVMDevicePath, fs)(); ok {
			t.Errorf("%s is kvm", name)
		}
	}
	// the real filesystem tells a character device from a file and from nothing
	if d, ok := ProbeOf("/dev/null", RealFilesystem)(); !ok || d.Path != "/dev/null" {
		t.Fatalf("/dev/null is a usable character device: %v %v", d, ok)
	}
	tr := newTree(t)
	if _, ok := ProbeOf(tr.write(filepath.Join(tr.tmp, "kvm"), ""), RealFilesystem)(); ok {
		t.Fatal("a file is no kvm")
	}
	if _, ok := ProbeOf(filepath.Join(tr.tmp, "absent"), RealFilesystem)(); ok {
		t.Fatal("nothing is no kvm")
	}
}

func TestTheLeasesGetTheProbedDeviceThroughDepsOf(t *testing.T) {
	tr := newTree(t)
	a := New(envOf(tr, nil), Options{KVM: ProbeOf(KVMDevicePath, fakeFS{exists: true, char: true, writable: true, gid: 994})})
	deps := leases.DepsOf(a)
	if deps.KVM == nil {
		t.Fatal("no kvm port picked out")
	}
	if d := deps.KVM(); d == nil || d.Path != "/dev/kvm" || d.GID != 994 {
		t.Fatalf("%+v", d)
	}
	if !a.KVM() {
		t.Fatal("the Hello's capability")
	}
	none := New(envOf(tr, nil), Options{KVM: NoKVM})
	if none.KVM() || leases.DepsOf(none).KVM() != nil {
		t.Fatal("no kvm is none")
	}
}

type recorder struct {
	mu       sync.Mutex
	service  string
	resource []otlp.Attr
	shipped  []otlp.NodeRecord
}

func (r *recorder) NodeRecords(serviceName string, resource []otlp.Attr) (otlp.Records, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.service, r.resource = serviceName, resource
	return r, nil
}

func (r *recorder) Ship(rec otlp.NodeRecord) {
	r.mu.Lock()
	r.shipped = append(r.shipped, rec)
	r.mu.Unlock()
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.shipped)
}

func TestStartShipsTheDockerEventsUnderTheTargetsBucketOnItsOwnGoroutineAndStopEndsIt(t *testing.T) {
	tr := newTree(t)
	rec := &recorder{}
	streamed := make(chan []string, 4)
	stream := func(ctx context.Context, argv []string, _ time.Duration, line func(string)) docker.Result {
		streamed <- argv
		line(eventLine(nowNanos, "start", cid, "postgres", "postgres:17", "", ""))
		<-ctx.Done() // held open until the stop
		return docker.Result{ExitCode: -1}
	}
	a := New(envOf(tr, nil), Options{Records: rec, Stream: stream})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		a.Start(ctx) // must not block on the stream
		a.Start(ctx) // once only
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Start blocked")
	}
	<-streamed
	cancel() // a session's context ending stops nothing: the readers are the node's
	deadline := time.Now().Add(5 * time.Second)
	for rec.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	eq(t, rec.service, "qits-target-"+runnerID)
	eq(t, rec.resource, []otlp.Attr{{Key: "qits.target.id", Value: runnerID}})
	eq(t, rec.count(), 1)
	select {
	case <-streamed:
		t.Fatal("one stream at a time")
	default:
	}
	stopped := make(chan struct{})
	go func() { a.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not end the stream")
	}
}

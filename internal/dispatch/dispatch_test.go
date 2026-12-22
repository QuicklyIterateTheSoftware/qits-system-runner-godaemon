package dispatch

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"
	"qits.wohlben.eu/qits-system-golib/protocol/goldenframes"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/buildplane"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/edge"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/facts"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/housekeeping"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/logging"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/session"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/signin"
)

// fakeSession records what the dispatcher sends and holds.
type fakeSession struct {
	mu    sync.Mutex
	sent  []protocol.Frame
	held  []runner.LeaseID
	frame chan protocol.Frame
}

func newFakeSession() *fakeSession { return &fakeSession{frame: make(chan protocol.Frame, 256)} }

func (s *fakeSession) Send(_ context.Context, f protocol.Frame) error {
	s.mu.Lock()
	s.sent = append(s.sent, f)
	s.mu.Unlock()
	s.frame <- f
	return nil
}
func (s *fakeSession) Taken(id runner.LeaseID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Contains(s.held, id) {
		s.held = append(s.held, id)
	}
}
func (s *fakeSession) Released(id runner.LeaseID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held = slices.DeleteFunc(s.held, func(h runner.LeaseID) bool { return h == id })
}
func (s *fakeSession) Held() []runner.LeaseID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.held)
}
func (s *fakeSession) Quarantined() bool                      { return false }
func (s *fakeSession) Connected() bool                        { return true }
func (s *fakeSession) Bearer(context.Context) (string, error) { return "b", nil }

// event is one call the fake leases area saw, with its time.
type event struct {
	what string
	id   string
	at   time.Time
}

// slowLeases blocks Converge of lease A until released; everything else is instant.
type slowLeases struct {
	leases.Stub
	mu       sync.Mutex
	events   []event
	releaseA chan struct{}
	slowID   string
}

func (l *slowLeases) record(what, id string) {
	l.mu.Lock()
	l.events = append(l.events, event{what, id, time.Now()})
	l.mu.Unlock()
}

func (l *slowLeases) Running(context.Context) ([]runner.LeaseID, error)      { return nil, nil }
func (l *slowLeases) OnAck(context.Context, protocol.Ack) error              { return nil }
func (l *slowLeases) Estate(context.Context, protocol.Estate) error          { return nil }
func (l *slowLeases) HoldWorkVolumes(context.Context, protocol.Estate) error { return nil }
func (l *slowLeases) Look(context.Context) (leases.Look, error)              { return leases.Look{}, nil }
func (l *slowLeases) Converge(_ context.Context, e protocol.LeaseEntry, _ protocol.SlotImages) leases.Outcome {
	what := "converge"
	if e.Memory != nil {
		what = "memory " + *e.Memory
	}
	l.record(what+" start", e.LeaseID)
	if e.LeaseID == l.slowID {
		<-l.releaseA // the 47 s volume create
	}
	l.record(what+" done", e.LeaseID)
	return leases.Outcome{State: protocol.LeaseRunning, Running: true}
}
func (l *slowLeases) Remove(_ context.Context, id runner.LeaseID) leases.Outcome {
	l.record("remove", string(id))
	return leases.Outcome{State: protocol.LeaseEnded}
}
func (l *slowLeases) Exec(_ context.Context, r protocol.Exec) protocol.ExecResult {
	l.record("exec "+r.RequestID, r.LeaseID)
	return protocol.ExecResult{RequestID: r.RequestID, Status: protocol.StatusOK}
}

func (l *slowLeases) seen(what, id string) (time.Time, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.events {
		if e.what == what && e.id == id {
			return e.at, true
		}
	}
	return time.Time{}, false
}

func (l *slowLeases) order(id string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, e := range l.events {
		if e.id == id {
			out = append(out, e.what)
		}
	}
	return out
}

func fakeDocker() *runner.Docker {
	return runner.NewFakeDocker("docker", time.Second, func(context.Context, []string, time.Duration) docker.Separated {
		return docker.Separated{ExitCode: 0, Stdout: "29.1.0"}
	})
}

func newDispatcher(t *testing.T, l leases.Leases) (*Dispatcher, *fakeSession) {
	return newDispatcherWith(t, func(runner.Env) leases.Leases { return l })
}

func newDispatcherWith(t *testing.T, mk func(runner.Env) leases.Leases) (*Dispatcher, *fakeSession) {
	t.Helper()
	s := newFakeSession()
	env := runner.Env{Settings: settings.Settings{RunnerID: "abc12345", Slots: 4, DockerTimeout: time.Second},
		Docker: fakeDocker(), Log: logging.Discard(), Session: s, Version: "dev"}
	a := Areas{
		Leases: mk(env), Housekeeping: housekeeping.NewStub(env, nil), BuildPlane: buildplane.NewStub(env),
		NodeMirror: nodemirror.NewStub(env), Edge: edge.NewStub(env), SignIns: signin.NewStub(env), Facts: facts.NewStub(env),
	}
	d := New(context.Background(), env, a, Timing{})
	if err := d.RegisterHealthChecks(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		d.Close(ctx)
	})
	return d, s
}

func entry(id string, memory *string) protocol.LeaseEntry {
	return protocol.LeaseEntry{LeaseID: id, SlotType: protocol.SlotWorkspace, Desired: protocol.DesiredRunning,
		Spec: &protocol.LeaseSpec{Image: "img"}, SpecHash: protocol.Ptr("h1"), Memory: memory}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal(what)
}

// A slow docker operation on lease A never delays lease B's memory change or
// exec, and two operations on A keep their order.
func TestEachLeaseConvergesIndependently(t *testing.T) {
	l := &slowLeases{releaseA: make(chan struct{}), slowID: "lease-a"}
	d, s := newDispatcher(t, l)
	ctx := context.Background()
	d.OnSessionStart(ctx, s, nil)
	d.OnAck(ctx, protocol.Ack{CapabilityVersion: 1, Slots: 4}, s)

	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("lease-a", nil), entry("lease-b", nil)}}, s)
	waitFor(t, "lease A's slow create started", func() bool { _, ok := l.seen("converge start", "lease-a"); return ok })
	waitFor(t, "lease B converged beside it", func() bool { _, ok := l.seen("converge done", "lease-b"); return ok })

	// While A's create still runs: B's memory change, B's exec, and two execs on A.
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("lease-a", nil), entry("lease-b", protocol.Ptr("8g"))}}, s)
	d.OnFrame(ctx, protocol.Exec{RequestID: "b1", Op: protocol.ExecStates, LeaseID: "lease-b"}, s)
	d.OnFrame(ctx, protocol.Exec{RequestID: "a1", Op: protocol.ExecStates, LeaseID: "lease-a"}, s)
	d.OnFrame(ctx, protocol.Exec{RequestID: "a2", Op: protocol.ExecStates, LeaseID: "lease-a"}, s)
	waitFor(t, "B's memory change was applied while A was busy", func() bool { _, ok := l.seen("memory 8g done", "lease-b"); return ok })
	waitFor(t, "B's exec was answered while A was busy", func() bool { _, ok := l.seen("exec b1", "lease-b"); return ok })
	if _, done := l.seen("converge done", "lease-a"); done {
		t.Fatal("A finished early; the test proves nothing")
	}

	// A third estate drops A: its removal must wait behind its own create.
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("lease-b", protocol.Ptr("8g"))}}, s)
	time.Sleep(50 * time.Millisecond)
	if _, removed := l.seen("remove", "lease-a"); removed {
		t.Fatal("A's removal overtook its create")
	}
	close(l.releaseA)
	waitFor(t, "A removed", func() bool { _, ok := l.seen("remove", "lease-a"); return ok })
	order := l.order("lease-a")
	convergeAt := slices.Index(order, "converge done")
	removeAt := slices.Index(order, "remove")
	a1, a2 := slices.Index(order, "exec a1"), slices.Index(order, "exec a2")
	if convergeAt < 0 || removeAt < convergeAt || a1 < 0 || a2 < a1 {
		t.Fatalf("lease A's order: %v", order)
	}
	waitFor(t, "A's slot released", func() bool { return !slices.Contains(s.Held(), "lease-a") && slices.Contains(s.Held(), "lease-b") })
}

func TestAnInventoryIsReportedWhileALeaseIsStillConverging(t *testing.T) {
	l := &slowLeases{releaseA: make(chan struct{}), slowID: "lease-a"}
	defer close(l.releaseA)
	d, s := newDispatcher(t, l)
	ctx := context.Background()
	d.OnSessionStart(ctx, s, nil)
	d.OnAck(ctx, protocol.Ack{CapabilityVersion: 1, Slots: 4}, s)
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("lease-a", nil)}}, s)
	waitFor(t, "an inventory with A starting", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, f := range s.sent {
			if inv, ok := f.(protocol.Inventory); ok && len(inv.Leases) == 1 && inv.Leases[0].State == protocol.LeaseStarting {
				return true
			}
		}
		return false
	})
}

func TestTheStubsReportNotPortedCleanly(t *testing.T) {
	d, s := newDispatcherWith(t, func(env runner.Env) leases.Leases { return leases.NewStub(env) })
	ctx := context.Background()
	d.OnSessionStart(ctx, s, nil)
	d.OnAck(ctx, protocol.Ack{CapabilityVersion: 1, Slots: 1}, s)
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("lease-a", nil)}}, s)
	d.OnFrame(ctx, protocol.Exec{RequestID: "6f1c0b8e-2a4d-4d6b-9c1e-0a1b2c3d4e5f", Op: protocol.ExecStates, LeaseID: "lease-a"}, s)
	d.OnFrame(ctx, protocol.Docker{RequestID: "7a2d1c9f-3b5e-4e7c-8d2f-1b2c3d4e5f60", Op: protocol.DockerListContainers}, s)
	d.OnFrame(ctx, protocol.SignIn{SignInID: "s1", Harness: "claude"}, s)
	d.OnFrame(ctx, protocol.HealthCheck{RequestID: protocol.Ptr("h1")}, s)
	var exec, dock, sign, healthy, failedLease bool
	waitFor(t, "every frame answered", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, f := range s.sent {
			switch m := f.(type) {
			case protocol.ExecResult:
				exec = m.Status == protocol.StatusFailed
			case protocol.DockerResult:
				dock = m.Status == protocol.StatusFailed
			case protocol.SignInProgress:
				sign = m.State == protocol.SignInFailed
			case protocol.HealthChecked:
				healthy = len(m.Checks) == 8
			case protocol.Inventory:
				for _, r := range m.Leases {
					if r.State == protocol.LeaseFailed && r.Detail != nil {
						failedLease = true
					}
				}
			}
		}
		return exec && dock && sign && healthy && failedLease
	})
	for _, f := range s.sent {
		if _, err := protocol.Encode(f); err != nil {
			t.Fatalf("%T does not encode: %v", f, err)
		}
	}
}

func TestTheHealthChecksAreTheJavasInTheJavasOrder(t *testing.T) {
	d, _ := newDispatcher(t, &slowLeases{})
	want := []string{"docker", "nodeInventory", "login", "session", "buildkit", "network", "resolvers", "nodeMirror"}
	if !slices.Equal(d.HealthCheckNames(), want) {
		t.Fatal(d.HealthCheckNames())
	}
}

func TestADecommissioningTargetRefusesDockerAndExec(t *testing.T) {
	d, s := newDispatcher(t, &slowLeases{})
	ctx := context.Background()
	d.OnDecommission(ctx, s)
	d.OnFrame(ctx, protocol.Docker{RequestID: "7a2d1c9f-3b5e-4e7c-8d2f-1b2c3d4e5f60", Op: protocol.DockerListContainers}, s)
	d.OnFrame(ctx, protocol.Exec{RequestID: "6f1c0b8e-2a4d-4d6b-9c1e-0a1b2c3d4e5f", Op: protocol.ExecStates, LeaseID: "x"}, s)
	r1, r2 := <-s.frame, <-s.frame
	if r1.(protocol.DockerResult).Status != protocol.StatusRefused || r2.(protocol.ExecResult).Status != protocol.StatusRefused {
		t.Fatal(r1, r2)
	}
}

func TestEveryDomainGoldenFrameIsDispatchedWithoutPanic(t *testing.T) {
	d, s := newDispatcher(t, &slowLeases{releaseA: make(chan struct{})})
	ctx := context.Background()
	d.OnSessionStart(ctx, s, nil)
	d.OnAck(ctx, protocol.Ack{CapabilityVersion: 1, Slots: 1}, s)
	for _, name := range goldenframes.Names() {
		raw, _ := goldenframes.Frame(name)
		f, err := protocol.Decode(raw)
		if err != nil {
			t.Fatal(name, err)
		}
		d.OnFrame(ctx, f, s)
	}
	caps := d.Capabilities(ctx, session.HostFacts{Docker: true, Arch: "amd64", OS: "linux"})
	if *caps.CredentialVolume != "qits-system-runner-dot-claude-abc12345" || !caps.Buildkit || !caps.ReleaseIsolation {
		t.Fatalf("%+v", caps)
	}
}

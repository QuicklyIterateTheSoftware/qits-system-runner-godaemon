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
	running  map[string]bool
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

// Look reports every lease whose Converge returned as RUNNING, as docker would.
func (l *slowLeases) Look(context.Context) (leases.Look, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var look leases.Look
	for id := range l.running {
		look.Leases = append(look.Leases, protocol.LeaseReport{LeaseID: id, State: protocol.LeaseRunning})
	}
	return look, nil
}

func (l *slowLeases) setRunning(id string, running bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.running == nil {
		l.running = map[string]bool{}
	}
	if running {
		l.running[id] = true
	} else {
		delete(l.running, id)
	}
}
func (l *slowLeases) Converge(_ context.Context, e protocol.LeaseEntry, _ protocol.SlotImages) leases.Outcome {
	what := "converge"
	if e.Memory != nil {
		what = "memory " + *e.Memory
	}
	l.record(what+" start", e.LeaseID)
	if e.LeaseID == l.slowID {
		<-l.releaseA // the 47 s volume create
	}
	l.setRunning(e.LeaseID, true)
	l.record(what+" done", e.LeaseID)
	return leases.Outcome{State: protocol.LeaseRunning, Running: true}
}
func (l *slowLeases) Remove(_ context.Context, id runner.LeaseID) leases.Outcome {
	l.setRunning(string(id), false)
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
	return newDispatcherAreas(t, mk, nil)
}

func newDispatcherAreas(t *testing.T, mk func(runner.Env) leases.Leases, tweak func(*Areas)) (*Dispatcher, *fakeSession) {
	t.Helper()
	s := newFakeSession()
	env := runner.Env{Settings: settings.Settings{RunnerID: "abc12345", Slots: 4, DockerTimeout: time.Second},
		Docker: fakeDocker(), Log: logging.Discard(), Session: s, Version: "dev"}
	a := Areas{
		Leases: mk(env), Housekeeping: housekeeping.NewStub(env, nil), BuildPlane: buildplane.NewStub(env),
		NodeMirror: nodemirror.NewStub(env), Edge: edge.NewStub(env), SignIns: signin.NewStub(env), Facts: facts.NewStub(env),
	}
	if tweak != nil {
		tweak(&a)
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
	if *caps.CredentialVolume != "qits-system-runner-dot-claude-abc12345" || !caps.Buildkit || !caps.ReleaseIsolation || !caps.RenewsSignIn {
		t.Fatalf("%+v", caps)
	}
}

// scriptedLeases answers Converge and Look as a test says.
type scriptedLeases struct {
	leases.Stub
	mu      sync.Mutex
	outcome leases.Outcome
	reports []protocol.LeaseReport
	stopped bool
	calls   []string
}

func (l *scriptedLeases) Running(context.Context) ([]runner.LeaseID, error)      { return nil, nil }
func (l *scriptedLeases) OnAck(context.Context, protocol.Ack) error              { return nil }
func (l *scriptedLeases) Estate(context.Context, protocol.Estate) error          { return nil }
func (l *scriptedLeases) HoldWorkVolumes(context.Context, protocol.Estate) error { return nil }
func (l *scriptedLeases) Converge(context.Context, protocol.LeaseEntry, protocol.SlotImages) leases.Outcome {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.outcome
}
func (l *scriptedLeases) Look(context.Context) (leases.Look, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return leases.Look{Leases: slices.Clone(l.reports)}, nil
}
func (l *scriptedLeases) StopAll(context.Context) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, "leases stopped")
}
func (l *scriptedLeases) set(o leases.Outcome, reports ...protocol.LeaseReport) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.outcome, l.reports = o, reports
}

func lastInventory(s *fakeSession) (protocol.Inventory, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.sent) - 1; i >= 0; i-- {
		if inv, ok := s.sent[i].(protocol.Inventory); ok {
			return inv, true
		}
	}
	return protocol.Inventory{}, false
}

// A convergence docker did not answer for releases no slot: the look decides
// from what docker lists, and a container docker did not answer an inspect of
// is listed as last known (qits-4383). Java: EstateReconcileTest
// .aRestartWhileDockerAnswersNothingFailsNoRunningLease (the dispatcher's part).
func TestASilentConvergenceKeepsTheSlotUntilDockerListsTheLeaseGone(t *testing.T) {
	l := &scriptedLeases{}
	l.set(leases.Outcome{State: protocol.LeaseRunning, Running: true},
		protocol.LeaseReport{LeaseID: "lease-a", State: protocol.LeaseRunning})
	d, s := newDispatcher(t, l)
	ctx := context.Background()
	d.OnSessionStart(ctx, s, nil)
	d.OnAck(ctx, protocol.Ack{CapabilityVersion: 1, Slots: 4}, s)
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("lease-a", nil)}}, s)
	waitFor(t, "lease A held", func() bool { return slices.Contains(s.Held(), "lease-a") })

	why := "waits for docker: docker inspect did not answer within 10s"
	l.set(leases.Outcome{State: protocol.LeaseStarting, Detail: &why, Silent: true},
		protocol.LeaseReport{LeaseID: "lease-a", State: protocol.LeaseRunning})
	d.Kick("lease-a")
	<-d.lanes.Barrier([]string{LeaseLane("lease-a")})
	<-d.lanes.Barrier([]string{laneReport})
	if !slices.Contains(s.Held(), "lease-a") {
		t.Fatal("a convergence docker did not answer for released the slot")
	}

	l.set(leases.Outcome{State: protocol.LeaseStarting, Detail: &why, Silent: true})
	d.Report(false)
	waitFor(t, "the slot released once docker lists no container", func() bool { return !slices.Contains(s.Held(), "lease-a") })
}

// A convergence docker answered that the lease does not run releases its slot at once.
func TestAnAnsweredConvergenceThatDoesNotRunReleasesTheSlot(t *testing.T) {
	l := &scriptedLeases{}
	l.set(leases.Outcome{State: protocol.LeaseRunning, Running: true},
		protocol.LeaseReport{LeaseID: "lease-a", State: protocol.LeaseRunning})
	d, s := newDispatcher(t, l)
	ctx := context.Background()
	d.OnSessionStart(ctx, s, nil)
	d.OnAck(ctx, protocol.Ack{CapabilityVersion: 1, Slots: 4}, s)
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("lease-a", nil)}}, s)
	waitFor(t, "lease A held", func() bool { return slices.Contains(s.Held(), "lease-a") })
	why := "no such image"
	l.set(leases.Outcome{State: protocol.LeaseFailed, Failed: true, Detail: &why},
		protocol.LeaseReport{LeaseID: "lease-a", State: protocol.LeaseRunning})
	d.Kick("lease-a")
	waitFor(t, "the slot released", func() bool { return !slices.Contains(s.Held(), "lease-a") })
}

// A held lease docker no longer lists as running is released by the look, as
// one that exited by itself. Java: SystemRunnerDomain.look.
func TestAHeldLeaseThatExitedIsReleasedByTheLook(t *testing.T) {
	l := &scriptedLeases{}
	l.set(leases.Outcome{State: protocol.LeaseRunning, Running: true},
		protocol.LeaseReport{LeaseID: "lease-a", State: protocol.LeaseRunning})
	d, s := newDispatcher(t, l)
	ctx := context.Background()
	d.OnSessionStart(ctx, s, nil)
	d.OnAck(ctx, protocol.Ack{CapabilityVersion: 1, Slots: 4}, s)
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("lease-a", nil)}}, s)
	waitFor(t, "lease A held", func() bool { return slices.Contains(s.Held(), "lease-a") })
	l.set(leases.Outcome{State: protocol.LeaseRunning, Running: true},
		protocol.LeaseReport{LeaseID: "lease-a", State: protocol.LeaseExited, ExitCode: protocol.Ptr(0)})
	d.Report(false)
	waitFor(t, "the slot released", func() bool { return !slices.Contains(s.Held(), "lease-a") })
	waitFor(t, "the exit reported", func() bool {
		inv, ok := lastInventory(s)
		return ok && len(inv.Leases) == 1 && inv.Leases[0].State == protocol.LeaseExited
	})
}

// A container docker lists as made and not started is reported STARTING with
// the reason the convergence gave (qits-4383).
func TestAStartingContainerIsReportedWithTheReasonItWaits(t *testing.T) {
	l := &scriptedLeases{}
	why := "waits for docker: docker start did not answer within 120s"
	l.set(leases.Outcome{State: protocol.LeaseStarting, Detail: &why, Silent: true},
		protocol.LeaseReport{LeaseID: "lease-a", State: protocol.LeaseStarting})
	d, s := newDispatcher(t, l)
	ctx := context.Background()
	d.OnSessionStart(ctx, s, nil)
	d.OnAck(ctx, protocol.Ack{CapabilityVersion: 1, Slots: 4}, s)
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("lease-a", nil)}}, s)
	waitFor(t, "STARTING with its reason", func() bool {
		inv, ok := lastInventory(s)
		return ok && len(inv.Leases) == 1 && inv.Leases[0].State == protocol.LeaseStarting &&
			inv.Leases[0].Detail != nil && *inv.Leases[0].Detail == why
	})
}

// leavingEdge records when the node left the private network.
type leavingEdge struct {
	edge.Stub
	l *scriptedLeases
}

func (e *leavingEdge) LeaveNetwork(context.Context) {
	e.l.mu.Lock()
	defer e.l.mu.Unlock()
	e.l.calls = append(e.l.calls, "left the network")
}

// A deleted target's runner takes its node off the private network, after its
// leases stopped (qits-4390). Java: EstateReconcileTest.aDecommissionReachesTheNodesTunnel.
func TestADecommissionTakesTheNodeOffThePrivateNetworkLast(t *testing.T) {
	l := &scriptedLeases{}
	s := newFakeSession()
	env := runner.Env{Settings: settings.Settings{RunnerID: "abc12345", Slots: 4, DockerTimeout: time.Second},
		Docker: fakeDocker(), Log: logging.Discard(), Session: s, Version: "dev"}
	d := New(context.Background(), env, Areas{
		Leases: l, Housekeeping: housekeeping.NewStub(env, nil), BuildPlane: buildplane.NewStub(env),
		NodeMirror: nodemirror.NewStub(env), Edge: &leavingEdge{l: l}, SignIns: signin.NewStub(env), Facts: facts.NewStub(env),
	}, Timing{})
	d.OnDecommission(context.Background(), s)
	if !slices.Equal(l.calls, []string{"leases stopped", "left the network"}) {
		t.Fatal(l.calls)
	}
}

// The settled mark of a lease that ended goes with the next look; that of a
// lease still listed stays, for the look's race guard.
func TestTheSettledMarkOfADroppedLeaseIsForgotten(t *testing.T) {
	l := &slowLeases{releaseA: make(chan struct{})}
	d, s := newDispatcher(t, l)
	ctx := context.Background()
	d.OnSessionStart(ctx, s, nil)
	d.OnAck(ctx, protocol.Ack{CapabilityVersion: 1, Slots: 4}, s)
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("lease-a", nil), entry("lease-b", nil)}}, s)
	waitFor(t, "both held", func() bool { return len(s.Held()) == 2 })
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("lease-b", nil)}}, s)
	waitFor(t, "A removed", func() bool { _, ok := l.seen("remove", "lease-a"); return ok })
	settled := func(id runner.LeaseID) bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		_, ok := d.settled[id]
		return ok
	}
	waitFor(t, "A's mark forgotten", func() bool {
		d.Report(false)
		<-d.lanes.Barrier([]string{laneReport})
		return !settled("lease-a")
	})
	if !settled("lease-b") {
		t.Fatal("a listed lease's mark went")
	}
}

// gatedLook is scriptedLeases whose Look, once gated, reads docker, signals
// that it began and waits to be let go before it answers what it read.
type gatedLook struct {
	*scriptedLeases
	gate   chan struct{}
	inLook chan struct{}
}

func (l *gatedLook) Look(ctx context.Context) (leases.Look, error) {
	look, err := l.scriptedLeases.Look(ctx)
	l.mu.Lock()
	gate := l.gate
	l.mu.Unlock()
	if gate != nil {
		l.inLook <- struct{}{}
		<-gate
	}
	return look, err
}

// The race guard the settled marks are kept for, and pruned around: a look
// that began before a lease's convergence ended does not release that lease's
// slot, though the look saw it not running.
func TestALookThatBeganBeforeAConvergenceDoesNotReleaseItsSlot(t *testing.T) {
	l := &gatedLook{scriptedLeases: &scriptedLeases{}, inLook: make(chan struct{}, 1)}
	l.set(leases.Outcome{State: protocol.LeaseRunning, Running: true},
		protocol.LeaseReport{LeaseID: "lease-a", State: protocol.LeaseRunning})
	d, s := newDispatcher(t, l)
	ctx := context.Background()
	d.OnSessionStart(ctx, s, nil)
	d.OnAck(ctx, protocol.Ack{CapabilityVersion: 1, Slots: 4}, s)
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("lease-a", nil)}}, s)
	waitFor(t, "lease A held", func() bool { return slices.Contains(s.Held(), "lease-a") })
	<-d.lanes.Barrier([]string{laneReport, LeaseLane("lease-a")})

	gate := make(chan struct{})
	l.mu.Lock()
	l.gate = gate
	l.reports = nil // the look sees no container: the convergence is replacing it
	l.mu.Unlock()
	d.Report(true)
	<-l.inLook
	d.Kick("lease-a")
	<-d.lanes.Barrier([]string{LeaseLane("lease-a")})
	l.mu.Lock()
	l.gate = nil
	l.reports = []protocol.LeaseReport{{LeaseID: "lease-a", State: protocol.LeaseRunning}}
	l.mu.Unlock()
	close(gate)
	<-d.lanes.Barrier([]string{laneReport})
	if !slices.Contains(s.Held(), "lease-a") {
		t.Fatal("a look older than the convergence released its slot")
	}
}

// qits-4739: only an engine too old to mount a volume subpath says no.
func TestTheHelloSaysProjectSessionsUnlessTheEngineIsTooOld(t *testing.T) {
	for version, want := range map[string]bool{"26.0.0": true, "29.8.1": true, "25.0.5": false, "": true, "dev": true} {
		d, _ := newDispatcher(t, &slowLeases{})
		d.env.Docker = runner.NewFakeDocker("docker", time.Second, func(context.Context, []string, time.Duration) docker.Separated {
			return docker.Separated{Stdout: "id|node|systemd|" + version + "\n"}
		})
		if got := d.Capabilities(context.Background(), session.HostFacts{}).ProjectSessions; got != want {
			t.Fatalf("docker %q: %v", version, got)
		}
	}
}

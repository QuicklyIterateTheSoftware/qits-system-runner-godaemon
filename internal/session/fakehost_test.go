package session

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/logging"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// fakeHost is qits-system as the runner sees it: the register door, the token
// endpoint and the socket. Each accepted socket is a hostConn.
type fakeHost struct {
	t          *testing.T
	srv        *httptest.Server
	conns      chan *hostConn
	tokenCode  atomic.Int32
	tokenBody  atomic.Value
	rejectWith atomic.Value // a websocket close to answer every dial with
	dials      atomic.Int32
	hangDials  atomic.Int32 // this many dials get no answer until the runner gives up
}

type hostConn struct {
	c    *websocket.Conn
	raw  chan []byte
	auth string
}

func newFakeHost(t *testing.T) *fakeHost {
	h := &fakeHost{t: t, conns: make(chan *hostConn, 8)}
	h.tokenCode.Store(200)
	h.tokenBody.Store(`{"access_token":"bearer-1","expires_in":300}`)
	mux := http.NewServeMux()
	mux.HandleFunc("/system/api/targets/", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"clientId": "target-x", "secret": "sec", "tokenUrl": h.srv.URL + "/token",
			"socketUrl": h.srv.URL + "/socket", "audience": "",
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(h.tokenCode.Load()))
		_, _ = w.Write([]byte(h.tokenBody.Load().(string)))
	})
	mux.HandleFunc("/socket", func(w http.ResponseWriter, r *http.Request) {
		h.dials.Add(1)
		if h.hangDials.Add(-1) >= 0 {
			<-r.Context().Done()
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		c.SetReadLimit(MaxMessageSize)
		if reason, ok := h.rejectWith.Load().(string); ok && reason != "" {
			_ = c.Close(websocket.StatusPolicyViolation, reason)
			return
		}
		hc := &hostConn{c: c, raw: make(chan []byte, 256), auth: r.Header.Get("Authorization")}
		h.conns <- hc
		for {
			_, data, err := c.Read(context.Background())
			if err != nil {
				close(hc.raw)
				return
			}
			hc.raw <- data
		}
	})
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	return h
}

func (h *fakeHost) accept() *hostConn {
	h.t.Helper()
	select {
	case c := <-h.conns:
		return c
	case <-time.After(5 * time.Second):
		h.t.Fatal("the runner never dialled")
		return nil
	}
}

func (c *hostConn) send(t *testing.T, f protocol.Frame) {
	t.Helper()
	data, err := protocol.Encode(f)
	if err != nil {
		t.Fatal(err)
	}
	c.sendRaw(t, data)
}

func (c *hostConn) sendRaw(t *testing.T, data []byte) {
	t.Helper()
	if err := c.c.Write(context.Background(), websocket.MessageText, data); err != nil {
		t.Fatal(err)
	}
}

// next is the next frame of type T the runner sent, skipping heartbeats.
func next[T protocol.Frame](t *testing.T, c *hostConn) T {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case raw, ok := <-c.raw:
			if !ok {
				t.Fatal("the socket closed")
			}
			f, err := protocol.Decode(raw)
			if err != nil {
				t.Fatal(err)
			}
			if v, ok := f.(T); ok {
				return v
			}
		case <-deadline:
			var zero T
			t.Fatalf("no %T arrived", zero)
		}
	}
}

// fakeDomain records what the session hands it.
type fakeDomain struct {
	mu          sync.Mutex
	starts      [][]string
	acks        []protocol.Ack
	dropped     [][]string
	frames      []protocol.Frame
	lost        int
	decommiss   int
	ackGate     chan struct{} // when non-nil, OnAck waits on it
	frameSignal chan protocol.Frame
	decomGate   chan struct{} // when non-nil, OnDecommission waits on it
	decomErr    error         // the context's Err when OnDecommission went on
}

func newFakeDomain() *fakeDomain { return &fakeDomain{frameSignal: make(chan protocol.Frame, 256)} }

func (d *fakeDomain) Capabilities(context.Context, HostFacts) protocol.Capabilities {
	return protocol.Capabilities{Docker: true, Arch: protocol.Ptr("amd64"), OS: protocol.Ptr("linux"), Slots: 2}
}
func (d *fakeDomain) OnSessionStart(_ context.Context, _ runner.Session, carried []string) {
	d.mu.Lock()
	d.starts = append(d.starts, carried)
	d.mu.Unlock()
}
func (d *fakeDomain) OnAck(_ context.Context, a protocol.Ack, _ runner.Session) {
	if d.ackGate != nil {
		<-d.ackGate
	}
	d.mu.Lock()
	d.acks = append(d.acks, a)
	d.mu.Unlock()
}
func (d *fakeDomain) OnDropped(_ context.Context, ids []string, _ runner.Session) {
	d.mu.Lock()
	d.dropped = append(d.dropped, ids)
	d.mu.Unlock()
}
func (d *fakeDomain) OnFrame(_ context.Context, f protocol.Frame, _ runner.Session) {
	d.mu.Lock()
	d.frames = append(d.frames, f)
	d.mu.Unlock()
	d.frameSignal <- f
}
func (d *fakeDomain) OnSessionLost() {
	d.mu.Lock()
	d.lost++
	d.mu.Unlock()
}
func (d *fakeDomain) Quiescent() bool { return true }
func (d *fakeDomain) OnDecommission(ctx context.Context, _ runner.Session) {
	if d.decomGate != nil {
		<-d.decomGate
	}
	d.mu.Lock()
	d.decomErr = ctx.Err()
	d.decommiss++
	d.mu.Unlock()
}
func (d *fakeDomain) Teardown() []runner.TeardownItem { return nil }

type fakeLifecycle struct {
	mu        sync.Mutex
	upgrades  []protocol.Upgrade
	retire    bool
	left      int
	firstAcks int
	firstCtx  context.Context
	decom     int
	decomErr  error
	intake    runner.Intake
}

// Upgrade keeps selfupdate's contract on intake: another version pulls while
// it serves (pulled finishes that pull), the runner's own (ownVersion, the
// harness's) serves it again.
func (l *fakeLifecycle) Upgrade(_ context.Context, u protocol.Upgrade, intake runner.Intake) {
	l.mu.Lock()
	l.upgrades = append(l.upgrades, u)
	l.intake = intake
	l.mu.Unlock()
	if u.Version != nil && *u.Version == ownVersion {
		intake.Serve()
	}
}

// pulled is selfupdate's pull of version done: UpgradeReady on the session, then the drain.
func (l *fakeLifecycle) pulled(t *testing.T, s runner.Sender, version string) {
	t.Helper()
	l.mu.Lock()
	intake := l.intake
	l.mu.Unlock()
	if err := s.Send(context.Background(), protocol.UpgradeReady{Version: protocol.Ptr(version)}); err != nil {
		t.Fatal(err)
	}
	intake.Drain()
}
func (l *fakeLifecycle) Retire(context.Context, protocol.Retire) bool { return l.retire }
func (l *fakeLifecycle) Leave(context.Context) {
	l.mu.Lock()
	l.left++
	l.mu.Unlock()
}
func (l *fakeLifecycle) FirstAck(ctx context.Context) {
	l.mu.Lock()
	l.firstCtx = ctx
	l.firstAcks++
	l.mu.Unlock()
}
func (l *fakeLifecycle) Halt() {}
func (l *fakeLifecycle) Decommission(ctx context.Context, _ []runner.TeardownItem) {
	l.mu.Lock()
	l.decomErr = ctx.Err()
	l.decom++
	l.mu.Unlock()
}

const ownVersion = "2026.1222.1"

type harness struct {
	host   *fakeHost
	domain *fakeDomain
	life   *fakeLifecycle
	rt     *Runtime
	s      settings.Settings
	done   chan struct{}
	code   int
	cancel context.CancelFunc
	logs   *lockedLog
}

// lockedLog is the runtime's log, at debug, for tests that read what it said.
type lockedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func start(t *testing.T, tweak func(*settings.Settings)) *harness {
	t.Helper()
	return startOn(t, newFakeHost(t), tweak)
}

// startOn is start against a host the test prepared before the first dial.
func startOn(t *testing.T, host *fakeHost, tweak func(*settings.Settings)) *harness {
	t.Helper()
	s := settings.Settings{URL: host.srv.URL, RunnerID: "abc12345", RegistrationToken: "reg", StateDir: t.TempDir(),
		Slots: 2, SelfUpdate: true, DockerTimeout: 10 * time.Second, Timing: settings.DefaultTiming()}
	s.Timing.InitialBackoff = 10 * time.Millisecond
	s.Timing.MaxBackoff = 50 * time.Millisecond
	s.Timing.HTTPTimeout = 5 * time.Second
	if tweak != nil {
		tweak(&s)
	}
	h := &harness{host: host, domain: newFakeDomain(), life: &fakeLifecycle{retire: true}, s: s, done: make(chan struct{}), logs: &lockedLog{}}
	h.rt = New(Options{Settings: s, Version: ownVersion, Domain: h.domain, Lifecycle: h.life,
		Log: logging.New(h.logs, slog.LevelDebug), Host: HostFacts{Docker: true, Arch: "amd64", OS: "linux"}})
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go func() { h.code = h.rt.Run(ctx); close(h.done) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-h.done:
		case <-time.After(5 * time.Second):
		}
	})
	return h
}

func (h *harness) exited(t *testing.T) int {
	t.Helper()
	select {
	case <-h.done:
		return h.code
	case <-time.After(5 * time.Second):
		t.Fatal("the runner did not exit")
		return -1
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(what)
}

func ack(slots int) protocol.Ack {
	return protocol.Ack{CapabilityVersion: protocol.CapabilityVersion, Slots: slots}
}

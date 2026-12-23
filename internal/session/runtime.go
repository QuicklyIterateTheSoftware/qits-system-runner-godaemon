// Package session is the toolkit's session ported: registration, the bearer,
// the websocket to qits-system with Hello/Ack, the Ack gate, heartbeats and
// the heartbeat file, the slot ledger, reconnect with backoff, and the exits
// that end the process. Java: RunnerRuntime, ControlSocket, Registration,
// Bearer, ClientCredentials, SlotLedger, Heartbeat, RunnerSession.
//
// Every frame both ways goes through qits-system-golib's protocol codec.
// The domain (internal/dispatch) sees only Domain; the node lifecycle
// (selfupdate + housekeeping) only Lifecycle.
package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/exits"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/heartbeat"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/logging"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// MaxMessageSize is the largest frame either side accepts: 16 MiB.
const MaxMessageSize = 16 * 1024 * 1024

// DeletedReason is the close reason qits-system sends (code 1008) for a
// runner whose target no longer exists.
const DeletedReason = "RUNNER_DELETED"

// Domain is the RunnerDomain contract the session drives. Java: RunnerDomain.
// Every method may be called from the session's goroutines; none may block
// for long: slow work belongs on the domain's own lanes.
type Domain interface {
	// Capabilities is the Hello's capabilities for this connection.
	Capabilities(ctx context.Context, host HostFacts) protocol.Capabilities
	// OnSessionStart runs before the Hello of every connection, with the lease
	// ids the Hello carries over.
	OnSessionStart(ctx context.Context, s runner.Session, carried []string)
	// OnAck handles an Ack; domain frames behind it wait until it returns.
	OnAck(ctx context.Context, ack protocol.Ack, s runner.Session)
	// OnDropped is the carried leases the host did not keep: remove them.
	OnDropped(ctx context.Context, ids []string, s runner.Session)
	// OnFrame is one domain frame (estate, probeLogin, healthCheck, signIn*,
	// docker, exec), in arrival order.
	OnFrame(ctx context.Context, f protocol.Frame, s runner.Session)
	// OnSessionLost is a closed socket.
	OnSessionLost()
	// Quiescent reports no domain work in flight (the rollover waits for it).
	Quiescent() bool
	// OnDecommission stops everything before the decommission helper runs.
	OnDecommission(ctx context.Context, s runner.Session)
	// Teardown is the named objects the decommission removes, in order.
	Teardown() []runner.TeardownItem
}

// Lifecycle is the node half of the session's lifecycle frames. Java:
// NodeLifecycle (SelfUpdate + Decommission + Housekeeping).
type Lifecycle interface {
	// Upgrade takes the host's pin: a rollover to another version (pulled while
	// intake still serves; then UpgradeReady and the drain), or the runner's own
	// version, which calls a pending rollover off (and serves intake again). It
	// must not block: the docker work runs on the lifecycle's own goroutine.
	Upgrade(ctx context.Context, u protocol.Upgrade, intake runner.Intake)
	// Retire reports whether to leave (exit 0) on a SUPERSEDED Retire.
	Retire(ctx context.Context, r protocol.Retire) bool
	// Leave takes this container's restart policy away before the exit.
	Leave(ctx context.Context)
	// FirstAck runs once per process after the first Ack: predecessors, then housekeeping.
	FirstAck(ctx context.Context)
	// Halt stops the node work (rollover watch, housekeeping).
	Halt()
	// Decommission starts the helper that removes everything; the process exits 0 after.
	Decommission(ctx context.Context, teardown []runner.TeardownItem)
}

// Options are the runtime's parts.
type Options struct {
	Settings  settings.Settings
	Version   string
	Domain    Domain
	Lifecycle Lifecycle
	Log       *slog.Logger
	HTTP      *http.Client
	Host      HostFacts
	Now       func() time.Time
	// OnBearer runs once the bearer works, before the first dial (telemetry start).
	OnBearer func(ctx context.Context, bearer func(context.Context) (string, error))
}

// Runtime is one runner process's session. It implements runner.Session.
type Runtime struct {
	o      Options
	log    *slog.Logger
	ledger Ledger
	bearer *Bearer

	mu          sync.Mutex
	conn        *websocket.Conn
	writeMu     sync.Mutex
	connected   bool
	gate        *gate
	quarantined atomic.Bool
	acked       atomic.Bool
	ending      atomic.Bool
	// leaving is set as a Retire is accepted, before the host closes the socket behind it
	// ("superseded"): that close is the retirement, not a loss to redial.
	leaving    atomic.Bool
	ackMu      sync.Mutex
	ackedSlots atomic.Int64

	exitOnce sync.Once
	exit     chan int
	stop     context.CancelFunc
	// life is the process's context (Run's), for work that must outlive one socket: the
	// housekeeping started on the first Ack. A socket's own context ends at every reconnect.
	life context.Context

	refusals     int
	firstRefusal time.Time
}

var _ runner.Session = (*Runtime)(nil)

// New is a runtime; Run starts it.
func New(o Options) *Runtime {
	if o.Log == nil {
		o.Log = logging.Discard()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.HTTP == nil {
		o.HTTP = &http.Client{Timeout: o.Settings.Timing.HTTPTimeout}
	}
	return &Runtime{o: o, log: o.Log, exit: make(chan int, 1)}
}

// Ledger is the runtime's slot ledger.
func (r *Runtime) Ledger() *Ledger { return &r.ledger }

func (r *Runtime) finish(code int) {
	r.exitOnce.Do(func() {
		r.ending.Store(true)
		r.exit <- code
		if r.stop != nil {
			r.stop()
		}
	})
}

// RegistrationCapabilities is the registration body for this host.
func (r *Runtime) registrationCapabilities() RegistrationCapabilities {
	labels := map[string]string{}
	if !r.o.Settings.SelfUpdate {
		labels[identity.SelfUpdateLabel()] = "false"
	}
	return RegistrationCapabilities{Docker: r.o.Host.Docker, Arch: r.o.Host.Arch, OS: r.o.Host.OS, Labels: labels}
}

// Run registers, mints the bearer and keeps a session until the process should
// end; it returns the exit code.
func (r *Runtime) Run(parent context.Context) int {
	ctx, cancel := context.WithCancel(parent)
	r.stop = cancel
	r.life = ctx
	defer cancel()
	reg := Registration{HTTP: r.o.HTTP, Timeout: r.o.Settings.Timing.HTTPTimeout, Log: r.log}
	client, err := reg.Ensure(ctx, r.o.Settings, r.registrationCapabilities())
	if err != nil {
		var e *exits.Error
		if errors.As(err, &e) {
			r.log.Error(fmt.Sprintf("%s cannot start: %s. Exiting.", identity.LogName, e.Message))
			return e.Code
		}
		r.log.Error(fmt.Sprintf("%s cannot start: %s. Exiting.", identity.LogName, err))
		return exits.Unreachable
	}
	r.bearer = &Bearer{HTTP: r.o.HTTP, Client: client, Now: r.o.Now}
	if r.o.OnBearer != nil {
		r.o.OnBearer(ctx, r.bearer.Token)
	}
	go r.dialLoop(ctx, client)
	select {
	case code := <-r.exit:
		r.shutdown()
		return code
	case <-parent.Done():
		r.finish(exits.OK)
		r.shutdown()
		return exits.OK
	}
}

// lifeContext is the process's context; Background before Run set it (tests that drive a
// socket directly).
func (r *Runtime) lifeContext() context.Context {
	if r.life != nil {
		return r.life
	}
	return context.Background()
}

func (r *Runtime) shutdown() {
	r.ending.Store(true)
	r.mu.Lock()
	c := r.conn
	r.conn = nil
	r.connected = false
	r.mu.Unlock()
	if c != nil {
		_ = c.Close(websocket.StatusGoingAway, "runner stopping")
	}
	if r.o.Lifecycle != nil {
		r.o.Lifecycle.Halt()
	}
}

func (r *Runtime) dialLoop(ctx context.Context, client Credentials) {
	t := r.o.Settings.Timing
	backoff := t.InitialBackoff
	for ctx.Err() == nil && !r.ending.Load() && !r.leaving.Load() {
		connectedOnce, err := r.connect(ctx, client)
		if r.ending.Load() || r.leaving.Load() || ctx.Err() != nil {
			return
		}
		if connectedOnce {
			backoff = t.InitialBackoff
		} else if err != nil {
			r.log.Warn(fmt.Sprintf("%s could not connect to %s: %s; retrying in %s",
				identity.LogName, identity.HostName, logging.Redact(err.Error()), backoff))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if !connectedOnce {
			backoff = min(backoff*2, t.MaxBackoff)
		}
	}
}

// connect is one dial and, when it works, one session until the socket closes.
// It reports whether the socket opened.
func (r *Runtime) connect(ctx context.Context, client Credentials) (bool, error) {
	token, err := r.bearer.Token(ctx)
	if err != nil {
		if errors.Is(err, ErrClientRefused) {
			r.refused(ctx, err)
		} else {
			r.refusals = 0
		}
		return false, err
	}
	r.refusals = 0
	dial := r.o.Settings.Timing.DialTimeout
	if dial <= 0 || dial > r.o.Settings.Timing.HTTPTimeout {
		dial = r.o.Settings.Timing.HTTPTimeout
	}
	dialCtx, cancel := context.WithTimeout(ctx, dial)
	conn, resp, err := websocket.Dial(dialCtx, WebsocketURL(client.SocketURL), &websocket.DialOptions{
		HTTPClient: r.o.HTTP,
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}},
	})
	cancel()
	if err != nil {
		if resp != nil {
			return false, fmt.Errorf("the socket answered %d", resp.StatusCode)
		}
		return false, errors.New(logging.RedactValues(err.Error(), token))
	}
	conn.SetReadLimit(MaxMessageSize)
	r.session(ctx, conn)
	return true, nil
}

// refused counts an invalid_client answer; five dials over at least the
// confirmation window is a revoked client: stop, remove nothing, exit 0.
func (r *Runtime) refused(ctx context.Context, err error) {
	now := r.o.Now()
	if r.refusals == 0 {
		r.firstRefusal = now
	}
	r.refusals++
	t := r.o.Settings.Timing
	if r.refusals >= t.RefusalAttempts && now.Sub(r.firstRefusal) >= t.RefusalConfirm {
		r.log.Error(fmt.Sprintf("%s's client was refused %d times over %s (%s): its credentials are revoked; it stops and removes nothing",
			identity.LogName, r.refusals, now.Sub(r.firstRefusal).Round(time.Second), err))
		r.ledger.Drain()
		if r.o.Lifecycle != nil {
			r.o.Lifecycle.Halt()
			r.o.Lifecycle.Leave(ctx)
		}
		r.finish(exits.OK)
	}
}

type queued struct {
	frame protocol.Frame
	gate  *gate
}

func (r *Runtime) session(ctx context.Context, conn *websocket.Conn) {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	first := newGate()
	r.mu.Lock()
	r.conn = conn
	r.gate = first
	r.mu.Unlock()
	r.log.Info(identity.LogName + " connected to " + identity.HostName)

	// Domain frames, in arrival order, each behind the gate it arrived under.
	frames := make(chan queued, 1024)
	go func() {
		for {
			select {
			case <-sctx.Done():
				return
			case q := <-frames:
				select {
				case <-q.gate.done:
				case <-sctx.Done():
					return
				}
				func() {
					defer r.recovered("a " + q.frame.FrameType())
					r.o.Domain.OnFrame(sctx, q.frame, r)
				}()
			}
		}
	}()

	carried := r.ledger.Carried()
	go func() {
		func() {
			defer r.recovered("the session start")
			r.o.Domain.OnSessionStart(sctx, r, carried)
		}()
		caps := r.o.Domain.Capabilities(sctx, r.o.Host)
		// A self-updating runner pulls its next version while it still serves and
		// says UpgradeReady before it drains (qits-4786); a deployer-managed one
		// never rolls itself over.
		caps.PullsBeforeDrain = r.o.Settings.SelfUpdate
		hello := protocol.Hello{
			RunnerVersion:     protocol.Ptr(r.o.Version),
			CapabilityVersion: identity.CapabilityVersion,
			Slots:             r.o.Settings.Slots,
			Capabilities:      protocol.Ptr(caps),
			HeldLeases:        carried,
		}
		r.mu.Lock()
		r.connected = true
		r.mu.Unlock()
		if err := r.Send(sctx, hello); err != nil {
			r.log.Warn(identity.LogName + " could not say hello: " + err.Error())
		}
	}()
	go r.heartbeats(sctx)

	for {
		typ, data, err := conn.Read(sctx)
		if err != nil {
			r.closed(sctx, conn, err)
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		frame, derr := readFrame(data)
		if derr != nil {
			if protocol.IsUnknownType(derr) {
				r.log.Warn(identity.LogName + " dropped a frame it does not know: " + derr.Error())
			} else {
				r.log.Warn(identity.LogName + " dropped an unreadable frame: " + derr.Error())
			}
			continue
		}
		if r.lifecycle(sctx, frame) {
			continue
		}
		r.mu.Lock()
		g := r.gate
		r.mu.Unlock()
		select {
		case frames <- queued{frame: frame, gate: g}:
		case <-sctx.Done():
			return
		}
	}
}

func (r *Runtime) recovered(what string) {
	if p := recover(); p != nil {
		r.log.Error(fmt.Sprintf("%s could not handle %s: %v", identity.LogName, what, p))
	}
}

func (r *Runtime) closed(ctx context.Context, conn *websocket.Conn, err error) {
	r.mu.Lock()
	if r.conn == conn {
		r.conn = nil
	}
	r.connected = false
	r.mu.Unlock()
	if r.ending.Load() {
		return
	}
	var ce websocket.CloseError
	if errors.As(err, &ce) && ce.Code == websocket.StatusPolicyViolation && ce.Reason == DeletedReason {
		r.decommission(ctx, "the host closed the socket: "+DeletedReason)
		return
	}
	if r.leaving.Load() {
		// Retired: the host closes the socket behind its Retire, and this process leaves.
		r.log.Info(fmt.Sprintf("%s's socket to %s closed after its retirement: %s", identity.LogName, identity.HostName, err))
		_ = conn.CloseNow()
		return
	}
	r.log.Warn(fmt.Sprintf("%s lost its socket to %s: %s; redialling", identity.LogName, identity.HostName, err))
	_ = conn.CloseNow()
	r.ledger.Suspend()
	func() {
		defer r.recovered("the session's loss")
		r.o.Domain.OnSessionLost()
	}()
}

func (r *Runtime) heartbeats(ctx context.Context) {
	every := r.o.Settings.Timing.Heartbeat
	if every <= 0 {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := r.Send(ctx, protocol.Heartbeat{}); err == nil {
				r.beat()
			}
		}
	}
}

func (r *Runtime) beat() {
	if r.ending.Load() {
		return
	}
	if err := heartbeat.Touch(r.o.Settings.StateDir, r.o.Now()); err != nil {
		r.log.Debug(identity.LogName + " could not touch its heartbeat file: " + err.Error())
	}
}

// lifecycle handles a lifecycle frame and reports whether it was one.
func (r *Runtime) lifecycle(ctx context.Context, f protocol.Frame) bool {
	switch m := f.(type) {
	case protocol.Ack:
		r.onAck(ctx, m)
	case protocol.Backlog:
		r.reserveIf(ctx, r.ledger.OnBacklog(m.Queued))
	case protocol.Nothing:
		r.reserveIf(ctx, r.ledger.OnNothing())
	case protocol.Upgrade:
		if !r.o.Settings.SelfUpdate {
			r.log.Info(fmt.Sprintf("%s ignored an upgrade to %s: it is deployer-managed (%s=false), and its deployer, not the runner, replaces it",
				identity.LogName, str(m.Version), identity.Env(settings.SelfUpdate)))
			return true
		}
		// Upgrade carries sha256 "" from qits-system: blank is no digest.
		if m.SHA256 != nil && strings.TrimSpace(*m.SHA256) == "" {
			m.SHA256 = nil
		}
		// The lifecycle decides whether intake drains: an Upgrade to the runner's own
		// version is the pin coming back, which calls a pending rollover off.
		if r.o.Lifecycle != nil {
			r.o.Lifecycle.Upgrade(ctx, m, r.ledger.Rollover())
		} else if m.Version == nil || *m.Version != r.o.Version {
			r.ledger.DrainForRollover()
		}
	case protocol.Retire:
		if m.Kind == protocol.RetireDeleted {
			go r.decommission(ctx, "the host deleted this runner ("+str(m.Reason)+")")
			return true
		}
		if r.o.Lifecycle == nil || r.o.Lifecycle.Retire(ctx, m) {
			r.leaving.Store(true)
			go r.leave(ctx)
		}
	case protocol.Quarantined:
		r.quarantined.Store(true)
		r.log.Warn(fmt.Sprintf("%s is quarantined since %s: %s; it takes no new work until reinstated",
			identity.LogName, str(m.Since), str(m.Reason)))
	case protocol.Reinstated:
		r.quarantined.Store(false)
		r.log.Info(fmt.Sprintf("%s reinstated by %s", identity.LogName, str(m.By)))
	case protocol.Hello, protocol.Heartbeat, protocol.Reserve:
		// runner -> host frames; a host echoing one is not a conversation this version has.
	default:
		return false
	}
	return true
}

func str(p *string) string {
	if p == nil {
		return "null"
	}
	return *p
}

// NormalizeAck applies the server's quirks: a blank slot-image prefix is none.
func NormalizeAck(a protocol.Ack) protocol.Ack {
	blank := func(p *string) *string {
		if p != nil && strings.TrimSpace(*p) == "" {
			return nil
		}
		return p
	}
	a.SlotImages.Workspace = blank(a.SlotImages.Workspace)
	a.SlotImages.Desk = blank(a.SlotImages.Desk)
	a.SlotImages.Release = blank(a.SlotImages.Release)
	a.ProbeImage = blank(a.ProbeImage)
	return a
}

func (r *Runtime) onAck(ctx context.Context, ack protocol.Ack) {
	if ack.CapabilityVersion != identity.CapabilityVersion {
		r.log.Error(fmt.Sprintf("%s speaks capability version %d, the host answered %d — exiting rather than guessing.",
			identity.LogName, identity.CapabilityVersion, ack.CapabilityVersion))
		// The gate stays shut: no frame from a host this runner cannot speak to reaches the domain.
		r.finish(exits.CapabilityMismatch)
		return
	}
	ack = NormalizeAck(ack)
	r.mu.Lock()
	g := r.gate
	if !g.claim() {
		g = newGate()
		g.claim()
		r.gate = g
	}
	r.mu.Unlock()
	r.log.Info(fmt.Sprintf("%s connected slots=%d", identity.LogName, ack.Slots))
	dropped := r.ledger.SettleCarried(ack.AdoptedLeases)
	r.ackedSlots.Store(int64(ack.Slots))
	r.beat()
	first := r.acked.CompareAndSwap(false, true)
	go func() {
		r.ackMu.Lock()
		defer r.ackMu.Unlock()
		if len(dropped) > 0 {
			r.log.Info(fmt.Sprintf("%s's host did not keep carried %v; dropping them", identity.LogName, dropped))
			func() {
				defer r.recovered("the dropped leases")
				r.o.Domain.OnDropped(ctx, dropped, r)
			}()
		}
		r.reserveIf(ctx, r.ledger.OnAck(int(r.ackedSlots.Load())))
		func() {
			defer g.handled()
			defer r.recovered("the Ack")
			r.o.Domain.OnAck(ctx, ack, r)
		}()
		if first && !r.ending.Load() && r.o.Lifecycle != nil {
			// The process's context, not the socket's: housekeeping runs for the process's
			// life, and a reconnect must not end it (Java: NodeLifecycle's own scheduler).
			go r.o.Lifecycle.FirstAck(r.lifeContext())
		}
	}()
}

func (r *Runtime) reserveIf(ctx context.Context, reserve bool) {
	if reserve {
		_ = r.Send(ctx, protocol.Reserve{})
	}
}

func (r *Runtime) leave(ctx context.Context) {
	if r.o.Lifecycle != nil {
		r.o.Lifecycle.Leave(ctx)
	}
	r.log.Info(identity.LogName + " exits: retired")
	r.finish(exits.OK)
}

func (r *Runtime) decommission(ctx context.Context, why string) {
	if !r.ending.CompareAndSwap(false, true) {
		return
	}
	// The host closes the socket with RUNNER_DELETED right after the Retire, which ends the
	// socket's context; the decommission (stop the leases, tear down, leave the network) must
	// finish regardless, as Java's stopOwnWork does. Every docker call keeps its own deadline.
	ctx = context.WithoutCancel(ctx)
	r.log.Warn(identity.LogName + " is decommissioned: " + why)
	r.ledger.Drain()
	func() {
		defer r.recovered("the decommission")
		r.o.Domain.OnDecommission(ctx, r)
	}()
	if r.o.Lifecycle != nil {
		r.o.Lifecycle.Halt()
		r.o.Lifecycle.Decommission(ctx, r.o.Domain.Teardown())
	}
	r.exitOnce.Do(func() {
		r.exit <- exits.OK
		if r.stop != nil {
			r.stop()
		}
	})
}

// --- runner.Session -----------------------------------------------------------------------------

// Send encodes frame and writes it on the live socket.
func (r *Runtime) Send(ctx context.Context, frame protocol.Frame) error {
	data, err := protocol.Encode(frame)
	if err != nil {
		return err
	}
	r.mu.Lock()
	c := r.conn
	r.mu.Unlock()
	if c == nil {
		return runner.ErrNotConnected
	}
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	return c.Write(wctx, websocket.MessageText, data)
}

func (r *Runtime) Taken(id runner.LeaseID) {
	r.reserveIf(context.Background(), r.ledger.Taken(string(id)))
}
func (r *Runtime) Released(id runner.LeaseID) {
	r.reserveIf(context.Background(), r.ledger.Released(string(id)))
}

func (r *Runtime) Held() []runner.LeaseID {
	ids := r.ledger.HeldIDs()
	out := make([]runner.LeaseID, len(ids))
	for i, id := range ids {
		out[i] = runner.LeaseID(id)
	}
	return out
}

func (r *Runtime) Quarantined() bool { return r.quarantined.Load() }

func (r *Runtime) Connected() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.connected && r.conn != nil
}

func (r *Runtime) Bearer(ctx context.Context) (string, error) {
	if r.bearer == nil {
		return "", errors.New("not registered yet")
	}
	return r.bearer.Token(ctx)
}

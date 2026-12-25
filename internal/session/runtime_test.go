package session

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/qits-system-golib/protocol"
	"qits.wohlben.eu/qits-system-golib/protocol/goldenframes"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/exits"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/heartbeat"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

func TestAnUnregisteredRunnerWithoutATokenExitsTwoBeforeDiallingAnything(t *testing.T) {
	h := start(t, func(s *settings.Settings) { s.RegistrationToken = "" })
	if code := h.exited(t); code != exits.Misconfigured {
		t.Fatalf("exit %d", code)
	}
	if h.host.dials.Load() != 0 {
		t.Fatal("it dialled")
	}
}

func TestItRegistersDialsWithTheBearerAndSaysHello(t *testing.T) {
	h := start(t, nil)
	c := h.host.accept()
	if c.auth != "Bearer bearer-1" {
		t.Fatalf("auth %q", c.auth)
	}
	hello := next[protocol.Hello](t, c)
	if *hello.RunnerVersion != "2026.1222.1" || hello.CapabilityVersion != protocol.CapabilityVersion || hello.Slots != 2 ||
		hello.Capabilities == nil || *hello.Capabilities.Arch != "amd64" || len(hello.HeldLeases) != 0 {
		t.Fatalf("hello %+v", hello)
	}
	if _, err := os.Stat(filepath.Join(h.s.StateDir, ClientFile)); err != nil {
		t.Fatal("no client.json")
	}
}

func TestAnAckInAnotherCapabilityVersionEndsTheProcessWithFour(t *testing.T) {
	h := start(t, nil)
	c := h.host.accept()
	next[protocol.Hello](t, c)
	c.send(t, protocol.Ack{CapabilityVersion: protocol.CapabilityVersion + 1, Slots: 1})
	c.send(t, protocol.ProbeLogin{})
	if code := h.exited(t); code != exits.CapabilityMismatch {
		t.Fatalf("exit %d", code)
	}
	h.domain.mu.Lock()
	defer h.domain.mu.Unlock()
	if len(h.domain.frames) != 0 || len(h.domain.acks) != 0 {
		t.Fatal("a frame from a host it cannot speak to reached the domain")
	}
}

func TestTheFirstDomainFrameWaitsForTheConnectionsAck(t *testing.T) {
	h := start(t, nil)
	h.domain.ackGate = make(chan struct{})
	c := h.host.accept()
	next[protocol.Hello](t, c)
	c.send(t, protocol.ProbeLogin{}) // before the Ack: waits for the connection's first Ack
	c.send(t, ack(1))
	select {
	case <-h.domain.frameSignal:
		t.Fatal("a domain frame ran before the Ack was handled")
	case <-time.After(100 * time.Millisecond):
	}
	close(h.domain.ackGate)
	select {
	case <-h.domain.frameSignal:
	case <-time.After(5 * time.Second):
		t.Fatal("the frame never came")
	}
	eventually(t, "first Ack's node work", func() bool {
		h.life.mu.Lock()
		defer h.life.mu.Unlock()
		return h.life.firstAcks == 1
	})
}

func TestTheAckAndEveryHeartbeatSentTouchTheHeartbeatFile(t *testing.T) {
	h := start(t, func(s *settings.Settings) { s.Timing.Heartbeat = 30 * time.Millisecond })
	c := h.host.accept()
	next[protocol.Hello](t, c)
	file := filepath.Join(h.s.StateDir, heartbeat.File)
	if _, err := os.Stat(file); err == nil {
		t.Fatal("a heartbeat before the Ack")
	}
	c.send(t, ack(1))
	eventually(t, "the Ack touches the file", func() bool { _, err := os.Stat(file); return err == nil })
	next[protocol.Heartbeat](t, c)
	if v := heartbeat.Check(h.s.StateDir, time.Now()); v.Code != heartbeat.Healthy {
		t.Fatal(v.Message)
	}
}

func TestAnUnknownFrameTypeIsDroppedAndTheSessionCarriesOn(t *testing.T) {
	h := start(t, nil)
	c := h.host.accept()
	next[protocol.Hello](t, c)
	c.send(t, ack(1))
	c.sendRaw(t, []byte(`{"type":"brandNew","x":1}`))
	c.sendRaw(t, []byte(`not json`))
	c.send(t, protocol.ProbeLogin{})
	select {
	case f := <-h.domain.frameSignal:
		if f.FrameType() != protocol.TypeProbeLogin {
			t.Fatal(f)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not carry on")
	}
}

func TestALifecycleFrameNeverReachesTheDomain(t *testing.T) {
	h := start(t, nil)
	c := h.host.accept()
	next[protocol.Hello](t, c)
	c.send(t, ack(1))
	c.send(t, protocol.Quarantined{Reason: protocol.Ptr("flaky"), Since: protocol.Ptr("2026-12-22T00:00:00Z")})
	eventually(t, "quarantined", h.rt.Quarantined)
	c.send(t, protocol.Reinstated{By: protocol.Ptr("admin")})
	eventually(t, "reinstated", func() bool { return !h.rt.Quarantined() })
	c.send(t, protocol.HealthCheck{RequestID: protocol.Ptr("r1")})
	f := <-h.domain.frameSignal
	if _, ok := f.(protocol.HealthCheck); !ok {
		t.Fatalf("%T reached the domain first", f)
	}
}

func TestARunnerWithSelfUpdateOffIgnoresAnUpgrade(t *testing.T) {
	h := start(t, func(s *settings.Settings) { s.SelfUpdate = false })
	c := h.host.accept()
	next[protocol.Hello](t, c)
	c.send(t, ack(1))
	c.send(t, protocol.Upgrade{Version: protocol.Ptr("2027.1.1"), Image: protocol.Ptr("r/qits/qits-system-runner:2027.1.1"), SHA256: protocol.Ptr("")})
	c.send(t, protocol.ProbeLogin{})
	<-h.domain.frameSignal
	if h.rt.Ledger().Draining() || len(h.life.upgrades) != 0 {
		t.Fatal("a deployer-managed runner acted on an Upgrade")
	}
}

// qits-4786: an Upgrade leaves the ledger serving while the pull runs (a
// Backlog still asks for work); the pull done says UpgradeReady, once, and
// then the ledger drains.
func TestASelfUpdatingRunnerServesWhileItPullsAndDrainsAfterUpgradeReady(t *testing.T) {
	h := start(t, nil)
	c := h.host.accept()
	next[protocol.Hello](t, c)
	c.send(t, ack(1))
	c.send(t, protocol.Upgrade{Version: protocol.Ptr("2027.1.1"), Image: protocol.Ptr("r/qits/qits-system-runner:2027.1.1"), SHA256: protocol.Ptr("")})
	eventually(t, "the upgrade", func() bool {
		h.life.mu.Lock()
		defer h.life.mu.Unlock()
		return len(h.life.upgrades) == 1
	})
	if h.rt.Ledger().Draining() || h.life.upgrades[0].SHA256 != nil {
		t.Fatalf("draining %v sha %v", h.rt.Ledger().Draining(), h.life.upgrades[0].SHA256)
	}
	c.send(t, protocol.Backlog{Queued: 1})
	next[protocol.Reserve](t, c)
	h.life.pulled(t, h.rt, "2027.1.1")
	ready := next[protocol.UpgradeReady](t, c)
	if str(ready.Version) != "2027.1.1" || !h.rt.Ledger().Draining() {
		t.Fatalf("ready %s draining %v", str(ready.Version), h.rt.Ledger().Draining())
	}
}

// The pin back at the runner's own version reaches the lifecycle, which calls
// the pending rollover off; the session drains nothing itself, and the ledger
// serves: a Backlog asks for work again.
func TestAnOwnVersionUpgradeAfterAPendingRolloverLeavesTheLedgerServing(t *testing.T) {
	h := start(t, nil)
	c := h.host.accept()
	next[protocol.Hello](t, c)
	c.send(t, ack(1))
	c.send(t, protocol.Upgrade{Version: protocol.Ptr("2027.1.1"), Image: protocol.Ptr("r/qits/qits-system-runner:2027.1.1")})
	eventually(t, "the upgrade", func() bool {
		h.life.mu.Lock()
		defer h.life.mu.Unlock()
		return len(h.life.upgrades) == 1
	})
	h.life.pulled(t, h.rt, "2027.1.1")
	next[protocol.UpgradeReady](t, c)
	c.send(t, protocol.Upgrade{Version: protocol.Ptr(ownVersion), Image: protocol.Ptr("r/qits/qits-system-runner:" + ownVersion)})
	eventually(t, "the own-version upgrade", func() bool {
		h.life.mu.Lock()
		defer h.life.mu.Unlock()
		return len(h.life.upgrades) == 2
	})
	eventually(t, "serving", func() bool { return !h.rt.Ledger().Draining() })
	c.send(t, protocol.Backlog{Queued: 1})
	next[protocol.Reserve](t, c)
}

// The Hello says pullsBeforeDrain exactly when the runner rolls itself over.
func TestTheHelloSaysItPullsBeforeItDrainsOnlyWhenItSelfUpdates(t *testing.T) {
	for _, on := range []bool{true, false} {
		h := start(t, func(s *settings.Settings) { s.SelfUpdate = on })
		hello := next[protocol.Hello](t, h.host.accept())
		if hello.Capabilities == nil || hello.Capabilities.PullsBeforeDrain != on {
			t.Fatalf("self-update %v: capabilities %+v", on, hello.Capabilities)
		}
	}
}

func TestTheHostClosingRunnerDeletedDecommissionsAtOnce(t *testing.T) {
	host := newFakeHost(t)
	host.rejectWith.Store(DeletedReason)
	h := startOn(t, host, nil)
	if code := h.exited(t); code != exits.OK {
		t.Fatalf("exit %d", code)
	}
	if h.domain.decommiss != 1 || h.life.decom != 1 {
		t.Fatalf("domain %d node %d", h.domain.decommiss, h.life.decom)
	}
}

func TestADeletedRetireDecommissionsAndASupersededOneLeavesWithZero(t *testing.T) {
	h := start(t, nil)
	c := h.host.accept()
	next[protocol.Hello](t, c)
	c.send(t, protocol.Retire{Reason: protocol.Ptr("deleted"), Kind: protocol.RetireDeleted})
	if code := h.exited(t); code != exits.OK || h.life.decom != 1 {
		t.Fatalf("exit %d decom %d", code, h.life.decom)
	}

	h2 := start(t, nil)
	c2 := h2.host.accept()
	next[protocol.Hello](t, c2)
	c2.send(t, protocol.Retire{Reason: protocol.Ptr("superseded")})
	if code := h2.exited(t); code != exits.OK || h2.life.left != 1 || h2.life.decom != 0 {
		t.Fatalf("exit %d left %d decom %d", code, h2.life.left, h2.life.decom)
	}
}

// The host closes the socket right behind a Retire it sent ("superseded", as a successor
// took over): that close is the retirement. The runner leaves without a WARN and does not
// dial again.
func TestTheCloseBehindAnAcceptedRetireIsNoLossAndIsNotRedialled(t *testing.T) {
	h := start(t, nil)
	c := h.host.accept()
	next[protocol.Hello](t, c)
	c.send(t, protocol.Retire{Reason: protocol.Ptr("superseded by new runner connection")})
	_ = c.c.Close(websocket.StatusNormalClosure, "superseded")
	if code := h.exited(t); code != exits.OK || h.life.left != 1 {
		t.Fatalf("exit %d left %d", code, h.life.left)
	}
	logs := h.logs.String()
	if strings.Contains(logs, "lost its socket") || strings.Contains(logs, "level=WARN") {
		t.Fatalf("a retirement logged as a loss:\n%s", logs)
	}
	select {
	case extra := <-h.host.conns:
		t.Fatalf("dialled again after its retirement: %v", extra)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestAnyOtherCloseIsRedialledAndACarriedLeaseTheHostDidNotKeepIsDropped(t *testing.T) {
	h := start(t, nil)
	c := h.host.accept()
	next[protocol.Hello](t, c)
	c.send(t, ack(2))
	h.rt.Taken("lease-a")
	h.rt.Taken("lease-b")
	_ = c.c.Close(websocket.StatusGoingAway, "restart")
	c2 := h.host.accept()
	hello := next[protocol.Hello](t, c2)
	if !slices.Equal(hello.HeldLeases, []string{"lease-a", "lease-b"}) {
		t.Fatalf("held %v", hello.HeldLeases)
	}
	a := ack(2)
	a.AdoptedLeases = []string{"lease-a"}
	c2.send(t, a)
	eventually(t, "the drop", func() bool {
		h.domain.mu.Lock()
		defer h.domain.mu.Unlock()
		return len(h.domain.dropped) == 1 && slices.Equal(h.domain.dropped[0], []string{"lease-b"})
	})
	if !slices.Equal(runner.IDs(h.rt.Held()), []string{"lease-a"}) || h.domain.lost != 1 {
		t.Fatalf("held %v lost %d", h.rt.Held(), h.domain.lost)
	}
}

func TestATokenEndpointThatKeepsRefusingTheClientStopsTheRunnerAndRemovesNothing(t *testing.T) {
	host := newFakeHost(t)
	host.tokenCode.Store(401)
	host.tokenBody.Store(`{"error":"invalid_client"}`)
	h := startOn(t, host, func(s *settings.Settings) {
		s.Timing.RefusalAttempts = 3
		s.Timing.RefusalConfirm = 30 * time.Millisecond
	})
	if code := h.exited(t); code != exits.OK {
		t.Fatalf("exit %d", code)
	}
	if h.life.left != 1 || h.life.decom != 0 || h.host.dials.Load() != 0 {
		t.Fatalf("left %d decom %d dials %d", h.life.left, h.life.decom, h.host.dials.Load())
	}
}

func TestATokenEndpointThatIsDownIsRetriedForever(t *testing.T) {
	host := newFakeHost(t)
	host.tokenCode.Store(503)
	host.tokenBody.Store(`down`)
	h := startOn(t, host, nil)
	select {
	case <-h.done:
		t.Fatalf("exited %d", h.code)
	case <-time.After(300 * time.Millisecond):
	}
	if d := h.host.dials.Load(); d != 0 {
		t.Fatalf("%d dials while the token endpoint was down", d)
	}
	h.host.tokenBody.Store(`{"access_token":"bearer-2"}`)
	h.host.tokenCode.Store(200)
	c := h.host.accept()
	next[protocol.Hello](t, c)
}

func TestNormalizeAckReadsBlankPrefixesAsNone(t *testing.T) {
	a := NormalizeAck(protocol.Ack{SlotImages: protocol.SlotImages{Workspace: protocol.Ptr(" "), Release: protocol.Ptr("r/x")}})
	if a.SlotImages.Workspace != nil || *a.SlotImages.Release != "r/x" {
		t.Fatalf("%+v", a.SlotImages)
	}
}

// hostToRunner is every golden frame qits-system sends.
var hostToRunner = map[string]bool{
	protocol.TypeAck: true, protocol.TypeBacklog: true, protocol.TypeNothing: true, protocol.TypeUpgrade: true,
	protocol.TypeRetire: true, protocol.TypeQuarantined: true, protocol.TypeReinstated: true,
	protocol.TypeEstate: true, protocol.TypeProbeLogin: true, protocol.TypeHealthCheck: true,
	protocol.TypeSignIn: true, protocol.TypeSignInCode: true, protocol.TypeSignInCancel: true,
	protocol.TypeDocker: true, protocol.TypeExec: true,
}

var domainTypes = map[string]bool{
	protocol.TypeEstate: true, protocol.TypeProbeLogin: true, protocol.TypeHealthCheck: true,
	protocol.TypeSignIn: true, protocol.TypeSignInCode: true, protocol.TypeSignInCancel: true,
	protocol.TypeDocker: true, protocol.TypeExec: true,
}

// Every host->runner domain golden frame, sent as its exact bytes, reaches the
// domain as the codec decodes it; every runner->host golden frame the session
// sends reaches the host as exactly its golden bytes.
func TestTheGoldenFramesRoundTripThroughTheSession(t *testing.T) {
	h := start(t, nil)
	c := h.host.accept()
	next[protocol.Hello](t, c)
	c.send(t, ack(1))
	var sentDomain []string
	for _, name := range goldenframes.Names() {
		raw, err := goldenframes.Frame(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := protocol.Decode(raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if domainTypes[f.FrameType()] {
			c.sendRaw(t, bytes.TrimSpace(raw))
			sentDomain = append(sentDomain, name)
			select {
			case got := <-h.domain.frameSignal:
				want, _ := protocol.Encode(f)
				back, _ := protocol.Encode(got)
				if !bytes.Equal(want, back) {
					t.Fatalf("%s reached the domain as %s", name, back)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s never reached the domain", name)
			}
			continue
		}
		if hostToRunner[f.FrameType()] {
			continue
		}
		if f.FrameType() == protocol.TypeHello || f.FrameType() == protocol.TypeHeartbeat || f.FrameType() == protocol.TypeReserve {
			continue // the session's own frames, sent by the session itself
		}
		if err := h.rt.Send(context.Background(), f); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		select {
		case got := <-drainUntilType(c, f.FrameType()):
			if !bytes.Equal(got, bytes.TrimSpace(raw)) {
				t.Fatalf("%s went out as\n%s\nnot\n%s", name, got, bytes.TrimSpace(raw))
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s never arrived", name)
		}
	}
	if len(sentDomain) < 20 {
		t.Fatalf("only %d domain frames", len(sentDomain))
	}
}

func drainUntilType(c *hostConn, typ string) <-chan []byte {
	out := make(chan []byte, 1)
	go func() {
		for raw := range c.raw {
			if strings.Contains(string(raw), `"type":"`+typ+`"`) {
				out <- raw
				return
			}
		}
	}()
	return out
}

// Housekeeping is started on the process's first Ack and runs for the process's life: the
// context FirstAck gets must survive the socket it arrived on (1853e65).
func TestTheFirstAcksHousekeepingContextOutlivesAReconnect(t *testing.T) {
	h := start(t, nil)
	c := h.host.accept()
	next[protocol.Hello](t, c)
	c.send(t, ack(1))
	eventually(t, "first Ack's node work", func() bool {
		h.life.mu.Lock()
		defer h.life.mu.Unlock()
		return h.life.firstAcks == 1
	})
	_ = c.c.Close(websocket.StatusGoingAway, "restart")
	c2 := h.host.accept()
	next[protocol.Hello](t, c2)
	c2.send(t, ack(1))
	c2.send(t, protocol.ProbeLogin{})
	<-h.domain.frameSignal
	h.life.mu.Lock()
	defer h.life.mu.Unlock()
	if h.life.firstAcks != 1 {
		t.Fatalf("FirstAck ran %d times", h.life.firstAcks)
	}
	if err := h.life.firstCtx.Err(); err != nil {
		t.Fatalf("the reconnect ended housekeeping's context: %v", err)
	}
}

// The host sends Retire(deleted) and then closes the socket with 1008 RUNNER_DELETED; the
// decommission that the Retire started must still run with a live context (1853e65).
func TestADeletedRetireDecommissionsWithALiveContextAfterTheHostClosesTheSocket(t *testing.T) {
	h := start(t, nil)
	h.domain.decomGate = make(chan struct{})
	c := h.host.accept()
	next[protocol.Hello](t, c)
	c.send(t, ack(1))
	c.send(t, protocol.Retire{Reason: protocol.Ptr("deleted"), Kind: protocol.RetireDeleted})
	time.Sleep(50 * time.Millisecond) // the decommission is waiting in OnDecommission
	_ = c.c.Close(websocket.StatusPolicyViolation, DeletedReason)
	eventually(t, "the socket ends", func() bool { return !h.rt.Connected() })
	close(h.domain.decomGate)
	if code := h.exited(t); code != exits.OK {
		t.Fatalf("exit %d", code)
	}
	h.domain.mu.Lock()
	defer h.domain.mu.Unlock()
	h.life.mu.Lock()
	defer h.life.mu.Unlock()
	if h.domain.decommiss != 1 || h.life.decom != 1 {
		t.Fatalf("domain %d node %d", h.domain.decommiss, h.life.decom)
	}
	if h.domain.decomErr != nil || h.life.decomErr != nil {
		t.Fatalf("the decommission ran on an ended context: domain %v node %v", h.domain.decomErr, h.life.decomErr)
	}
}

// A dial sent into a qits-system task that is going away gets no answer. It is
// given up after DialTimeout, not HTTPTimeout, so the next dial reaches the new
// task within seconds (localhost, 2026-12-23: 30 s on the old bound).
func TestAHandshakeWithNoAnswerIsGivenUpAfterTheDialTimeout(t *testing.T) {
	host := newFakeHost(t)
	host.hangDials.Store(1)
	began := time.Now()
	h := startOn(t, host, func(s *settings.Settings) {
		s.Timing.HTTPTimeout = 30 * time.Second
		s.Timing.DialTimeout = 200 * time.Millisecond
	})
	c := h.host.accept()
	if took := time.Since(began); took > 3*time.Second {
		t.Fatalf("the second dial came after %s", took)
	}
	if d := h.host.dials.Load(); d < 2 {
		t.Fatalf("%d dials, want the hung one and the next", d)
	}
	next[protocol.Hello](t, c)
}

func TestADialTimeoutAboveTheHttpTimeoutIsCappedByIt(t *testing.T) {
	host := newFakeHost(t)
	host.hangDials.Store(1)
	began := time.Now()
	h := startOn(t, host, func(s *settings.Settings) {
		s.Timing.HTTPTimeout = 200 * time.Millisecond
		s.Timing.DialTimeout = time.Minute
	})
	h.host.accept()
	if took := time.Since(began); took > 3*time.Second {
		t.Fatalf("the second dial came after %s", took)
	}
}

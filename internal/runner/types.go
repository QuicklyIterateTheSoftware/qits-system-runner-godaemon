package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// LeaseID is a lease's id as qits-system names it (Estate leaseId, the work
// label's value). One ordered lane per LeaseID is the dispatcher's unit of
// concurrency.
type LeaseID string

// IDs converts lease ids to the wire's strings.
func IDs(ids []LeaseID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = string(id)
	}
	return out
}

// PartialEstate is an estate with leases the codec refuses (qits-4809). Each
// has a stand-in in Leases without spec and image build: it is on this node
// and not over. Unread is why the ones wanted RUNNING cannot be read: such a
// lease is neither made, changed nor ended.
type PartialEstate struct {
	protocol.Estate
	Unread map[LeaseID]string
}

// ErrNotConnected is what Send answers while no session is live: the frame is
// dropped, as the Java drops a frame for a socket that went away.
var ErrNotConnected = errors.New("not connected to qits-system")

// Sender sends one frame to qits-system on the session that is live now.
// Safe for concurrent use; frames from one goroutine keep their order.
type Sender interface {
	Send(ctx context.Context, frame protocol.Frame) error
}

// Session is the live connection as the areas see it. Java: RunnerSession.
// It is always the *current* session: a frame sent after a reconnect goes on
// the new socket, one sent while disconnected answers ErrNotConnected.
type Session interface {
	Sender
	// Taken and Released keep the slot ledger in step with running leases.
	Taken(id LeaseID)
	Released(id LeaseID)
	// Held is the leases the ledger counts as running.
	Held() []LeaseID
	// Quarantined reports a Quarantined frame not yet lifted by Reinstated.
	Quarantined() bool
	// Connected reports a live socket whose Ack was handled.
	Connected() bool
	// Bearer is a valid client-credentials access token for calls to the
	// platform (egress doors, node mirror, OTLP). Never log it.
	Bearer(ctx context.Context) (string, error)
}

// Env is what every area is constructed with.
type Env struct {
	// Settings and Runner are the parsed settings (settings.Parse, settings.ParseRunner).
	Settings settings.Settings
	Runner   settings.Runner
	// Version is this binary's version (buildinfo.Version).
	Version string
	// Docker runs docker for this runner, bounded and with deadlines.
	Docker *Docker
	// Log is the redacting logger (logging.New); areas add slog.String("area", ...).
	Log *slog.Logger
	// Session is always the current session; see Session.
	Session Session
	// Now is the clock; tests replace it.
	Now func() time.Time
	// Kick asks the dispatcher to converge the named leases again from the
	// newest estate (all of them when none is named), on their own lanes.
	// An area calls it when something it waited on is done (a pull, a shrink).
	// Never blocks. Java: reconvergeSoon / retryShrinksSoon.
	Kick func(ids ...LeaseID)
	// Report asks the dispatcher to send the inventory soon, forced when force.
	// Never blocks. Java: look(session, force).
	Report func(force bool)
}

// Clock is Env.Now or time.Now.
func (e Env) Clock() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// Logger is Env.Log for an area, never nil.
func (e Env) Logger(area string) *slog.Logger {
	l := e.Log
	if l == nil {
		l = slog.New(slog.DiscardHandler)
	}
	return l.With(slog.String("area", area))
}

// NotPortedError is what a stub answers: the area's Java has not been ported
// to this binary yet. It is an ordinary error, never a panic.
type NotPortedError struct {
	Area string
	What string
}

func (e *NotPortedError) Error() string {
	return fmt.Sprintf("%s is not ported to the Go runner yet (%s)", e.What, e.Area)
}

// ErrNotPorted matches every NotPortedError with errors.Is.
var ErrNotPorted = errors.New("not ported")

// Is lets errors.Is(err, ErrNotPorted) match.
func (e *NotPortedError) Is(target error) bool { return target == ErrNotPorted }

// NotPorted is the stub's error for area's operation what.
func NotPorted(area, what string) error { return &NotPortedError{Area: area, What: what} }

// TeardownKind is what a teardown item names. Java: TeardownItem.Kind.
type TeardownKind string

const (
	TeardownContainer TeardownKind = "CONTAINER"
	TeardownVolume    TeardownKind = "VOLUME"
	TeardownNetwork   TeardownKind = "NETWORK"
)

// TeardownItem is one docker object the decommission removes by name, in
// order, beyond everything carrying the owner label. Java: TeardownItem.
type TeardownItem struct {
	Kind TeardownKind
	Name string
}

// Intake is the session's intake of new work as a rollover sees it: the
// rollover closes it while it is under way (no Reserve goes out) and opens it
// again when it is called off. A drain for good (a decommission, revoked
// credentials) is not the rollover's to undo, and Serve leaves it. Both are
// idempotent and safe for concurrent use.
type Intake interface {
	Drain()
	Serve()
}

// SuccessorNetworking is how a successor runner container is networked:
// its --dns servers and the networks it joins. Java: SuccessorNetworking.
type SuccessorNetworking struct {
	DNS      []string
	Networks []string
	// None is "nothing found": the successor gets docker's defaults.
	None bool
}

// CheckResult is one health check's answer. Data's values must be JSON values
// (nil, bool, string, numbers, []any, map[string]any).
type CheckResult struct {
	OK     bool
	Detail string
	Data   map[string]any
}

// HealthCheck is one named check of the healthCheck answer. Java: RunnerHealthCheck.
// Run is called under its own deadline (ctx); it must return when ctx ends.
type HealthCheck interface {
	Name() string
	Run(ctx context.Context) CheckResult
}

// HealthCheckFunc adapts a function to HealthCheck.
type HealthCheckFunc struct {
	CheckName string
	Fn        func(ctx context.Context) CheckResult
}

func (h HealthCheckFunc) Name() string                        { return h.CheckName }
func (h HealthCheckFunc) Run(ctx context.Context) CheckResult { return h.Fn(ctx) }

// HousekeepingPass is one pass of the periodic housekeeping. Java:
// HousekeepingPass. An area that owns a pass (leases: LeaseImagesPass) hands it
// to the housekeeping area at wiring time.
type HousekeepingPass interface {
	Name() string
	Run(ctx context.Context) error
}

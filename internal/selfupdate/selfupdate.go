// Package selfupdate is the runner's own lifecycle on its node: the rollover to
// a new version, the orderly exit, the predecessor sweep and the
// decommission (with its helper container).
//
// Java classes this area ports (runner-toolkit): SelfUpdate, SelfSpec,
// SelfContainer, LifecycleArgv, SuccessorNetworking (the value type is
// runner.SuccessorNetworking; edge computes it), Decommission,
// DecommissionHelper, InstallScript, NodeLifecycle.
package selfupdate

import (
	"context"
	"io"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// SelfUpdate is the area's interface. The session calls it; see
// session.Lifecycle, which wiring.lifecycle builds from this and housekeeping.
type SelfUpdate interface {
	// Upgrade starts the rollover: pull (sha256 nil when the server sent ""),
	// wait for Quiescent, start the successor, watch for its Retire. The slot
	// ledger is already draining. Runs on its own goroutine.
	Upgrade(ctx context.Context, u protocol.Upgrade)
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

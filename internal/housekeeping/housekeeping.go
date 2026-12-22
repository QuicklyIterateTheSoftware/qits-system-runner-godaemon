// Package housekeeping is the node's periodic cleanup, the host cleanups and
// the server's docker operations on the target.
//
// Java classes this area ports: Housekeeping, HousekeepingPass (the interface
// is runner.HousekeepingPass), HostCleanup, HostCleanupPass,
// HostCleanupSettings (parsing already in internal/settings), HostUsage,
// DockerOperations, RunnerImagesPass, DanglingImagesPass, OwnResources, and the
// estate's purges (SystemRunnerDomain.purge).
package housekeeping

import (
	"context"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Housekeeping is the area's interface. Docker is called concurrently, one
// goroutine per request; Purge on its own lane after the estate's leases are
// converged; the rest on the node lane, quickly.
type Housekeeping interface {
	// Start runs the passes after the first Ack, then on their interval:
	// RunnerImagesPass, DanglingImagesPass, the passes given at construction
	// (LeaseImagesPass), HostCleanupPass.
	Start(ctx context.Context)
	// Stop ends the passes; a pass in flight finishes.
	Stop()
	// Docker answers a docker frame (DockerOperations), exactly one result.
	Docker(ctx context.Context, request protocol.Docker) protocol.DockerResult
	// HostCleanup is the estate's hostCleanup (OWN or NODE; nil is none yet).
	HostCleanup(ctx context.Context, mode *string)
	// Reconcile removes the runner's own labelled objects of leases no longer
	// listed (OwnResources.reconcile).
	Reconcile(ctx context.Context, listed []runner.LeaseID) error
	// Purge removes the estate's purges (work volumes), never one the estate
	// still holds.
	Purge(ctx context.Context, e protocol.Estate) error
	// Usage is the node's live use (HostUsage), sent every 5 s; nil sends nothing.
	Usage(ctx context.Context) *protocol.Usage
}

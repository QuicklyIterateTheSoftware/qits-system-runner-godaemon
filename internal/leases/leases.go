// Package leases converges the leases qits-system places on the target: their
// containers, networks, volumes, images and execs.
//
// Java classes this area ports (system-runner/src/main/java/.../systemrunner):
// SlotPolicy, LeaseLauncher, LeaseContainers, LeaseExecs, LeaseNetwork,
// TargetVolumes, ExternalVolumes (parsing already in internal/settings),
// ImagePulls, PullRoom, UserNamespaceProfile, ReleaseWork, LeaseImagesPass,
// LegacyAdoption, TargetNames, NodeVolumeRecord (resolution already in
// internal/settings). See docs/PORTING.md for the contract.
package leases

import (
	"context"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Outcome is one lease's convergence result. Java: LeaseLauncher.Outcome.
type Outcome struct {
	// State is what the inventory reports for the lease when no container is
	// listed for it (STARTING while pulling, FAILED, ENDED).
	State protocol.LeaseState
	// Running is "holds a slot": the dispatcher calls Session.Taken/Released to match.
	Running bool
	// Failed puts the lease in the inventory as FAILED with Detail.
	Failed bool
	// Detail is the failure, or the pull it waits on while STARTING.
	Detail *string
	// Silent is "docker did not say" (qits-4383, runner.DockerUnsettled): the
	// state is not docker's answer, so the dispatcher does not release a held
	// slot for it; the next inventory decides from what docker lists. Java:
	// LeaseLauncher.Outcome.silent.
	Silent bool
}

// Look is the lease containers and work volumes docker lists now: one report
// per lease container (RUNNING / STARTING / EXITED with its memory facts,
// digest, resolvers), and the work volumes the runner owns or adopted.
type Look struct {
	Leases  []protocol.LeaseReport
	Volumes []string
}

// Leases is the area's interface. Concurrency: Converge, Remove and Exec are
// called on per-lease lanes (never twice at once for one lease id, never
// waiting on another lease); every other method is node-level and must return
// quickly or do its slow part on its own goroutine.
type Leases interface {
	// Running is the running lease containers at session start, each counted
	// as held. Java: SystemRunnerDomain.holdRunning.
	Running(ctx context.Context) ([]runner.LeaseID, error)
	// OnAck plans the slots (SlotPolicy), makes the node volumes (TargetVolumes:
	// owned and nodeGit) and pre-pulls the slot images. Called on the node lane.
	OnAck(ctx context.Context, ack protocol.Ack) error
	// Estate is the estate's node-level part, before any lease is converged:
	// ReleaseWork.active(preparer running), LeaseExecs.retain(running),
	// LeaseLauncher.retainAppliedMemory(running), ImagePulls.retryReported.
	Estate(ctx context.Context, e protocol.Estate) error
	// HoldWorkVolumes makes the estate's workVolumes not yet on the node
	// (qits-3371), skipping the ones the estate purges. Its own lane: a slow
	// volume create never holds a lease. Converge must still ensure the work
	// volume of the lease it converges (idempotently).
	HoldWorkVolumes(ctx context.Context, e protocol.Estate) error
	// Converge brings one lease to its entry: create, start, recreate on a new
	// specHash, apply a memory change (memoryGeneration), stop when ENDED.
	// images is the Ack's slot-image prefixes (blank already read as nil).
	Converge(ctx context.Context, entry protocol.LeaseEntry, images protocol.SlotImages) Outcome
	// Remove stops and removes a lease the estate no longer lists, or one the
	// host did not keep after a reconnect.
	Remove(ctx context.Context, id runner.LeaseID) Outcome
	// Warm pulls the estate's warmImages not on the node, in the background.
	Warm(ctx context.Context, images []string)
	// Look lists the lease containers and work volumes for the inventory.
	// An error means "do not send an inventory now".
	Look(ctx context.Context) (Look, error)
	// Exec answers an exec frame (LeaseExecs). Called on the lease's exec lane.
	Exec(ctx context.Context, request protocol.Exec) protocol.ExecResult
	// StopAll stops every running lease container (decommission).
	StopAll(ctx context.Context)
	// Teardown is the area's named objects for the decommission (the lease network).
	Teardown() []runner.TeardownItem
	// Passes is the area's housekeeping passes (LeaseImagesPass).
	Passes() []runner.HousekeepingPass
	// Close stops the area's goroutines.
	Close()
}

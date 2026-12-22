// Package nodemirror is the node mirror the Ack asks for: git, artifacts and
// images mirrored onto the target, and the views leases mount of it.
//
// Java classes this area ports: NodeMirrorPlane, NodeImages, NodeGitObjectsView.
package nodemirror

import (
	"context"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// NodeMirror is the area's interface. Converge runs on its own node lane,
// coalesced to the newest Ack.
type NodeMirror interface {
	// Converge brings the mirror to the Ack's nodeMirror and nodeMirrorResets
	// (nil mirror is off).
	Converge(ctx context.Context, ack protocol.Ack)
	// Checks is the area's health checks: "nodeMirror".
	Checks() []runner.HealthCheck
	// Teardown is the mirror's containers, then its state and git routing volumes.
	Teardown() []runner.TeardownItem
	// Stop ends the area's goroutines.
	Stop()
}

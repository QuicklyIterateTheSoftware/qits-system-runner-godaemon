// Package buildplane is the target's image-build plane: the rootless buildkit
// builder, its network and state volume, sized by the Ack's builderMemory.
//
// Java classes this area ports: BuildPlane, BuildkitSettings (parsing already
// in internal/settings; Budget is this area's).
package buildplane

import (
	"context"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// BuildPlane is the area's interface. OnAck runs on its own node lane.
type BuildPlane interface {
	// OnAck sizes and converges the builder to the Ack's builderMemory.
	OnAck(ctx context.Context, ack protocol.Ack)
	// Checks is the area's health checks: "buildkit".
	Checks() []runner.HealthCheck
	// Teardown is the builder, its network and state volume, in that order.
	Teardown() []runner.TeardownItem
	// Stop ends the area's goroutines.
	Stop()
}

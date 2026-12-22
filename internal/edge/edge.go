// Package edge is the target's networking toward the platform: DNS, the node
// tunnel, the lease containers' resolvers, and the UDP conntrack sweep.
//
// Java classes this area ports: PlatformDns, NodeTunnel, NodeTunnelFile,
// NodeTunnelUpdate, NodeResolvers, SteadyResolvers, UdpConntrackSweep.
package edge

import (
	"context"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Edge is the area's interface; every method is quick.
type Edge interface {
	// Start runs NodeTunnelUpdate and UdpConntrackSweep after an Ack (idempotent).
	Start(ctx context.Context)
	// Stop ends them.
	Stop()
	// SuccessorNetworking is how a successor runner container is networked:
	// PlatformDns found -> (its dns, [qits-private]); an overlay without it ->
	// None; otherwise the node tunnel's resolvers.
	SuccessorNetworking(ctx context.Context) runner.SuccessorNetworking
	// Resolvers is the DNS servers a lease container gets (SteadyResolvers),
	// empty for docker's default. The leases area calls it.
	Resolvers(ctx context.Context) []string
	// Checks is the area's health checks: "network", "resolvers".
	Checks() []runner.HealthCheck
}

// Package facts is what the runner observes on its node: container events,
// the kernel log, memory and CPU samples, cgroup memory, KVM, the host facts.
//
// Java classes this area ports: ContainerEvents, KernelLog,
// KernelLogSettings (parsing already in internal/settings), MemorySampler,
// CgroupMemory, CgroupSettings (parsing already in internal/settings),
// KvmProbe, TargetHealthChecks (the registration order lives in
// internal/dispatch; this area adds checks of its own only if the Java has
// them), HostFacts (session.ReadHostFacts already), Telemetry (toolkit: the
// resource attributes the OTLP shipper sends).
package facts

import (
	"context"

	"qits.wohlben.eu/qits-system-golib/protocol"
)

// Facts is the area's interface; every method is quick (sampling runs on the
// area's own goroutines started by Start).
type Facts interface {
	// Start runs ContainerEvents, KernelLog and MemorySampler.
	Start(ctx context.Context)
	// Stop ends them.
	Stop()
	// KVM reports /dev/kvm usable (the Hello's kvm capability).
	KVM() bool
	// CgroupDriver takes docker info's CgroupDriver (systemd or cgroupfs).
	CgroupDriver(driver string)
	// NodeMemory is the inventory's node memory and CPU facts; nil is none.
	NodeMemory(ctx context.Context) *protocol.NodeMemory
	// Enrich adds each lease's memory facts (oomKills, oomEvents,
	// memoryPeakBytes, oomKilled, memoryLimitBytes) to the reports.
	Enrich(ctx context.Context, reports []protocol.LeaseReport) []protocol.LeaseReport
}

package housekeeping

import "qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"

// Root is one runner kind's roots, as its identity spells them. Java:
// KnownRunnerNamespaces.Root.
type Root struct {
	Kind, EnvPrefix, LabelRoot, NamePrefix string
}

// The roots of every runner kind on the estate, in one list, so that two kinds
// sharing one node cannot be given roots where one reaches into the other: no
// root here is a prefix of another, by label, by name or by environment (the
// test asserts it). A new runner kind joins this list in the commit that
// introduces it. Java: KnownRunnerNamespaces.
var (
	RootCI           = Root{"ci", "QITS_CI_RUNNER_", "qits.ci.runner", "qits-ci-runner"}
	RootWorkspaces   = Root{"workspaces", "QITS_WORKSPACES_RUNNER_", "qits.workspaces.runner", "qits-workspaces-runner"}
	RootProjectsDesk = Root{"projects-desk", "QITS_PROJECTS_DESK_RUNNER_", "qits.projects.desk.runner", "qits-projects-desk-runner"}
	RootHarness      = Root{"harness", "QITS_HARNESS_RUNNER_", "qits.harness.runner", "qits-harness-runner"}
	// RootSystem is this runner's: kind targets, not system, because that is what it runs.
	RootSystem = Root{"targets", "QITS_SYSTEM_RUNNER_", "qits.system.runner", "qits-system-runner"}
)

// AllRoots is every kind on the estate.
var AllRoots = []Root{RootCI, RootWorkspaces, RootProjectsDesk, RootHarness, RootSystem}

// HostCgroupReaders, KernelLogReaders and KVMUsers are the kinds whose runner
// container is handed the node's cgroup tree, /dev/kmsg and /dev/kvm: only
// this runner's.
var (
	HostCgroupReaders = []Root{RootSystem}
	KernelLogReaders  = []Root{RootSystem}
	KVMUsers          = []Root{RootSystem}
)

// MatchesIdentity reports whether r has exactly this binary's roots.
func (r Root) MatchesIdentity() bool {
	return r.Kind == identity.Kind && r.EnvPrefix == identity.EnvPrefix &&
		r.LabelRoot == identity.LabelRoot && r.NamePrefix == identity.NamePrefix
}

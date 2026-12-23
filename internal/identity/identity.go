// Package identity is the target runner's names: its env prefix, its labels,
// its container, helper and volume names. Java: the toolkit's RunnerIdentity
// with SystemRunnerIdentity.IDENTITY's values, which come from
// qits-system-golib's protocol constants so the server and the runner never
// spell them apart.
//
// Every name here is part of the install contract
// (qits-system-goservice internal/runner/runner-install.sh.tmpl) and of the
// Java runner's estate on a node, which a Go runner takes over in place: none
// may change.
package identity

import (
	"fmt"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-system-golib/protocol"
)

const (
	// Kind is the runner kind the server knows it by.
	Kind = protocol.Kind
	// EnvPrefix prefixes every setting: QITS_SYSTEM_RUNNER_.
	EnvPrefix = protocol.EnvPrefix
	// LabelRoot is the owner label key, its value the runner id.
	LabelRoot = protocol.LabelRoot
	// NamePrefix prefixes every docker object name the runner makes.
	NamePrefix = protocol.NamePrefix
	// ImageRepository is this runner's image repository, below the registry. It is not
	// protocol.ImageRepository (the Java runner's qits/qits-system-runner): the Go runner publishes
	// under its own name during the staged rollout (.config/qits/release.yml), so its housekeeping
	// keeps and removes only its own images and never a Java runner's.
	ImageRepository = "qits/qits-system-runner-go"
	// StateDir is where the state volume is mounted, the default of STATE_DIR.
	StateDir = protocol.StateDir
	// RegisterPath is the registration door, {id} the runner id.
	RegisterPath = protocol.RegisterPath
	// ServiceName is the OTLP service.name and node-records service.
	ServiceName = protocol.ServiceName
	// WorkLabelSuffix names the work label: qits.system.runner.lease.
	WorkLabelSuffix = protocol.WorkLabelSuffix
	// CapabilityVersion is the protocol version this binary speaks.
	CapabilityVersion = protocol.CapabilityVersion
	// LogName is what log lines call the runner. Java: identity.logName().
	LogName = "targets-runner"
	// HostName is what log lines call the server. Java: identity.hostName().
	HostName = "qits-targets"
	// HostCgroup is where the install script mounts the node's cgroup v2 tree.
	HostCgroup = "/qits/host-cgroup"
)

// purpose is a node object's purpose word. Java: RunnerIdentity.PURPOSE.
var purpose = regexp.MustCompile(`^[a-z][a-z0-9-]{0,40}$`)

// Env is the full name of setting name: Env("SLOTS") is QITS_SYSTEM_RUNNER_SLOTS.
func Env(name string) string { return EnvPrefix + name }

// RegisterURL is the registration door for runnerID below base.
func RegisterURL(base, runnerID string) string {
	return strings.TrimRight(base, "/") + strings.ReplaceAll(RegisterPath, "{id}", runnerID)
}

// OwnerLabel is qits.system.runner: its value the runner id, on every object the runner owns.
func OwnerLabel() string { return LabelRoot }

// WorkLabel is qits.system.runner.lease: which lease a workload belongs to.
func WorkLabel() string { return LabelRoot + "." + WorkLabelSuffix }

// ProcessLabel is qits.system.runner.process: on the runner's own container, its value the id.
func ProcessLabel() string { return LabelRoot + ".process" }

// VersionLabel is qits.system.runner.version: which version a runner container runs.
func VersionLabel() string { return LabelRoot + ".version" }

// KeeperLabel is qits.system.runner.keeper: on a standing container of the
// runner's own that belongs to no lease, its value what it keeps (qits-5028).
// The leftover sweep never takes one for a stuck helper.
func KeeperLabel() string { return LabelRoot + ".keeper" }

// DecommissionLabel marks the decommission helper.
func DecommissionLabel() string { return LabelRoot + ".decommission" }

// SelfUpdateLabel is the capability label a deployer-managed runner advertises as "false".
func SelfUpdateLabel() string { return LabelRoot + ".self-update" }

// DriverNamespace is the integrations-golib docker driver's label namespace: "qits.system.runner.".
func DriverNamespace() string { return LabelRoot + "." }

// ID8 is the first eight characters of runnerID, the part every derived name carries.
// It panics on an empty id, which settings never let through.
func ID8(runnerID string) string {
	if runnerID == "" {
		panic("a derived name needs an id to take its first eight characters from")
	}
	if len(runnerID) > 8 {
		return runnerID[:8]
	}
	return runnerID
}

// ContainerName is qits-system-runner-<id8>-<version>: the runner container of version.
func ContainerName(runnerID, version string) string {
	return NamePrefix + "-" + ID8(runnerID) + "-" + version
}

// HelperName is qits-system-runner-<id8>-decommission.
func HelperName(runnerID string) string { return NamePrefix + "-" + ID8(runnerID) + "-decommission" }

// StateVolume is qits-system-runner-state-<id8>, the volume mounted at StateDir.
func StateVolume(runnerID string) string { return NamePrefix + "-state-" + ID8(runnerID) }

// NodeName is qits-system-runner-<purpose>-<id8>: a node object of the runner's.
func NodeName(runnerID, purposeWord string) (string, error) {
	if !purpose.MatchString(purposeWord) {
		return "", fmt.Errorf("purpose is not [a-z][a-z0-9-]{0,40}: '%s'", purposeWord)
	}
	return NamePrefix + "-" + purposeWord + "-" + ID8(runnerID), nil
}

// MustNodeName is NodeName for a constant purpose.
func MustNodeName(runnerID, purposeWord string) string {
	n, err := NodeName(runnerID, purposeWord)
	if err != nil {
		panic(err)
	}
	return n
}

// Image is <registry>/qits/qits-system-runner-go:<version>.
func Image(registry, version string) string {
	return strings.TrimRight(registry, "/") + "/" + ImageRepository + ":" + version
}

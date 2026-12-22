package leases

import (
	"context"
	"fmt"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// NetworkPurpose is the lease network's purpose in qits-system-runner-<purpose>-<id8>.
const NetworkPurpose = "leases"

// ICCOption is docker's bridge option that, false, cuts traffic between two containers on it.
const ICCOption = "com.docker.network.bridge.enable_icc"

// platformNames are the build plane's platform names, never the runner's to create.
var platformNames = map[string]bool{"qits-buildkitd": true, "qits-buildkitd-state": true}

// Network is the network WORKSPACE and DESK leases (and every other type this
// runner runs) start on (qits-2269): qits-system-runner-leases-<id8>, a
// user-defined bridge of the runner's own, so docker writes its embedded
// resolver into a lease's resolv.conf from the first instant. A read-only
// network inspect first, a create only when docker says there is none, and an
// "already exists" answer is the state asked for. Asked at every create, never
// cached. Java: LeaseNetwork.
//
// The Java ensure is synchronized, node-wide, so two leases created at once
// make it once. Here it is not: two concurrent creates both try, and the
// second's "already exists" counts as made, so no lease waits on another's
// docker call.
type Network struct {
	targetID string
	docker   *runner.Docker
	name     string
}

// NetworkName is qits-system-runner-leases-<id8>, refused unless it is the runner's own.
func NetworkName(targetID string) (string, error) {
	name, err := identity.NodeName(targetID, NetworkPurpose)
	if err != nil {
		return "", err
	}
	if platformNames[name] || !strings.HasPrefix(name, identity.NamePrefix+"-") {
		return "", fmt.Errorf("%s is not this runner's to create", name)
	}
	return name, nil
}

// NewNetwork is the target's lease network.
func NewNetwork(targetID string, d *runner.Docker) (*Network, error) {
	name, err := NetworkName(targetID)
	if err != nil {
		return nil, err
	}
	return &Network{targetID: targetID, docker: d, name: name}, nil
}

// Name is the network's name.
func (n *Network) Name() string { return n.name }

// Teardown is the decommission's: removed after the containers on it.
func (n *Network) Teardown() runner.TeardownItem {
	return runner.TeardownItem{Kind: runner.TeardownNetwork, Name: n.name}
}

// CreateArgv is the one create: a bridge, owner-labelled, with inter-container traffic off.
func (n *Network) CreateArgv() ([]string, error) {
	return n.docker.Argv.BridgeNetworkCreate(
		[]docker.KeyValue{{Key: identity.OwnerLabel(), Value: n.targetID}},
		[]docker.KeyValue{{Key: ICCOption, Value: "false"}}, n.name)
}

// networkAbsent is docker's answer that the network is not there, never a timeout. Java: BuildPlane.absent.
func networkAbsent(r runner.DockerResult) bool {
	d := strings.ToLower(r.Detail())
	return !r.TimedOut && (strings.Contains(d, "no such object") || strings.Contains(d, "no such container") ||
		strings.Contains(d, "no such network") || strings.Contains(d, "not found"))
}

// Ensure makes the network when docker says it is absent. "" when a lease may
// run on it; else why not, with docker's words: the lease then waits or fails,
// and never falls back to bridge.
func (n *Network) Ensure(ctx context.Context) string {
	inspected := n.docker.Run(ctx, n.docker.Argv.SwarmNetworkInspect(n.name, "{{.Driver}}"))
	if inspected.OK() {
		return ""
	}
	if !networkAbsent(inspected) {
		return "docker could not say whether " + n.name + " exists: " + inspected.Detail()
	}
	argv, err := n.CreateArgv()
	if err != nil {
		return "could not create the lease network " + n.name + ": " + err.Error()
	}
	created := n.docker.Run(ctx, argv)
	if !created.OK() && !strings.Contains(created.Detail(), "already exists") {
		return "could not create the lease network " + n.name + ": " + created.Detail()
	}
	return ""
}

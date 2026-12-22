package selfupdate

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// Every docker command line the runner runs on its own node to replace itself
// and to remove itself, as pure functions: values in, argv out, asserted
// element for element in the suite. Java: the toolkit's LifecycleArgv, for
// the system runner's identity (it reads the host's cgroups, the kernel log
// and uses kvm: KnownRunnerNamespaces lists SYSTEM for all three).
//
// The belts run here first, so a refusal names the toolkit's what; the
// spelling is integrations-golib's docker.Argv / HostRun, which belts again.
// No --rm but on the two probes, no name= filter, no image rm -f, no prune,
// and no named volume rm or network rm outside the runner's name prefix.

const (
	// DockerSocket is the host docker socket, on both sides of the bind.
	DockerSocket = "/var/run/docker.sock"
	// HostCgroupBind is the node's cgroup v2 tree, read-only, where the runner samples it.
	HostCgroupBind = "/sys/fs/cgroup:" + identity.HostCgroup + ":ro"
	// KernelLog is the node's kernel log.
	KernelLog = "/dev/kmsg"
	// KernelLogDevice is --device's value for it.
	KernelLogDevice = KernelLog + ":" + KernelLog + ":r"
	// KernelLogCapability is --cap-add's value for it (kernel.dmesg_restrict).
	KernelLogCapability = "SYSLOG"
	// KVM is the node's kvm device, and --device's value for it.
	KVM = "/dev/kvm"
)

var (
	beltName     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
	beltImage    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/@+-]{0,511}$`)
	beltEnvKey   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,255}$`)
	beltLabelKey = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,255}$`)
	beltVersion  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// ErrBelt matches every refusal of a belt here.
var ErrBelt = errors.New("refused by a belt")

type beltError struct{ msg string }

func (e *beltError) Error() string        { return e.msg }
func (e *beltError) Is(target error) bool { return target == ErrBelt }

func refused(format string, args ...any) error { return &beltError{fmt.Sprintf(format, args...)} }

func require(belt *regexp.Regexp, what, value string) (string, error) {
	if !belt.MatchString(value) {
		return "", refused("invalid %s: '%s'", what, value)
	}
	return value, nil
}

func oneLine(what, value string) (string, error) {
	if strings.ContainsAny(value, "\n\r") {
		return "", refused("invalid %s: it spans lines", what)
	}
	return value, nil
}

// RequireVersion is a runner version, as a container name and a label value take it.
func RequireVersion(version string) (string, error) {
	return require(beltVersion, "runner version", version)
}

// RequireImage is the image belt.
func RequireImage(image string) (string, error) { return require(beltImage, "image", image) }

// RequireRunnerID is a runner id, as a label value and a derived name take it.
func RequireRunnerID(runnerID string) (string, error) {
	return require(beltName, "runner id", runnerID)
}

// ContainerName is identity.ContainerName, belted: the install script composes the same string.
func ContainerName(runnerID, version string) (string, error) {
	if _, err := RequireRunnerID(runnerID); err != nil {
		return "", err
	}
	if _, err := RequireVersion(version); err != nil {
		return "", err
	}
	return require(beltName, "container name", identity.ContainerName(runnerID, version))
}

// HelperName is identity.HelperName, belted.
func HelperName(runnerID string) (string, error) {
	if _, err := RequireRunnerID(runnerID); err != nil {
		return "", err
	}
	return require(beltName, "container name", identity.HelperName(runnerID))
}

// OwnsName reports whether name is one this runner may remove by name: it starts with <namePrefix>-.
func OwnsName(name string) bool { return strings.HasPrefix(name, identity.NamePrefix+"-") }

func requireOwned(what, name string) (string, error) {
	if _, err := require(beltName, what, name); err != nil {
		return "", err
	}
	if !OwnsName(name) {
		return "", refused("%s '%s' does not start with %s-, so it is not this runner's to remove",
			what, name, identity.NamePrefix)
	}
	return name, nil
}

// ProcessFormat is one line per runner container: id, version label, state, image.
func ProcessFormat() string {
	return `{{.ID}}|{{.Label "` + identity.VersionLabel() + `"}}|{{.State}}|{{.Image}}`
}

// InspectSelf is the runner's own container, whole: never --format, since a
// template refuses a key the container's shape omits.
func InspectSelf(a docker.Argv, containerID string) ([]string, error) {
	if _, err := require(beltName, "container id", containerID); err != nil {
		return nil, err
	}
	return a.InspectDocument(containerID)
}

// ImageConfig is the image the runner's own container was started from, whole.
func ImageConfig(a docker.Argv, image string) ([]string, error) {
	if _, err := RequireImage(image); err != nil {
		return nil, err
	}
	return a.ImageInspectDocument(image)
}

// RepoDigests is the registry digests a pulled image is known under.
func RepoDigests(a docker.Argv, image string) ([]string, error) {
	if _, err := RequireImage(image); err != nil {
		return nil, err
	}
	return a.ImageInspectFormat(image, "{{json .RepoDigests}}")
}

// State is where a container is in its life: running, exited, restarting, ...
func State(a docker.Argv, containerID string) ([]string, error) {
	if _, err := require(beltName, "container id", containerID); err != nil {
		return nil, err
	}
	return a.SwarmContainerInspect(containerID, "{{.State.Status}}"), nil
}

// Pull fetches image under the docker client config in configDir ("" is the host's own).
func Pull(a docker.Argv, configDir, image string) ([]string, error) {
	if _, err := RequireImage(image); err != nil {
		return nil, err
	}
	return a.PullWithConfig(configDir, image)
}

// NoRestart takes the restart policy off a container, so its next exit is its last.
func NoRestart(a docker.Argv, containerID string) ([]string, error) {
	if _, err := require(beltName, "container id", containerID); err != nil {
		return nil, err
	}
	return a.UpdateRestartNo(containerID)
}

// Rm removes a container, running or not: an id this runner just listed by its
// own label, or a name it derived. Never a name a frame or a domain supplied.
func Rm(a docker.Argv, idOrDerivedName string) ([]string, error) {
	if _, err := require(beltName, "container", idOrDerivedName); err != nil {
		return nil, err
	}
	return a.RmReferences([]string{idOrDerivedName})
}

// PsProcess is every runner container of runnerID, by the process label (never
// the owner label), one line each in ProcessFormat. The filter is last.
func PsProcess(a docker.Argv, runnerID string) ([]string, error) {
	if _, err := RequireRunnerID(runnerID); err != nil {
		return nil, err
	}
	return a.PsFormatFirst(true, ProcessFormat(), []string{"label=" + identity.ProcessLabel() + "=" + runnerID})
}

// Successor is what RunSuccessor needs beyond the spec.
type Successor struct {
	RunnerID string
	Version  string
	Image    string
	// DNS is the resolvers decided for this rollover, one --dns each in order; never inherited.
	DNS []string
	// NodeGivesKernelLog / NodeGivesKVM: a probe just showed the node can hand the device over.
	NodeGivesKernelLog bool
	NodeGivesKVM       bool
}

// RunSuccessor is the successor's whole docker run: the container contract,
// everything that does not depend on the image taken from the running
// container, only the name, image and version label new. The restart policy,
// binds and mounts are carried; the host-cgroup bind is added after the binds
// unless one already lands there; the kernel log (device and SYSLOG) and kvm
// right after, where the running container has them or a probe said the node
// can; the network only when it is not docker's default; the env the container
// was given, sorted, never the registration token; the labels likewise, the
// process and version labels set here and the owner and work labels dropped.
func RunSuccessor(a docker.Argv, s Successor, self SelfSpec) ([]string, error) {
	name, err := ContainerName(s.RunnerID, s.Version)
	if err != nil {
		return nil, err
	}
	run := docker.HostRunDetachedSpec(name, s.Image)
	restart, err := oneLine("restart policy", self.Restart)
	if err != nil {
		return nil, err
	}
	run.Restart(restart)
	if n := self.Network; n != "" && n != "default" && n != "bridge" {
		if _, err := require(beltName, "network", n); err != nil {
			return nil, err
		}
		run.Network(n)
	}
	for _, server := range s.DNS {
		if _, err := docker.RequireDNSServer(server); err != nil {
			return nil, err
		}
		run.DNS(server)
	}
	labels := map[string]string{}
	for key, value := range self.Labels {
		if key == identity.OwnerLabel() || key == identity.WorkLabel() {
			continue
		}
		if _, err := require(beltLabelKey, "label key", key); err != nil {
			return nil, err
		}
		if _, err := oneLine("label value", value); err != nil {
			return nil, err
		}
		labels[key] = value
	}
	labels[identity.ProcessLabel()] = s.RunnerID
	labels[identity.VersionLabel()] = s.Version
	for _, key := range sortedKeys(labels) {
		run.Label(key, labels[key])
	}
	for _, bind := range self.Binds {
		if _, err := oneLine("bind", bind); err != nil {
			return nil, err
		}
		run.Volume(bind)
	}
	if !landsAt(self, identity.HostCgroup) {
		run.Volume(HostCgroupBind)
	}
	if self.KernelLog || s.NodeGivesKernelLog {
		run.Device(KernelLogDevice)
		run.CapAdd(KernelLogCapability)
	}
	if self.KVM || s.NodeGivesKVM {
		run.Device(KVM)
	}
	for _, mount := range self.Mounts {
		if _, err := oneLine("mount", mount); err != nil {
			return nil, err
		}
		run.Mount(mount)
	}
	token := identity.Env(settings.RegistrationToken)
	for _, key := range sortedKeys(self.Env) {
		if key == token {
			continue
		}
		if _, err := require(beltEnvKey, "environment key", key); err != nil {
			return nil, err
		}
		value, err := oneLine("environment value", self.Env[key])
		if err != nil {
			return nil, err
		}
		run.Env(key, value)
	}
	if _, err := RequireImage(s.Image); err != nil {
		return nil, err
	}
	return a.HostRun(run.Build())
}

// CreateSuccessor is RunSuccessor flag for flag as a docker create
// (qits-2775): for a successor that joins networks before its start.
func CreateSuccessor(a docker.Argv, s Successor, self SelfSpec) ([]string, error) {
	run, err := RunSuccessor(a, s, self)
	if err != nil {
		return nil, err
	}
	if len(run) < 3 || run[1] != "run" || run[2] != "-d" {
		return nil, fmt.Errorf("a successor's run does not start with `run -d`: %v", run)
	}
	return append([]string{run[0], "create"}, run[3:]...), nil
}

// KernelLogProbe is whether this node can hand a container its kernel log
// (qits-3206): the successor's image in its version-printing mode, with the
// two flags, on no network, removed by docker when it ends.
func KernelLogProbe(a docker.Argv, image string) ([]string, error) {
	if _, err := RequireImage(image); err != nil {
		return nil, err
	}
	return a.HostRun(docker.HostRunRemovedSpec(image).Network("none").Device(KernelLogDevice).
		CapAdd(KernelLogCapability).Env(identity.Env(settings.PrintVersion), "true").Build())
}

// KVMProbe is KernelLogProbe with --device /dev/kvm in place of its flags (qits-2397).
func KVMProbe(a docker.Argv, image string) ([]string, error) {
	if _, err := RequireImage(image); err != nil {
		return nil, err
	}
	return a.HostRun(docker.HostRunRemovedSpec(image).Network("none").Device(KVM).
		Env(identity.Env(settings.PrintVersion), "true").Build())
}

// JoinSuccessor joins a created successor to network before its start, by the id docker create printed.
func JoinSuccessor(a docker.Argv, network, successorID string) ([]string, error) {
	if _, err := require(beltName, "network", network); err != nil {
		return nil, err
	}
	if _, err := require(beltName, "successor id", successorID); err != nil {
		return nil, err
	}
	return a.NetworkConnect(network, successorID)
}

// StartSuccessor starts a created successor, by the id docker create printed.
func StartSuccessor(a docker.Argv, successorID string) ([]string, error) {
	if _, err := require(beltName, "successor id", successorID); err != nil {
		return nil, err
	}
	return a.Start(successorID)
}

// RunDecommissioner is the decommission helper's whole docker run: the
// runner's own image by id, in helper mode, with the docker socket and
// nothing else. No restart policy, no network, no --rm: the helper removes
// itself last, only once everything else is gone. volume "" and an empty
// teardown are left out.
func RunDecommissioner(a docker.Argv, runnerID, image, volume string, teardown []runner.TeardownItem) ([]string, error) {
	name, err := HelperName(runnerID)
	if err != nil {
		return nil, err
	}
	run := docker.HostRunDetachedSpec(name, image).Network("none").
		Label(identity.DecommissionLabel(), runnerID).
		Volume(DockerSocket+":"+DockerSocket).
		Env(identity.Env(settings.Decommission), runnerID)
	if volume != "" {
		if _, err := require(beltName, "volume", volume); err != nil {
			return nil, err
		}
		run.Env(identity.Env(settings.DecommissionVolume), volume)
	}
	if len(teardown) > 0 {
		encoded, err := EncodeTeardown(teardown)
		if err != nil {
			return nil, err
		}
		run.Env(identity.Env(settings.DecommissionTeardown), encoded)
	}
	if _, err := RequireImage(image); err != nil {
		return nil, err
	}
	return a.HostRun(run.Build())
}

// VolumeRm removes a named volume, refused unless the name starts with <namePrefix>-.
func VolumeRm(a docker.Argv, volume string) ([]string, error) {
	if _, err := requireOwned("volume", volume); err != nil {
		return nil, err
	}
	return a.VolumeRm(volume)
}

// Teardown removes one teardown item by its exact name with the verb its kind
// picks, refused unless the name starts with <namePrefix>-.
func Teardown(a docker.Argv, item runner.TeardownItem) ([]string, error) {
	kind := strings.ToLower(string(item.Kind))
	name, err := requireOwned("teardown "+kind, item.Name)
	if err != nil {
		return nil, err
	}
	switch item.Kind {
	case runner.TeardownContainer:
		return a.RmReferences([]string{name})
	case runner.TeardownVolume:
		return a.VolumeRm(name)
	case runner.TeardownNetwork:
		return a.NetworkRm(name)
	}
	return nil, refused("teardown item %s has no known type", item.Name)
}

// EncodeTeardown is <type>:<name>,... for DECOMMISSION_TEARDOWN.
func EncodeTeardown(items []runner.TeardownItem) (string, error) {
	encoded := make([]string, 0, len(items))
	for _, item := range items {
		kind := strings.ToLower(string(item.Kind))
		if _, err := require(beltName, "teardown "+kind, item.Name); err != nil {
			return "", err
		}
		encoded = append(encoded, kind+":"+item.Name)
	}
	return strings.Join(encoded, ","), nil
}

// DecodeTeardown is EncodeTeardown's inverse, for the helper. An entry it
// cannot read is refused with the reason, never guessed at.
func DecodeTeardown(value string) ([]runner.TeardownItem, error) {
	var items []runner.TeardownItem
	if strings.TrimSpace(value) == "" {
		return items, nil
	}
	for _, entry := range strings.Split(strings.TrimSpace(value), ",") {
		colon := strings.IndexByte(entry, ':')
		if colon <= 0 {
			return nil, refused("teardown entry '%s' is not <type>:<name>", entry)
		}
		var kind runner.TeardownKind
		switch strings.ToUpper(entry[:colon]) {
		case string(runner.TeardownContainer):
			kind = runner.TeardownContainer
		case string(runner.TeardownVolume):
			kind = runner.TeardownVolume
		case string(runner.TeardownNetwork):
			kind = runner.TeardownNetwork
		default:
			return nil, refused("teardown entry '%s' has no known type", entry)
		}
		name, err := require(beltName, "teardown name", entry[colon+1:])
		if err != nil {
			return nil, err
		}
		items = append(items, runner.TeardownItem{Kind: kind, Name: name})
	}
	return items, nil
}

// landsAt reports whether a bind (source:target[:options]) or a mount
// (...,target=<target>,...) already lands on target: docker refuses a second.
func landsAt(self SelfSpec, target string) bool {
	for _, bind := range self.Binds {
		parts := strings.Split(bind, ":")
		if len(parts) >= 2 && parts[1] == target {
			return true
		}
	}
	for _, mount := range self.Mounts {
		for _, option := range strings.Split(mount, ",") {
			if option == "target="+target {
				return true
			}
		}
	}
	return false
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

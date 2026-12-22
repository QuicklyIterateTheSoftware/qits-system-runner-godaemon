package leases

import (
	"context"
	"os"
	"regexp"
	"strings"
	"sync"
	"syscall"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// The ports are what the leases area takes from the other areas, each a small
// interface. Every one is optional: DepsOf finds them on whatever area values
// wiring hands it, and a missing one has the behaviour named on it.

// Resolvers is the node's resolver choice (edge: NodeResolvers.last). Its
// first address is what a lease's resolvers are stale against. Missing: no
// lease is ever stale.
type Resolvers interface {
	Resolvers(ctx context.Context) []string
}

// KVMDevices is the node's kvm device (facts: KvmProbe.probe), ok false when
// it has none. Missing: a facts value with KVM() true has the host's
// /dev/kvm probed here (HostKVM); otherwise none.
type KVMDevices interface {
	KVMDevice() (path string, gid int, ok bool)
}

// kvmFlag is facts.Facts' KVM().
type kvmFlag interface{ KVM() bool }

// BuildPlane is what an IMAGE_BUILD lease needs of the build plane (buildplane:
// BuildPlane). Missing: an IMAGE_BUILD lease fails, saying the plane is not there.
type BuildPlane interface {
	// LeaseNetwork is the build network and the address the builder answers on.
	LeaseNetwork() (network, address string)
	// BuilderImage is the builder's image, "" for none.
	BuilderImage() string
	// BuilderImagePresent reports whether the builder's image is on the node.
	BuilderImagePresent(ctx context.Context) bool
	// PullBuilderImage pulls it; "" on success, else docker's words.
	PullBuilderImage(ctx context.Context) string
	// EnsureBuilder brings the builder up; "" when it is, else why not.
	EnsureBuilder(ctx context.Context) string
	// ConnectBuilder joins a lease container to the build network; "" or why not.
	ConnectBuilder(ctx context.Context, container string) string
	// RegistryToml is the shared builder's registry tables now; "" for none.
	RegistryToml() string
}

// Networking is the edge's say in a lease container's networking at its
// create (edge: PlatformDns.apply then NodeTunnel.apply). refusal non-empty:
// the lease cannot be made now (an overlay without qits-dns). Missing: the
// spec runs as SlotPolicy made it, on the lease network with no resolvers.
type Networking interface {
	ApplyNetworking(ctx context.Context, spec docker.ContainerSpec, name string) (out docker.ContainerSpec, refusal string)
}

// Mirror is what a lease takes of the node mirror (nodemirror:
// NodeMirrorPlane.artifactsFor, NodeGitObjectsView). Missing: every spec's
// own artifacts values, no wait for the mirror's git, no objects.
type Mirror interface {
	// Artifacts is the mirror's values a lease created now gets for its type's NodeArtifacts; nil for none.
	Artifacts(kind names.NodeArtifacts) map[string]string
	// GitWaits is why a lease's create waits for the mirror's git (qits-4030); "" when it need not.
	GitWaits(policy *slots.Policy, entry protocol.LeaseEntry) string
	// GitObjects is what of the mirror's git a release container sees (qits-3545): its env and views.
	GitObjects(policy *slots.Policy, entry protocol.LeaseEntry) (env map[string]string, views []docker.VolumeView)
	// ReleaseWaits is why a release command waits for the mirror now (qits-3986); "" when it need not.
	ReleaseWaits() string
}

// FirstRun writes claude's first-run keys on the credential volume before an
// agent lease mounts it (signin: ClaudeFirstRun.ensure, qits-2088). Missing:
// nothing is written; the login probe's own run does it.
type FirstRun interface {
	EnsureFirstRun(ctx context.Context, driver docker.ContainersDriver, image string) runner.DockerResult
}

// Registry pulls a lease's image under the session's registry login (signin:
// RegistryLogin). "" on success, else docker's words. Missing: a plain docker
// pull under the pull deadline.
type Registry interface {
	PullImage(ctx context.Context, image string) string
}

// Deps is the leases area's collaborators beyond runner.Env. Every field is optional.
type Deps struct {
	Resolvers  Resolvers
	KVM        func() *slots.KVMDevice
	BuildPlane BuildPlane
	Networking Networking
	Mirror     Mirror
	FirstRun   FirstRun
	Registry   Registry
	// OwnImage is the image this runner's container runs, "" while it cannot
	// be told. Missing: read once docker answers, from this process's container.
	OwnImage func(ctx context.Context) string
}

// DepsOf finds the ports on the area values given (edge, facts, buildplane,
// nodemirror, signin, ...): each value that implements one serves it, the
// first one found winning.
func DepsOf(areas ...any) Deps {
	var d Deps
	var flag kvmFlag
	for _, a := range areas {
		if a == nil {
			continue
		}
		if v, ok := a.(Resolvers); ok && d.Resolvers == nil {
			d.Resolvers = v
		}
		if v, ok := a.(KVMDevices); ok && d.KVM == nil {
			d.KVM = func() *slots.KVMDevice {
				if path, gid, ok := v.KVMDevice(); ok {
					return &slots.KVMDevice{Path: path, GID: gid}
				}
				return nil
			}
		}
		if v, ok := a.(kvmFlag); ok && flag == nil {
			flag = v
		}
		if v, ok := a.(BuildPlane); ok && d.BuildPlane == nil {
			d.BuildPlane = v
		}
		if v, ok := a.(Networking); ok && d.Networking == nil {
			d.Networking = v
		}
		if v, ok := a.(Mirror); ok && d.Mirror == nil {
			d.Mirror = v
		}
		if v, ok := a.(FirstRun); ok && d.FirstRun == nil {
			d.FirstRun = v
		}
		if v, ok := a.(Registry); ok && d.Registry == nil {
			d.Registry = v
		}
	}
	if d.KVM == nil && flag != nil {
		d.KVM = func() *slots.KVMDevice {
			if !flag.KVM() {
				return nil
			}
			return HostKVM()
		}
	}
	return d
}

// HostKVM is the host's /dev/kvm when it is a character device this process
// can open read-write, with its numeric group; nil otherwise. Java: KvmProbe.HOST.
func HostKVM() *slots.KVMDevice {
	var st syscall.Stat_t
	if err := syscall.Stat(names.KVMDevice, &st); err != nil || st.Mode&syscall.S_IFMT != syscall.S_IFCHR {
		return nil
	}
	f, err := os.OpenFile(names.KVMDevice, os.O_RDWR, 0)
	if err != nil {
		return nil
	}
	_ = f.Close()
	return &slots.KVMDevice{Path: names.KVMDevice, GID: int(st.Gid)}
}

var (
	mountedID = regexp.MustCompile(`/containers/([0-9a-f]{64})/(?:hostname|hosts|resolv\.conf)\s`)
	shortID   = regexp.MustCompile(`^[0-9a-f]{12,64}$`)
)

// selfContainer is this process's container id from /proc/self/mountinfo, then
// HOSTNAME when it looks like an id; "" outside a container. Java: SelfContainer.detect.
func selfContainer() string {
	mountinfo, _ := os.ReadFile("/proc/self/mountinfo")
	if m := mountedID.FindStringSubmatch(string(mountinfo)); m != nil {
		return m[1]
	}
	if h := strings.TrimSpace(os.Getenv("HOSTNAME")); shortID.MatchString(h) {
		return h
	}
	return ""
}

// ownImage is the image this process's container runs, read once docker
// answered and kept. Java: NodeMirrorPlane.ownImage.
type ownImage struct {
	docker *runner.Docker
	self   func() string
	mu     sync.Mutex
	image  string
}

func (o *ownImage) get(ctx context.Context) string {
	if known := o.known(); known != "" {
		return known
	}
	self := o.self()
	if self == "" {
		return ""
	}
	argv, err := o.docker.Argv.InspectTypeContainerFormat(self, "{{.Config.Image}}")
	if err != nil {
		return ""
	}
	// no lock across the call: two callers may both ask, and both read the same answer
	r := o.docker.Run(ctx, argv)
	image := strings.TrimSpace(r.Stdout)
	if !r.OK() || image == "" {
		return ""
	}
	o.mu.Lock()
	o.image = image
	o.mu.Unlock()
	return image
}

// known is the image read before, "" when none was.
func (o *ownImage) known() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.image
}

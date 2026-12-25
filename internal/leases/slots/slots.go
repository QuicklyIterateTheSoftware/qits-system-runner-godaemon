// Package slots is what a lease's container is allowed to be, per slot type:
// the part of a container no frame can say. Java: SlotPolicy (with
// UserNamespaceProfile in userns.go and LegacyAdoption in adoption.go).
//
// A LeaseSpec carries an image, an environment, a user and limits; every
// mount, network, capability, --init and restart flag is this table's, fixed
// in the runner, so a spec relayed by qits-system can never ask for a docker
// socket, a host path or another tenant's volume. The table (README "Slot
// policies"):
//
//	                   WORKSPACE                RELEASE
//	image prefix       Ack.slotImages.workspace Ack.slotImages.release, a directory
//	user               spec, never 0            spec, never 0
//	/claude-home       credential volume, rw    never
//	session files      the project's, rw        never
//	/workspace         work volume              work volume
//	work volume        ws-<rowId>               rel-<request>
//	caches             m2, pnpm                 none
//	/run/qits-node     node-git volume          never
//	artifacts          artifacts.env there      the node's in the spec env
//	networks           the lease network        the lease network
//	BUILDKIT_HOST      never                    never
//	QITS_LEASE_ID /    never                    always (also PREPARER):
//	QITS_TARGET_ID                              the lease and its target
//	command            the image's              StepWrapper, or HoldWrapper
//	cap-drop / nnp     no / no                  yes / yes
//	--init             yes                      yes
//	restart            no                       no
//
// The DESK type is retired (qits-4856): a lease of it is refused as an unknown
// type. The desk runs in a WORKSPACE lease.
//
// The session files (SessionFiles, sessions.go) are the paths below
// /claude-home that a session writes. They come from the session volume of the
// project the spec names (qits-4739). A spec without a project mounts none, and
// its container sees the credential volume's own.
//
// PREPARER is RELEASE with the release work volume whole at /work, restart
// unless-stopped and PreparerWrapper. IMAGE_BUILD is RELEASE's hardening plus
// the build plane and the fixed image build wrapper; IMAGE_BUILD_GIT is
// IMAGE_BUILD without a work volume, fetching the commit into /tmp.
// qits-private and the resolvers are not this table's (the edge adds them
// before the create). Nothing here logs; a spec's env values never leave the
// returned ContainerSpec.
package slots

import (
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
)

const (
	// ClaudeHome is where the credential volume lands.
	ClaudeHome = "/claude-home"
	// ClaudeConfigDirValue is Claude Code's config directory inside it.
	ClaudeConfigDirValue = ClaudeHome + "/.claude"
	// NodeGitTarget is where the node's git routing volume lands (qits-3003).
	NodeGitTarget = "/run/qits-node"

	BuildkitHost    = "BUILDKIT_HOST"
	Home            = "HOME"
	ClaudeConfigDir = "CLAUDE_CONFIG_DIR"
	// LeaseIDEnv and TargetIDEnv name a RELEASE container's own lease and the
	// target (runner) that made it (qits-5338): the daemon in it reaches
	// qits-release as that lease.
	LeaseIDEnv  = "QITS_LEASE_ID"
	TargetIDEnv = "QITS_TARGET_ID"
)

// StepWrapper is a RELEASE lease's command, as /bin/sh -c <this> (qits-3372).
const StepWrapper = "cd " + names.WorkspaceTarget + " || exit\n" +
	"exec 2>&1\n" +
	"if command -v bash >/dev/null 2>&1; then exec bash -c \"$" + protocol.EnvReleaseStep + "\"; fi\n" +
	"exec sh -c \"$" + protocol.EnvReleaseStep + "\"\n"

// HoldWrapper holds a RELEASE lease open when its spec has no step (qits-3601).
const HoldWrapper = "cd " + names.WorkspaceTarget + " || exit\nexec tail -f /dev/null\n"

// PreparerWrapper is the preparer's command (qits-3601).
const PreparerWrapper = "cd " + protocol.PreparerWorkDir + " || exit\n" +
	"exec 2>&1\n" +
	"if [ -n \"$" + protocol.EnvReleaseStep + "\" ]; then\n" +
	"  if command -v bash >/dev/null 2>&1; then exec bash -c \"$" + protocol.EnvReleaseStep + "\"; fi\n" +
	"  exec sh -c \"$" + protocol.EnvReleaseStep + "\"\n" +
	"fi\n" +
	"exec tail -f /dev/null\n"

// OwnedEnv is the environment keys the policy owns: a spec naming one is refused.
var OwnedEnv = map[string]bool{BuildkitHost: true, Home: true, ClaudeConfigDir: true, LeaseIDEnv: true, TargetIDEnv: true}

// Cache is a cache volume a type mounts, and where.
type Cache struct {
	Name   string
	Target string
}

var (
	// M2 is the agent maven cache.
	M2 = Cache{Name: "M2", Target: "/caches/m2"}
	// PNPM is the agent pnpm store.
	PNPM = Cache{Name: "PNPM", Target: "/caches/pnpm"}
)

// Mounts is the volumes a lease mounts, as the runner named them; "" is none.
// Java: SlotPolicy.Mounts. WorkKey is a RELEASE lease's request (rel-<request>).
type Mounts struct {
	WorkVolume string
	Credential string
	M2         string
	PNPM       string
	NodeGit    string
	WorkKey    string
}

// WithWorkKey is m for request key.
func (m Mounts) WithWorkKey(key string) Mounts { m.WorkKey = key; return m }

// Build is the build plane an IMAGE_BUILD lease joins.
type Build struct {
	Network      string
	BuildkitHost string
}

// KVMDevice is the node's kvm device and its numeric host group. Java: KvmProbe.Device.
type KVMDevice struct {
	Path string
	GID  int
}

// NodeGitObjects is what of the node git mirror's state volume a lease sees (qits-3545).
type NodeGitObjects int

const (
	NodeGitNone NodeGitObjects = iota
	NodeGitRepository
	NodeGitWhole
)

// Policy is one row of the table. Compare policies by pointer: the six
// values below are the only ones.
type Policy struct {
	// Name is the Java enum constant's name: WORKSPACE, RELEASE,
	// PREPARER, IMAGE_BUILD, IMAGE_BUILD_GIT.
	Name                 string
	Type                 protocol.SlotType
	CredentialHome       bool
	WorkVolume           bool
	Caches               []Cache
	BuildNetwork         bool
	InjectsBuildkitHost  bool
	CapDropAll           bool
	NoNewPrivileges      bool
	Init                 bool
	RestartUnlessStopped bool
	NodeGit              bool
	// WorkKeyPrefix is "" for a policy without a work key.
	WorkKeyPrefix string
	Step          bool
	NodeArtifacts names.NodeArtifacts
	// ShmSize is how much /dev/shm may hold; "" is docker's 64 MB.
	ShmSize string
}

// browserShm is the shared memory of the containers that browser tests run in
// (qits-5317). In docker's 64 MB a browser with several pages does not fit, so
// it kept its pages' tiles and pictures in files, and stood still for seconds
// while other builds filled the node's disk. It is a bound, not a share: only
// what is used counts, towards the container's memory limit.
const browserShm = "1g"

func (p *Policy) String() string { return p.Name }

var (
	Workspace = &Policy{Name: "WORKSPACE", Type: protocol.SlotWorkspace, CredentialHome: true, WorkVolume: true,
		Caches: []Cache{M2, PNPM}, Init: true, NodeGit: true, WorkKeyPrefix: "ws-", NodeArtifacts: names.ArtifactsSpec,
		ShmSize: browserShm}
	Release = &Policy{Name: "RELEASE", Type: protocol.SlotRelease, WorkVolume: true, CapDropAll: true,
		NoNewPrivileges: true, Init: true, WorkKeyPrefix: protocol.ReleaseWorkKeyPrefix, Step: true,
		NodeArtifacts: names.ArtifactsLeaseNetwork, ShmSize: browserShm}
	Preparer = &Policy{Name: "PREPARER", Type: protocol.SlotRelease, CapDropAll: true, NoNewPrivileges: true,
		Init: true, RestartUnlessStopped: true, NodeArtifacts: names.ArtifactsLeaseNetwork}
	ImageBuild = &Policy{Name: "IMAGE_BUILD", Type: protocol.SlotImageBuild, WorkVolume: true, BuildNetwork: true,
		InjectsBuildkitHost: true, CapDropAll: true, NoNewPrivileges: true, Init: true,
		WorkKeyPrefix: protocol.ReleaseWorkKeyPrefix, NodeArtifacts: names.ArtifactsLeaseNetwork}
	ImageBuildGit = &Policy{Name: "IMAGE_BUILD_GIT", Type: protocol.SlotImageBuild, BuildNetwork: true,
		InjectsBuildkitHost: true, CapDropAll: true, NoNewPrivileges: true, Init: true,
		NodeArtifacts: names.ArtifactsLeaseNetwork}
)

// For is the policy of entry: ImageBuildGit for an image build naming a
// repository, Preparer for a release preparer, else its type's.
func For(entry protocol.LeaseEntry) *Policy {
	if GitImageBuild(entry) {
		return ImageBuildGit
	}
	if entry.SlotType == protocol.SlotRelease && entry.Preparer() {
		return Preparer
	}
	return Of(entry.SlotType)
}

// GitImageBuild reports whether entry is an image build from the git host (qits-3952).
func GitImageBuild(entry protocol.LeaseEntry) bool {
	return entry.SlotType == protocol.SlotImageBuild && entry.Repository != nil
}

// Of is the policy of type t; nil for a type this runner does not know.
func Of(t protocol.SlotType) *Policy {
	switch t {
	case protocol.SlotWorkspace:
		return Workspace
	case protocol.SlotRelease:
		return Release
	case protocol.SlotImageBuild:
		return ImageBuild
	}
	return nil
}

// Preparer reports whether this is the release preparer's policy.
func (p *Policy) Preparer() bool { return p == Preparer }

// NodeGitObjects is this policy's cell: RELEASE one repository, PREPARER the whole mirror.
func (p *Policy) NodeGitObjects() NodeGitObjects {
	switch p {
	case Release:
		return NodeGitRepository
	case Preparer:
		return NodeGitWhole
	}
	return NodeGitNone
}

// Lifecycle is --restart unless-stopped or none.
func (p *Policy) Lifecycle() docker.LifecyclePolicy {
	if p.RestartUnlessStopped {
		return docker.ExplicitLifetime()
	}
	return docker.Ephemeral(0)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func ptrOr(s *string) string {
	if s == nil {
		return "null"
	}
	return *s
}

func has(m map[string]string, k string) bool { _, ok := m[k]; return ok }

var numericUID = regexp.MustCompile(`^[1-9][0-9]*$`)

// Refusal is why a RUNNING entry may not run under this policy, as the FAILED
// detail; ok false when it may. Legacy adoption's names are LegacyRefusal's.
func (p *Policy) Refusal(entry protocol.LeaseEntry, images protocol.SlotImages) (string, bool) {
	if entry.Spec == nil {
		return "a RUNNING lease needs its spec", true
	}
	spec := *entry.Spec
	t := string(p.Type)
	prefix := deref(images.Of(p.Type))
	if strings.TrimSpace(prefix) == "" {
		return "no " + t + " image is pinned for this target yet", true
	}
	if !strings.HasPrefix(spec.Image, prefix) ||
		((p.Step || p.Type == protocol.SlotImageBuild) && !UnderDirectory(spec.Image, prefix)) {
		return "image " + spec.Image + " is not a " + t + " image (" + prefix + "…)", true
	}
	if p.Type == protocol.SlotImageBuild {
		if entry.ImageBuild == nil {
			return "an IMAGE_BUILD lease must declare imageBuild", true
		}
		if has(spec.Env, protocol.EnvReleaseStep) {
			return "an IMAGE_BUILD lease may not set " + protocol.EnvReleaseStep, true
		}
		if p == ImageBuildGit {
			if why, refused := GitRefusal(entry); refused {
				return why, true
			}
		}
	}
	user := deref(spec.User)
	if strings.TrimSpace(user) == "" {
		return "a " + t + " lease must name its user", true
	}
	if Root(user) {
		return "a " + t + " lease may not run as user " + user, true
	}
	for _, key := range sortedKeys(spec.Env) {
		if OwnedEnv[key] {
			return "spec env " + key + " is set by the " + t + " slot policy", true
		}
	}
	if p.WorkVolume {
		key := entry.WorkVolume
		if key == nil || !strings.HasPrefix(*key, p.WorkKeyPrefix) || !names.ID.MatchString(*key) {
			return "a " + t + " lease needs a work key " + p.WorkKeyPrefix + "<id>, not " + ptrOr(key), true
		}
	}
	if builder, ok := spec.Env[protocol.EnvReleaseImageBuilder]; ok {
		if p != Release {
			whose := t + " lease's"
			if p.Preparer() {
				whose = "release preparer's"
			}
			return protocol.EnvReleaseImageBuilder + " is a RELEASE request lease's alone, not a " + whose, true
		}
		if !numericUID.MatchString(user) {
			return "a RELEASE lease with its own image builder runs as a numeric uid that is not 0, not " + user, true
		}
		if builder != protocol.ImageBuilderRootless {
			return protocol.EnvReleaseImageBuilder + " takes only " + protocol.ImageBuilderRootless + ", not " + builder, true
		}
	}
	if spec.MountPolicy != nil {
		mp := string(*spec.MountPolicy)
		if p.Preparer() {
			return "the release preparer writes every request's git store: it takes no mount policy " + mp, true
		}
		if p != Release {
			return "mount policy " + mp + " is a RELEASE request lease's alone, not a " + t + " lease's", true
		}
		if names.WorkAlias(entry.WorkVolume) == "" {
			return "mount policy " + mp + " needs a release work key, not " + ptrOr(entry.WorkVolume), true
		}
	}
	if spec.Project != nil {
		// never ignored: whoever names a project counts on its session files being kept apart
		if !p.CredentialHome {
			return "project " + *spec.Project + " is a WORKSPACE lease's alone, not a " + t + " lease's", true
		}
		if !names.ProjectID.MatchString(*spec.Project) {
			return "a " + t + " lease's project must be " + names.ProjectIDPattern + ", not " + *spec.Project, true
		}
	}
	return "", false
}

// GitReadOnly reports whether a lease of entry mounts its request's git store
// read-only (qits-3510). Only for an entry Refusal passed.
func (p *Policy) GitReadOnly(entry protocol.LeaseEntry) bool {
	return p == Release && entry.Spec != nil && entry.Spec.MountPolicy != nil &&
		*entry.Spec.MountPolicy == protocol.MountGitReadOnly
}

// ImageBuilder reports whether a lease of spec builds its images itself (qits-3959).
func (p *Policy) ImageBuilder(spec *protocol.LeaseSpec) bool {
	return p == Release && spec != nil && spec.Env[protocol.EnvReleaseImageBuilder] == protocol.ImageBuilderRootless
}

// GitViews is the read-only views of a request's git volume (qits-3510): at
// /workspace/git and at /work/<work key>/git. An error for a key that is not a
// release work key.
func GitViews(gitVolume, workKey string) ([]docker.VolumeView, error) {
	alias := names.WorkAlias(&workKey)
	if alias == "" {
		return nil, fmt.Errorf("not a release work key: %s", workKey)
	}
	return []docker.VolumeView{
		docker.VolumeViewReadOnly(gitVolume, "", names.WorkspaceTarget+"/"+names.ReleaseGit),
		docker.VolumeViewReadOnly(gitVolume, "", alias+"/"+names.ReleaseGit),
	}, nil
}

// Options is ContainerSpec's input: the Java overload chain's parameters,
// every one but Name, Spec and LeaseNetwork optional.
type Options struct {
	Name   string
	Spec   protocol.LeaseSpec
	Mounts Mounts
	// Build is the build plane, nil for a type without one.
	Build        *Build
	LeaseNetwork string
	// NodeArtifacts is the node mirror's values by plain variable name (and
	// QITS_NODE_GIT_URL while the git routing is written); nil passes the spec through.
	NodeArtifacts map[string]string
	// NodeGitEnv is the runner's QITS_NODE_GIT_OBJECTS / QITS_NODE_GIT_MIRROR (qits-3545).
	NodeGitEnv map[string]string
	// ImageBuild is an IMAGE_BUILD lease's build.
	ImageBuild *protocol.ImageBuild
	// BuilderRegistries is the shared builder's registry TOML (qits-3959), "" for none.
	BuilderRegistries string
	// KVM is the node's kvm device, nil when it has none (qits-4172).
	KVM *KVMDevice
	// LeaseID and TargetID are the lease's own id and the runner's target id
	// (qits-5338): a RELEASE lease, the preparer included, gets them as
	// QITS_LEASE_ID and QITS_TARGET_ID; no other type does.
	LeaseID  string
	TargetID string
}

// ErrUnknownCapability is a spec requiring a capability this runner does not know.
var ErrUnknownCapability = errors.New("unknown capability")

// ContainerSpec is the driver's spec of a lease container under this policy.
// Only for an entry Refusal passed. An error (Java's IllegalArgument- and
// IllegalStateException) for an unknown capability, kvm on a node without it,
// a build-plane type without its plane, an IMAGE_BUILD without its build, or
// no lease network.
func (p *Policy) ContainerSpec(o Options) (docker.ContainerSpec, error) {
	spec := o.Spec
	wantsKVM := false
	for _, c := range spec.Requires {
		if c != protocol.RequiresKVM {
			return docker.ContainerSpec{}, fmt.Errorf("%w: it requires the capability %s, which this runner does not know",
				ErrUnknownCapability, c)
		}
		wantsKVM = true
	}
	if wantsKVM && o.KVM == nil {
		return docker.ContainerSpec{}, errors.New("it requires kvm, and this node has no usable " + names.KVMDevice)
	}
	if p.InjectsBuildkitHost && (o.Build == nil || o.Build.BuildkitHost == "") {
		return docker.ContainerSpec{}, errors.New("a " + string(p.Type) + " lease needs its build plane")
	}
	if p.Type == protocol.SlotImageBuild && o.ImageBuild == nil {
		return docker.ContainerSpec{}, errors.New("an IMAGE_BUILD lease needs its imageBuild")
	}
	network, err := p.RunNetwork(o.LeaseNetwork)
	if err != nil {
		return docker.ContainerSpec{}, err
	}
	ownBuilder := p.ImageBuilder(&spec)
	c := docker.ContainerSpec{
		Image:        spec.Image,
		ExplicitName: o.Name,
		Network:      network,
		User:         deref(spec.User),
		Init:         p.Init,
		PullPolicy:   docker.PullMissing,
		ShmSize:      p.ShmSize,
		Security: docker.SecurityPosture{
			CapDropAll:      p.CapDropAll,
			NoNewPrivileges: p.NoNewPrivileges && !ownBuilder,
			Memory:          deref(spec.Limits.Memory),
			MemorySwap:      deref(spec.Limits.MemorySwap),
			PidsLimit:       spec.Limits.PidsLimit,
			Cpus:            deref(spec.Limits.CPUs),
			OomScoreAdj:     spec.Limits.OOMScoreAdj,
		},
		Env: map[string]string{},
	}
	nodeValues := p.NodeArtifacts.InEnvironment()
	gitObjects := p.NodeGitObjects() != NodeGitNone
	for key, value := range spec.Env {
		if nodeValues && (key == names.NodeGoproxy || key == names.NodeGitURL) {
			continue
		}
		if gitObjects && (key == protocol.EnvNodeGitObjects || key == protocol.EnvNodeGitMirror) {
			continue
		}
		if ownBuilder && key == protocol.EnvReleaseBuildkitRegistryConfig {
			continue
		}
		if v, ok := o.NodeArtifacts[key]; nodeValues && ok {
			value = v
		}
		c.Env[key] = value
	}
	if g, ok := o.NodeArtifacts["GOPROXY"]; nodeValues && has(spec.Env, "GOPROXY") && ok {
		c.Env[names.NodeGoproxy] = g
	}
	if g, ok := o.NodeArtifacts[names.NodeGitURL]; nodeValues && ok {
		c.Env[names.NodeGitURL] = g
	}
	if gitObjects {
		for _, key := range []string{protocol.EnvNodeGitObjects, protocol.EnvNodeGitMirror} {
			if v, ok := o.NodeGitEnv[key]; ok {
				c.Env[key] = v
			}
		}
	}
	if ownBuilder && o.BuilderRegistries != "" {
		c.Env[protocol.EnvReleaseBuildkitRegistryConfig] = base64.StdEncoding.EncodeToString([]byte(o.BuilderRegistries))
	}
	if p.CredentialHome {
		c.Env[ClaudeConfigDir] = ClaudeConfigDirValue
	}
	if p.Type == protocol.SlotRelease {
		// an id the caller did not name is left out, never set empty
		if o.LeaseID != "" {
			c.Env[LeaseIDEnv] = o.LeaseID
		}
		if o.TargetID != "" {
			c.Env[TargetIDEnv] = o.TargetID
		}
	}
	if p.InjectsBuildkitHost {
		c.Env[BuildkitHost] = o.Build.BuildkitHost
	}
	if p.WorkVolume {
		c.VolumeMounts = append(c.VolumeMounts, docker.VolumeMount{VolumeName: o.Mounts.WorkVolume, ContainerPath: names.WorkspaceTarget})
		if p.Step || p.Type == protocol.SlotImageBuild {
			key := o.Mounts.WorkKey
			if alias := names.WorkAlias(&key); alias != "" {
				c.VolumeMounts = append(c.VolumeMounts, docker.VolumeMount{VolumeName: o.Mounts.WorkVolume, ContainerPath: alias})
			}
		}
	}
	if p.Step {
		wrapper := StepWrapper
		if strings.TrimSpace(spec.Env[protocol.EnvReleaseStep]) == "" {
			wrapper = HoldWrapper
		}
		c.Entrypoint = []string{"/bin/sh"}
		c.Args = []string{"-c", wrapper}
	}
	if p.Type == protocol.SlotImageBuild {
		c.Entrypoint = []string{"/bin/sh"}
		c.Args = []string{"-c", ImageBuildWrapper(*o.ImageBuild, o.NodeArtifacts, p == ImageBuildGit)}
	}
	if p.Preparer() {
		c.VolumeMounts = append(c.VolumeMounts, docker.VolumeMount{VolumeName: o.Mounts.WorkVolume, ContainerPath: protocol.PreparerWorkDir})
		c.Entrypoint = []string{"/bin/sh"}
		c.Args = []string{"-c", PreparerWrapper}
	}
	if p.CredentialHome {
		c.SharedMounts = append(c.SharedMounts, docker.SharedMount{SharedName: o.Mounts.Credential, ContainerPath: ClaudeHome})
	}
	for _, cache := range p.Caches {
		volume := o.Mounts.M2
		if cache == PNPM {
			volume = o.Mounts.PNPM
		}
		if volume != "" {
			c.SharedMounts = append(c.SharedMounts, docker.SharedMount{SharedName: volume, ContainerPath: cache.Target})
		}
	}
	if p.NodeGit && o.Mounts.NodeGit != "" {
		c.SharedMounts = append(c.SharedMounts, docker.SharedMount{SharedName: o.Mounts.NodeGit, ContainerPath: NodeGitTarget})
	}
	if wantsKVM {
		c.Devices = []string{o.KVM.Path}
		c.GroupAdd = []string{strconv.Itoa(o.KVM.GID)}
	}
	return c, nil
}

// AgentVolumes reports whether a lease of this type mounts the credential
// volume or an agent cache: the node volumes an operator may name externally.
func (p *Policy) AgentVolumes() bool { return p.CredentialHome || len(p.Caches) > 0 }

// RunNetwork is the network a lease of this type is created on: leaseNetwork,
// for every type (qits-2269). An error when it is not named.
func (p *Policy) RunNetwork(leaseNetwork string) (string, error) {
	if strings.TrimSpace(leaseNetwork) == "" {
		return "", errors.New("a " + string(p.Type) + " lease needs its lease network")
	}
	return leaseNetwork, nil
}

// Networks is the networks this policy puts a lease on: the create's, and for
// IMAGE_BUILD the build network joined before the start.
func (p *Policy) Networks(build *Build, leaseNetwork string) ([]string, error) {
	run, err := p.RunNetwork(leaseNetwork)
	if err != nil {
		return nil, err
	}
	if !p.BuildNetwork {
		return []string{run}, nil
	}
	if build == nil || build.Network == "" {
		return nil, errors.New("a " + string(p.Type) + " lease needs its build plane")
	}
	return []string{run, build.Network}, nil
}

// UnderDirectory reports whether image is in the repository directory prefix,
// or is that repository: the next character after it is /, : or @.
func UnderDirectory(image, prefix string) bool {
	if strings.HasSuffix(prefix, "/") {
		return len(image) > len(prefix)
	}
	if len(image) <= len(prefix) {
		return false
	}
	next := image[len(prefix)]
	return next == '/' || next == ':' || next == '@'
}

// Root reports whether user is 0, root, or either with a group.
func Root(user string) bool {
	uid := strings.TrimSpace(user)
	if i := strings.IndexByte(uid, ':'); i >= 0 {
		uid = uid[:i]
	}
	uid = strings.ToLower(uid)
	return uid == "root" || zeros.MatchString(uid)
}

var zeros = regexp.MustCompile(`^0+$`)

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func shellQuote(v string) string { return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'" }

// ImageBuildWrapper is the fixed platform script an IMAGE_BUILD container runs
// (qits-3379): buildctl against the build plane with only validated
// ImageBuild fields and the node mirror's artifact URLs; from the git host
// when git (qits-3952). A push credential arrives in
// QITS_IMAGE_BUILD_REGISTRY_AUTH, lands in a private DOCKER_CONFIG and is
// unset before buildctl, never a --secret. The build args are written in key
// order (the Go map has none; the Java kept the frame's).
func ImageBuildWrapper(b protocol.ImageBuild, nodeArtifacts map[string]string, git bool) string {
	context := "."
	if b.Context != nil {
		context = *b.Context
	}
	dockerfile := "Dockerfile"
	if b.Dockerfile != nil {
		dockerfile = *b.Dockerfile
	}
	var s strings.Builder
	s.WriteString("set -eu\n")
	s.WriteString("exec 2>&1\n")
	if git {
		s.WriteString(GitContext)
	} else {
		workdir := names.WorkspaceTarget
		if b.Worktree != nil {
			workdir += "/" + *b.Worktree
		}
		s.WriteString("_src=''\n")
		s.WriteString("cd " + shellQuote(workdir) + " || exit 1\n")
	}
	auth := protocol.EnvImageBuildRegistryAuth
	s.WriteString("_cfg=''\n")
	s.WriteString("_meta=$(mktemp /tmp/qits-build-meta.XXXXXX)\n")
	s.WriteString("trap 'rm -rf -- \"$_cfg\" \"$_meta\" ${_src:+\"$_src\"}' EXIT\n")
	s.WriteString("if [ -n \"${" + auth + ":-}\" ]; then\n")
	s.WriteString("  _cfg=$(mktemp -d /tmp/qits-docker-cfg.XXXXXX)\n")
	s.WriteString("  ( umask 077; printf '%s' \"$" + auth + "\" > \"$_cfg/config.json\" )\n")
	s.WriteString("  export DOCKER_CONFIG=\"$_cfg\"\n")
	s.WriteString("fi\n")
	s.WriteString("unset " + auth + "\n")
	if b.DockerfileDir != nil {
		s.WriteString("_df_dir=" + shellQuote(*b.DockerfileDir) + "\n")
	} else {
		s.WriteString("if [ -f " + shellQuote(dockerfile) + " ]; then\n")
		s.WriteString("  _df_dir=.\n")
		s.WriteString("else\n")
		s.WriteString("  _df_dir=docker\n")
		s.WriteString("fi\n")
	}
	if b.OutputDir != nil {
		s.WriteString("mkdir -p -- " + shellQuote(*b.OutputDir) + "\n")
	}
	s.WriteString("buildctl build --frontend dockerfile.v0")
	s.WriteString(" --local context=" + shellQuote(context))
	s.WriteString(" --local dockerfile=\"$_df_dir\"")
	s.WriteString(" --opt filename=" + shellQuote(dockerfile))
	if b.Target != nil {
		s.WriteString(" --opt target=" + shellQuote(*b.Target))
	}
	for _, key := range names.ArtifactsVariables() {
		if v, ok := nodeArtifacts[key]; ok && !has(b.BuildArgs, key) {
			s.WriteString(" --opt " + shellQuote("build-arg:"+key+"="+v))
		}
	}
	if has(nodeArtifacts, "QITS_NPM_PROXY_URL") && !has(b.BuildArgs, "QITS_NPM_REPLACE_REGISTRY_HOST") {
		s.WriteString(" --opt " + shellQuote("build-arg:QITS_NPM_REPLACE_REGISTRY_HOST=always"))
	}
	for _, k := range sortedKeys(b.BuildArgs) {
		s.WriteString(" --opt " + shellQuote("build-arg:"+k+"="+b.BuildArgs[k]))
	}
	if b.Push {
		image := deref(b.Image)
		if len(b.Tags) == 0 {
			s.WriteString(" --output " + shellQuote("type=image,name="+image+",push=true"))
		} else {
			all := image + "," + strings.Join(b.Tags, ",")
			s.WriteString(" --output " + shellQuote("type=image,\"name="+all+"\",push=true"))
		}
	} else if b.OutputDir != nil {
		s.WriteString(" --output " + shellQuote("type=local,dest="+*b.OutputDir))
	}
	if b.CacheFrom != nil {
		s.WriteString(" --import-cache " + shellQuote("type=registry,ref="+*b.CacheFrom))
	}
	if b.CacheInline {
		s.WriteString(" --export-cache " + shellQuote("type=inline"))
	}
	s.WriteString(" --metadata-file \"$_meta\"\n")
	s.WriteString("if [ -s \"$_meta\" ]; then\n")
	s.WriteString("  _digest=$(sed -n 's/.*\"containerimage\\.digest\"[[:space:]]*:[[:space:]]*\"\\([^\"]*\\)\".*/\\1/p' \"$_meta\" | head -n 1)\n")
	s.WriteString("  if [ -n \"$_digest\" ]; then\n")
	s.WriteString("    printf '%s%s\\n' " + shellQuote(protocol.ImageDigestPrefix) + " \"$_digest\"\n")
	s.WriteString("  fi\n")
	s.WriteString("fi\n")
	return s.String()
}

// GitContext is the start of a git-context build's wrapper (qits-3952).
const GitContext = "_url=${" + protocol.EnvImageBuildGitURL + ":-}\n" +
	"_sha=${" + protocol.EnvImageBuildGitSHA + ":-}\n" +
	"case \"$_url\" in\n" +
	"  https://?*) ;;\n" +
	"  *) echo 'qits-system-runner: the image build names no https git address' >&2; exit 2 ;;\n" +
	"esac\n" +
	"case \"${_url#https://}\" in\n" +
	"  *[!A-Za-z0-9._~:/%-]* | *//* | */./* | */../* | */. | */..)\n" +
	"    echo 'qits-system-runner: the image build git address holds what a git address never holds' >&2; exit 2 ;;\n" +
	"esac\n" +
	"case \"$_sha\" in\n" +
	"  *[!0-9a-f]* | '') echo 'qits-system-runner: the image build names no commit id' >&2; exit 2 ;;\n" +
	"esac\n" +
	"[ \"${#_sha}\" -eq 40 ] || { echo 'qits-system-runner: the image build names no commit id' >&2; exit 2; }\n" +
	"_host=${_url#https://}\n" +
	"_host=${_host%%/*}\n" +
	"_src=$(mktemp -d /tmp/qits-build-src.XXXXXX)\n" +
	"trap 'rm -rf -- \"$_src\"' EXIT\n" +
	"export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_TERMINAL_PROMPT=0\n" +
	"_git() {\n" +
	"  git -c credential.helper= -c safe.directory='*' -c advice.detachedHead=false \\\n" +
	"    -c \"credential.https://$_host.helper=!f() { [ \\\"\\$1\\\" = get ] || return 0; echo username=qits-image-build;" +
	" echo \\\"password=\\$" + protocol.EnvImageBuildGitToken + "\\\"; }; f\" \"$@\"\n" +
	"}\n" +
	"echo \"qits-system-runner: building $_sha of ${_url#https://*/}\"\n" +
	"_git init --quiet --template= -- \"$_src\"\n" +
	"_n=0\n" +
	"until _git -C \"$_src\" fetch --quiet --depth 1 --no-tags -- \"$_url\" \"+$_sha:refs/qits/build\"; do\n" +
	"  _n=$((_n + 1))\n" +
	"  [ \"$_n\" -lt 3 ] || { echo \"qits-system-runner: the git host did not serve $_sha\" >&2; exit 1; }\n" +
	"  sleep 5\n" +
	"done\n" +
	"unset " + protocol.EnvImageBuildGitToken + "\n" +
	"_git -C \"$_src\" checkout --quiet --detach \"$_sha\"\n" +
	"[ \"$(_git -C \"$_src\" rev-parse HEAD)\" = \"$_sha\" ] || { echo \"qits-system-runner: the checkout is not at $_sha\" >&2; exit 1; }\n" +
	"rm -rf -- \"$_src/.git\"\n" +
	"cd \"$_src\"\n"

var (
	gitURL = regexp.MustCompile(`^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?/[A-Za-z0-9._~/%-]+$`)
	gitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// GitRefusal is why an IMAGE_BUILD_GIT entry may not run (qits-3952); ok false when it may.
func GitRefusal(entry protocol.LeaseEntry) (string, bool) {
	b := entry.ImageBuild
	if b != nil && b.Worktree != nil {
		return "an image build from the git host names no worktree", true
	}
	if b != nil && b.OutputDir != nil {
		return "an image build from the git host exports nothing: it has no volume", true
	}
	var env map[string]string
	if entry.Spec != nil {
		env = entry.Spec.Env
	}
	url, ok := env[protocol.EnvImageBuildGitURL]
	if !ok || !gitURL.MatchString(url) || strings.Contains(url[len("https://"):], "//") ||
		strings.Contains(url, "/./") || strings.Contains(url, "/../") ||
		strings.HasSuffix(url, "/.") || strings.HasSuffix(url, "/..") {
		return "an image build from the git host needs an https address in " + protocol.EnvImageBuildGitURL, true
	}
	if sha, ok := env[protocol.EnvImageBuildGitSHA]; !ok || !gitSHA.MatchString(sha) {
		return "an image build from the git host needs a commit id in " + protocol.EnvImageBuildGitSHA, true
	}
	if strings.TrimSpace(env[protocol.EnvImageBuildGitToken]) == "" {
		return "an image build from the git host needs a token in " + protocol.EnvImageBuildGitToken, true
	}
	return "", false
}

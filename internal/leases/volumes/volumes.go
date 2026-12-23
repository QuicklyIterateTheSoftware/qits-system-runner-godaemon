// Package volumes is the volumes a lease mounts and the target's release work
// they bind into. Java: TargetVolumes, ReleaseWork (and ExternalVolumes /
// NodeVolumeRecord, whose parsing and resolution are internal/settings').
//
// Every name is derived from the runner identity and the target id, never
// taken from a frame:
//
//   - the credential volume (/claude-home): QITS_SYSTEM_RUNNER_CREDENTIAL_VOLUME
//     when set (external, must exist, never created or removed), else
//     qits-system-runner-dot-claude-<id8>, created labelled at the Ack;
//   - the agent caches (/caches/m2, /caches/pnpm): ..._M2_VOLUME / ..._PNPM_VOLUME
//     when set, else qits-system-runner-m2-<id8> and -pnpm-<id8>;
//   - a lease's work volume (/workspace): qits-system-runner-work-<workKey>-<id8>,
//     labelled qits.system.runner=<id> and qits.system.runner.work-key=<workKey>,
//     kept when its lease ends and removed only on a purge or at decommission;
//   - a project's session volume (qits-4739), over the session files below
//     /claude-home (slots.SessionFiles) of every WORKSPACE and DESK lease that
//     names the project: qits-system-runner-sessions-<project>-<id8>, labelled
//     qits.system.runner=<id> and qits.system.runner.project=<project>. It is
//     no work volume: it outlives its leases and every purge, and goes only at
//     decommission, which removes the volumes by the owner label;
//   - the git routing volume (/run/qits-node): qits-system-runner-node-git-<id8>.
//
// The removed CI slot type's caches are removed once unused (RetiredCICaches).
package volumes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

const (
	DotClaude = "dot-claude"
	M2        = "m2"
	Pnpm      = "pnpm"
	NodeGit   = "node-git"
	// WorkKeyLabelSuffix is qits.system.runner.work-key's suffix.
	WorkKeyLabelSuffix = "work-key"
	// ProjectLabelSuffix is qits.system.runner.project's suffix.
	ProjectLabelSuffix = "project"
	// NoVolumes is the hash input's head for a lease that mounts no volume:
	// what the removed CI branch hashed (qits-4010), kept so a running image
	// build reads as current.
	NoVolumes = "ci"
)

// RetiredCICaches are the removed CI slot type's node caches (qits-3463, qits-4010).
var RetiredCICaches = []string{"ci-git", "ci-daemon", "ci-m2", "ci-pnpm", "ci-gomod"}

// Env names of the external volumes. Java: ExternalVolumes.*_VOLUME.
const (
	CredentialVolumeEnv = "CREDENTIAL_VOLUME"
	M2VolumeEnv         = "M2_VOLUME"
	PnpmVolumeEnv       = "PNPM_VOLUME"
)

// External is an external node volume and the variable that named it.
type External struct {
	Name     string
	Variable string
}

// Volumes is one target's lease volumes. Java: TargetVolumes. Stateless.
type Volumes struct {
	targetID string
	names    names.Names
	external settings.ExternalVolumes
}

// New is targetID's volumes, with the operator's external ones.
func New(targetID string, external settings.ExternalVolumes) *Volumes {
	return &Volumes{targetID: targetID, names: names.New(targetID), external: external}
}

func (v *Volumes) node(purpose string) string { return identity.MustNodeName(v.targetID, purpose) }

// TargetID is the target id.
func (v *Volumes) TargetID() string { return v.targetID }

// Credential is the credential volume.
func (v *Volumes) Credential() string {
	if v.external.Credential != "" {
		return v.external.Credential
	}
	return v.node(DotClaude)
}

// M2 is the maven cache.
func (v *Volumes) M2() string {
	if v.external.M2 != "" {
		return v.external.M2
	}
	return v.node(M2)
}

// Pnpm is the pnpm store.
func (v *Volumes) Pnpm() string {
	if v.external.Pnpm != "" {
		return v.external.Pnpm
	}
	return v.node(Pnpm)
}

// NodeGit is qits-system-runner-node-git-<id8> (qits-3003), never in the mounts hash.
func (v *Volumes) NodeGit() string { return v.node(NodeGit) }

// RetiredCICaches is the removed CI caches as this runner named them.
func (v *Volumes) RetiredCICaches() []string {
	out := make([]string, len(RetiredCICaches))
	for i, c := range RetiredCICaches {
		out[i] = v.node(c)
	}
	return out
}

// Work is qits-system-runner-work-<workKey>-<id8>.
func (v *Volumes) Work(workKey string) (string, error) { return v.names.WorkVolume(workKey) }

// WorkGit is qits-system-runner-work-<workKey>-git-<id8> (qits-3510).
func (v *Volumes) WorkGit(workKey string) (string, error) { return v.names.WorkGitVolume(workKey) }

// Sessions is qits-system-runner-sessions-<project>-<id8> (qits-4739).
func (v *Volumes) Sessions(project string) (string, error) { return v.names.SessionVolume(project) }

// IsWork reports whether name is spelled as one of this runner's work volumes.
func (v *Volumes) IsWork(name string) bool { return v.names.IsWorkVolume(name) }

// Owned is the node volumes that are the runner's own.
func (v *Volumes) Owned() []string {
	var own []string
	if v.external.Credential == "" {
		own = append(own, v.Credential())
	}
	if v.external.M2 == "" {
		own = append(own, v.M2())
	}
	if v.external.Pnpm == "" {
		own = append(own, v.Pnpm())
	}
	return own
}

// External is the external node volumes, each with its variable.
func (v *Volumes) External() []External {
	var out []External
	if v.external.Credential != "" {
		out = append(out, External{v.external.Credential, identity.Env(CredentialVolumeEnv)})
	}
	if v.external.M2 != "" {
		out = append(out, External{v.external.M2, identity.Env(M2VolumeEnv)})
	}
	if v.external.Pnpm != "" {
		out = append(out, External{v.external.Pnpm, identity.Env(PnpmVolumeEnv)})
	}
	return out
}

// CredentialExternal reports whether the credential volume is an external one.
func (v *Volumes) CredentialExternal() bool { return v.external.Credential != "" }

// Shape is what of a lease's policy the mounts hash reads.
type Shape struct {
	Type         protocol.SlotType
	Preparer     bool
	AgentVolumes bool
	WorkVolume   bool
	// Sessions is the session volume of the lease's project, "" for none.
	Sessions string
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// AgentMountsHash is the mounts label's value of an agent type: its work
// volume ("" for none) and the node's.
func (v *Volumes) AgentMountsHash(workVolume string) string {
	return hash(v.agentMounts(workVolume))
}

func (v *Volumes) agentMounts(workVolume string) string {
	return strings.Join([]string{orDash(workVolume), v.Credential(), v.M2(), v.Pnpm()}, "\n")
}

// MountsHash is the mounts label's value for a lease of shape: the
// preparer's over the release work volume alone, a RELEASE lease's over its
// work volume (and its mount policy when it has one, qits-3510), one that
// mounts no volume over NoVolumes, an agent type's over its work volume and
// the node's. The session volume is in it only when the lease has a project
// (qits-4739), so a container without one keeps the hash it was made with.
func (v *Volumes) MountsHash(s Shape, workVolume string, mountPolicy *protocol.MountPolicy) string {
	if s.Preparer {
		return hash("PREPARER\n" + orDash(workVolume))
	}
	if !s.AgentVolumes && s.WorkVolume {
		parts := []string{string(s.Type), orDash(workVolume)}
		if mountPolicy != nil {
			parts = append(parts, string(*mountPolicy))
		}
		return hash(strings.Join(parts, "\n"))
	}
	if !s.AgentVolumes {
		return hash(strings.Join([]string{NoVolumes, v.node("ci-git"), v.node("ci-m2"), v.node("ci-pnpm")}, "\n"))
	}
	if s.Sessions != "" {
		return hash(v.agentMounts(workVolume) + "\n" + s.Sessions)
	}
	return v.AgentMountsHash(workVolume)
}

func hash(s string) string {
	d := sha256.Sum256([]byte(s))
	return hex.EncodeToString(d[:6])
}

// Missing is why a lease cannot run yet: the first external volume docker
// does not have (or could not say it has); "" when every one is there.
func (v *Volumes) Missing(ctx context.Context, d *runner.Docker) string {
	for _, e := range v.External() {
		if why := missing(ctx, d, e.Name, "node volume", e.Variable); why != "" {
			return why
		}
	}
	return ""
}

// CredentialMissing is Missing for the credential volume alone.
func (v *Volumes) CredentialMissing(ctx context.Context, d *runner.Docker) string {
	if !v.CredentialExternal() {
		return ""
	}
	return missing(ctx, d, v.Credential(), "node volume", identity.Env(CredentialVolumeEnv))
}

// AdoptedMissing is why an adopted volume cannot be mounted, "" when it can.
func AdoptedMissing(ctx context.Context, d *runner.Docker, volume string) string {
	return missing(ctx, d, volume, "adopted volume", "")
}

func inspect(ctx context.Context, d *runner.Docker, name string, deadline time.Duration) runner.DockerResult {
	argv, err := d.Argv.VolumeInspectFormat(name, "{{.Name}}")
	if err != nil {
		return runner.DockerResult{ExitCode: -1, Stderr: err.Error()}
	}
	return d.RunWithin(ctx, argv, deadline)
}

func missing(ctx context.Context, d *runner.Docker, name, what, variable string) string {
	r := inspect(ctx, d, name, d.Deadline)
	named := ""
	if variable != "" {
		named = " named by " + variable
	}
	if r.OK() && strings.TrimSpace(r.Stdout) == name {
		return ""
	}
	if !r.OK() && !r.TimedOut && names.Absent(r.Detail()) {
		return what + " " + name + named + " does not exist"
	}
	said := r.Detail()
	if r.OK() {
		said = r.Stdout
	}
	return "docker could not say whether " + what + " " + name + named + " exists: " + names.Brief(said)
}

// Exists reports whether docker has a volume name; an error when it cannot say.
func Exists(ctx context.Context, d *runner.Docker, name string, deadline time.Duration) (bool, error) {
	if deadline <= 0 {
		deadline = d.Deadline
	}
	r := inspect(ctx, d, name, deadline)
	if r.OK() && strings.TrimSpace(r.Stdout) == name {
		return true, nil
	}
	if !r.OK() && !r.TimedOut && names.Absent(r.Detail()) {
		return false, nil
	}
	return false, fmt.Errorf("docker could not say whether volume %s exists: %s", name, r.Detail())
}

// Removal is what RemoveUnused did.
type Removal int

const (
	Removed Removal = iota
	AbsentVolume
	Kept
)

// RemoveUnused is docker volume rm of name, never forced: a volume a
// container mounts is Kept. Idempotent.
func RemoveUnused(ctx context.Context, d *runner.Docker, name string) Removal {
	argv, err := d.Argv.VolumeRm(name)
	if err != nil {
		return Kept
	}
	r := d.Run(ctx, argv)
	if r.OK() {
		return Removed
	}
	if !r.TimedOut && names.Absent(r.Detail()) {
		return AbsentVolume
	}
	return Kept
}

func op(r docker.OpResult, err error) docker.OpResult {
	if err != nil {
		return docker.OpResult{OK: false, Detail: err.Error()}
	}
	return r
}

// EnsureWork makes the work volume of workKey, labelled; idempotent.
func (v *Volumes) EnsureWork(ctx context.Context, driver docker.ContainersDriver, workKey string, deadline time.Duration) docker.OpResult {
	name, err := v.Work(workKey)
	if err != nil {
		return docker.OpResult{Detail: err.Error()}
	}
	r := op(driver.EnsureVolume(ctx, docker.VolumeSpec{Name: name}, map[string]string{
		identity.OwnerLabel(): v.targetID, identity.DriverNamespace() + WorkKeyLabelSuffix: workKey}, deadline))
	return runner.Worded(r, "volume create", deadline)
}

// EnsureSessions makes the session volume of project, labelled; idempotent.
func (v *Volumes) EnsureSessions(ctx context.Context, driver docker.ContainersDriver, project string, deadline time.Duration) docker.OpResult {
	name, err := v.Sessions(project)
	if err != nil {
		return docker.OpResult{Detail: err.Error()}
	}
	r := op(driver.EnsureVolume(ctx, docker.VolumeSpec{Name: name}, map[string]string{
		identity.OwnerLabel(): v.targetID, identity.DriverNamespace() + ProjectLabelSuffix: project}, deadline))
	return runner.Worded(r, "volume create", deadline)
}

// EnsureNode makes one of the node's volumes, owner-labelled alone; idempotent.
func (v *Volumes) EnsureNode(ctx context.Context, driver docker.ContainersDriver, name string, deadline time.Duration) docker.OpResult {
	r := op(driver.EnsureVolume(ctx, docker.VolumeSpec{Name: name}, map[string]string{identity.OwnerLabel(): v.targetID}, deadline))
	return runner.Worded(r, "volume create", deadline)
}

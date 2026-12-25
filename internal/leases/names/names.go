// Package names is every name the target runner gives a lease's things on its
// node, and the few constants the leases area's packages share. Java:
// TargetNames, the label keys of LeaseContainers, LeaseExecs.WORK_KEY,
// SlotPolicy.WORKSPACE_TARGET / workAlias / NodeArtifacts,
// NodeMirrorPlane.NODE_GOPROXY / NODE_GIT_URL / ARTIFACTS_VARIABLES,
// ReleaseWork.GIT and LeaseLauncher.brief.
//
// Every name is derived from the runner identity and the target id, never
// taken from a frame whole, so no frame can point the runner at a container
// or a volume it does not own. <id8> is the target id's first eight characters.
//
//   - a lease's container: qits-system-runner-lease-<leaseId>-<id8>
//   - a work volume: qits-system-runner-work-<workKey>-<id8>
//   - a release request's git store: qits-system-runner-work-<workKey>-git-<id8>
//   - a project's session files: qits-system-runner-sessions-<project>-<id8>
//   - the login probe: qits-system-runner-login-probe-<id8>, and so on.
//
// Spelled here, not through identity.NodeName, which caps its purpose at 41
// characters: "lease-<uuid>" is 42 and a retired desk's "work-desk-<uuid>" 46. The spelling is
// NodeName's exactly, and every id passes ID first.
package names

import (
	"fmt"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
)

// ID is what a lease id or a work key may be: a DNS label.
var ID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,99}$`)

// IDPattern is ID's pattern as the Java spells it in refusals.
const IDPattern = "[a-z0-9][a-z0-9-]{0,99}"

// WorkKey is a release request's work key (qits-3601). Java: LeaseExecs.WORK_KEY.
var WorkKey = regexp.MustCompile(`^rel-[A-Za-z0-9][A-Za-z0-9_-]{0,95}$`)

// ProjectID is a lease's project as the wire allows it (qits-4739).
var ProjectID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// ProjectIDPattern is ProjectID's pattern, for refusals.
const ProjectIDPattern = "[A-Za-z0-9][A-Za-z0-9_-]{0,63}"

const (
	Lease            = "lease"
	Work             = "work"
	GitSuffix        = "-git"
	Sessions         = "sessions"
	SessionFiles     = "session-files"
	LoginProbe       = "login-probe"
	FirstRun         = "first-run"
	SignInPrefix     = "sign-in-"
	ClaudeCredential = "claude-credential"
	ClaudeSignInHome = "claude-sign-in-home"
	AgyCredential    = "agy-credential"
	AgySignInHome    = "agy-sign-in-home"
)

// Label key suffixes of a lease container (LeaseContainers).
const (
	SlotTypeLabelSuffix   = "slot-type"
	SpecHashLabelSuffix   = "spec-hash"
	MountsLabelSuffix     = "mounts"
	GenerationLabelSuffix = "generation"
)

// SlotTypeLabel is qits.system.runner.slot-type.
func SlotTypeLabel() string { return identity.DriverNamespace() + SlotTypeLabelSuffix }

// SpecHashLabel is qits.system.runner.spec-hash.
func SpecHashLabel() string { return identity.DriverNamespace() + SpecHashLabelSuffix }

// MountsLabel is qits.system.runner.mounts.
func MountsLabel() string { return identity.DriverNamespace() + MountsLabelSuffix }

// GenerationLabel is qits.system.runner.generation.
func GenerationLabel() string { return identity.DriverNamespace() + GenerationLabelSuffix }

// Paths and variables shared by the policy, the launcher and the execs.
const (
	// WorkspaceTarget is where a lease sees its work volume. Java: SlotPolicy.WORKSPACE_TARGET.
	WorkspaceTarget = "/workspace"
	// ReleaseGit is a release request's git store below its work directory. Java: ReleaseWork.GIT.
	ReleaseGit = "git"
	// NodeGoproxy is the variable a RELEASE lease gets the node's GOPROXY in. Java: NodeMirrorPlane.NODE_GOPROXY.
	NodeGoproxy = "QITS_NODE_GOPROXY"
	// NodeGitURL is the node mirror's git base for a RELEASE lease. Java: NodeMirrorPlane.NODE_GIT_URL.
	NodeGitURL = "QITS_NODE_GIT_URL"
	// KVMDevice is the node's kvm device. Java: KvmProbe.DEVICE.
	KVMDevice = "/dev/kvm"
)

// ArtifactsVariables are the registry variables the node mirror replaces in a
// RELEASE lease's environment. Java: NodeMirrorPlane.ARTIFACTS_VARIABLES.
func ArtifactsVariables() []string {
	return []string{"QITS_MAVEN_REPOSITORY_URL", "QITS_MAVEN_CENTRAL_URL", "QITS_MAVEN_GOOGLE_URL",
		"QITS_NPM_REGISTRY_URL", "QITS_NPM_PROXY_URL", "GOPROXY"}
}

// NodeArtifacts is where a lease of a type gets the node mirror's artifacts
// addresses (qits-3004, qits-3377). Java: SlotPolicy.NodeArtifacts.
type NodeArtifacts int

const (
	// ArtifactsSpec is the spec's environment as it is (WORKSPACE).
	ArtifactsSpec NodeArtifacts = iota
	// ArtifactsLeaseNetwork is the node's values in the environment while they
	// are reached from the lease network (RELEASE).
	ArtifactsLeaseNetwork
)

// InEnvironment reports whether the node's values replace the spec's own.
func (n NodeArtifacts) InEnvironment() bool { return n != ArtifactsSpec }

func (n NodeArtifacts) String() string {
	if n == ArtifactsLeaseNetwork {
		return "LEASE_NETWORK"
	}
	return "SPEC"
}

// WorkAlias is /work/<workKey> for a release work key, else "" (qits-3601).
// Java: SlotPolicy.workAlias.
func WorkAlias(workKey *string) string {
	if workKey == nil || !WorkKey.MatchString(*workKey) {
		return ""
	}
	return protocol.PreparerWorkDir + "/" + *workKey
}

// Brief is text stripped and cut to its last 400 characters. Java: LeaseLauncher.brief.
func Brief(text string) string {
	s := strings.TrimSpace(text)
	r := []rune(s)
	if len(r) > 400 {
		return "…" + string(r[len(r)-400:])
	}
	return s
}

// Names derives the names of one target. Java: TargetNames.
type Names struct {
	targetID string
}

// New is the names of targetID.
func New(targetID string) Names { return Names{targetID: targetID} }

// TargetID is the target id.
func (n Names) TargetID() string { return n.targetID }

// ID8 is the target id's first eight characters.
func (n Names) ID8() string {
	if len(n.targetID) > 8 {
		return n.targetID[:8]
	}
	return n.targetID
}

// Require checks that value can be part of a name.
func Require(what, value string) (string, error) {
	if !ID.MatchString(value) {
		return "", fmt.Errorf("%s '%s' cannot be part of a name (%s)", what, value, IDPattern)
	}
	return value, nil
}

func (n Names) named(purpose, id string) string {
	return identity.NamePrefix + "-" + purpose + "-" + id + "-" + n.ID8()
}

// Container is qits-system-runner-lease-<leaseId>-<id8>.
func (n Names) Container(leaseID string) (string, error) {
	id, err := Require("lease id", leaseID)
	if err != nil {
		return "", err
	}
	return n.named(Lease, id), nil
}

// WorkVolume is qits-system-runner-work-<workKey>-<id8>.
func (n Names) WorkVolume(workKey string) (string, error) {
	key, err := Require("work key", workKey)
	if err != nil {
		return "", err
	}
	return n.named(Work, key), nil
}

// WorkGitVolume is qits-system-runner-work-<workKey>-git-<id8> (qits-3510).
func (n Names) WorkGitVolume(workKey string) (string, error) {
	key, err := Require("work key", workKey)
	if err != nil {
		return "", err
	}
	return n.named(Work, key+GitSuffix), nil
}

// SessionVolume is qits-system-runner-sessions-<project>-<id8> (qits-4739). It
// is 101 characters at most; a volume name may have 190.
func (n Names) SessionVolume(project string) (string, error) {
	if !ProjectID.MatchString(project) {
		return "", fmt.Errorf("project '%s' cannot be part of a name (%s)", project, ProjectIDPattern)
	}
	return n.named(Sessions, project), nil
}

// SessionFiles is qits-system-runner-session-files-<id8>, the helper that
// makes a session volume ready.
func (n Names) SessionFiles() string { return n.Node(SessionFiles) }

// IsSessionFiles reports whether container is one run of that helper.
func (n Names) IsSessionFiles(container string) bool {
	return strings.HasPrefix(container, n.SessionFiles()+"-")
}

// Node is qits-system-runner-<purpose>-<id8>.
func (n Names) Node(purpose string) string { return identity.MustNodeName(n.targetID, purpose) }

// LoginProbe is qits-system-runner-login-probe-<id8>.
func (n Names) LoginProbe() string { return n.Node(LoginProbe) }

// FirstRun is qits-system-runner-first-run-<id8>.
func (n Names) FirstRun() string { return n.Node(FirstRun) }

// ClaudeCredential is qits-system-runner-claude-credential-<id8>.
func (n Names) ClaudeCredential() string { return n.Node(ClaudeCredential) }

// ClaudeSignInHome is qits-system-runner-claude-sign-in-home-<id8>.
func (n Names) ClaudeSignInHome() string { return n.Node(ClaudeSignInHome) }

// AgyCredential is qits-system-runner-agy-credential-<id8>.
func (n Names) AgyCredential() string { return n.Node(AgyCredential) }

// AgySignInHome is qits-system-runner-agy-sign-in-home-<id8>.
func (n Names) AgySignInHome() string { return n.Node(AgySignInHome) }

// SignIn is qits-system-runner-sign-in-<harness>-<id8>.
func (n Names) SignIn(harness string) (string, error) {
	h, err := Require("harness", harness)
	if err != nil {
		return "", err
	}
	return identity.NodeName(n.targetID, SignInPrefix+h)
}

func (n Names) between(name, purpose string) (string, bool) {
	prefix := identity.NamePrefix + "-" + purpose + "-"
	suffix := "-" + n.ID8()
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) || len(name) <= len(prefix)+len(suffix) {
		return "", false
	}
	return name[len(prefix) : len(name)-len(suffix)], true
}

// IsWorkVolume reports whether name is one of this runner's work volumes. A
// release request's git volume is not one.
func (n Names) IsWorkVolume(name string) bool {
	key, ok := n.between(name, Work)
	if !ok {
		return false
	}
	return ID.MatchString(key) && !(strings.HasPrefix(key, protocol.ReleaseWorkKeyPrefix) && strings.HasSuffix(key, GitSuffix))
}

// LeaseOf is the lease id Container spelled into name, or "" and false.
func (n Names) LeaseOf(name string) (string, bool) {
	id, ok := n.between(name, Lease)
	if !ok || !ID.MatchString(id) {
		return "", false
	}
	return id, true
}

// WorkKeyOf is the work key of a name IsWorkVolume accepts.
func (n Names) WorkKeyOf(name string) (string, bool) {
	if !n.IsWorkVolume(name) {
		return "", false
	}
	key, _ := n.between(name, Work)
	return key, true
}

var volumeNotFound = regexp.MustCompile(`\bvolume \S+ not found`)

// Absent reports whether docker's detail says the object is not there.
// Java: TargetVolumes.absent (narrower than runner.Absent: a "not found" of
// anything else, an image say, is not the container's or volume's absence).
func Absent(detail string) bool {
	t := strings.ToLower(detail)
	return strings.Contains(t, "no such container") || strings.Contains(t, "no such object") ||
		strings.Contains(t, "no such volume") || volumeNotFound.MatchString(t)
}

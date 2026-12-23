package slots

import (
	"reflect"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
)

const (
	registry    = "registry.qits.example.eu/qits/"
	wsImage     = registry + "workspace:2026.1023.1"
	deskImage   = registry + "project-agent:2026.1023.1"
	relImage    = registry + "build-images/ci-slot:2026.1207.1"
	releaseKey  = "rel-qrels-rr-1"
	project     = "0b7c1f0e-3f54-4f0e-9a55-0d5c2f6c9e11"
	step        = "./mvnw -B verify"
	leaseName   = "qits-system-runner-lease-l1-1a2b3c4d"
	leases      = "qits-system-runner-leases-1a2b3c4d"
	relVolume   = "qits-system-runner-work-rel-qrels-rr-1-1a2b3c4d"
	nodeGitName = "qits-system-runner-node-git-1a2b3c4d"
)

var (
	images = protocol.SlotImages{Workspace: ptr(registry + "workspace"), Desk: ptr(registry + "project-agent"),
		Release: ptr(registry + "build-images")}
	mounts    = Mounts{WorkVolume: "qits-system-runner-work-ws-42-1a2b3c4d", Credential: "qits_shared_dot_claude", M2: "qits_shared_m2", PNPM: "qits_shared_pnpm"}
	allMounts = mounts
	build     = &Build{Network: "qits-system-runner-build-1a2b3c4d", BuildkitHost: "tcp://qits-system-runner-buildkitd-1a2b3c4d:1234"}
	ns        = docker.MustLabelNamespace(identity.DriverNamespace())
)

func ptr[T any](v T) *T { return &v }

func env() map[string]string { return map[string]string{"QITS_TOKEN": "qits_tok_X", "TZ": "UTC"} }

func stepEnv() map[string]string {
	e := env()
	e[protocol.EnvReleaseStep] = step
	return e
}

func envOf(t protocol.SlotType) map[string]string {
	if t == protocol.SlotRelease {
		return stepEnv()
	}
	return env()
}

func with(m map[string]string, kv ...string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

func limits() protocol.Limits {
	return protocol.Limits{Memory: ptr("4g"), MemorySwap: ptr("8g"), PidsLimit: ptr(int64(512)), CPUs: ptr("2"), OOMScoreAdj: ptr(800)}
}

func spec(image string, e map[string]string, user *string) protocol.LeaseSpec {
	return protocol.LeaseSpec{Image: image, Env: e, User: user, Limits: limits()}
}

func specU(image string, e map[string]string, user string) protocol.LeaseSpec {
	return spec(image, e, &user)
}

func memOnly(m string) protocol.Limits { return protocol.Limits{Memory: &m} }

func entry(t protocol.SlotType, s protocol.LeaseSpec, workKey *string) protocol.LeaseEntry {
	e := protocol.LeaseEntry{LeaseID: "l1", SlotType: t, Desired: protocol.DesiredRunning, Spec: &s, SpecHash: ptr("h1"), WorkVolume: workKey}
	if t == protocol.SlotImageBuild {
		e.ImageBuild = &protocol.ImageBuild{Worktree: ptr("worktrees/fold"), Context: ptr("."), DockerfileDir: ptr("docker"), Dockerfile: ptr("Dockerfile")}
	}
	return e
}

func imageOf(t protocol.SlotType) string {
	switch t {
	case protocol.SlotWorkspace:
		return wsImage
	case protocol.SlotDesk:
		return deskImage
	}
	return relImage
}

func keyOf(t protocol.SlotType) *string {
	switch t {
	case protocol.SlotWorkspace:
		return ptr("ws-42")
	case protocol.SlotDesk:
		return ptr("desk-7")
	}
	return ptr(releaseKey)
}

func releaseMounts() Mounts {
	return Mounts{WorkVolume: relVolume, Credential: "qits_shared_dot_claude", M2: "qits_shared_m2", PNPM: "qits_shared_pnpm", NodeGit: nodeGitName}
}

// nodeArtifacts is NodeMirrorPlane.nodeArtifacts(gateway), in ARTIFACTS_VARIABLES' order.
func nodeArtifacts(gateway string) map[string]string {
	r := "http://" + gateway + ":47380/artifacts/registry"
	return map[string]string{
		"QITS_MAVEN_REPOSITORY_URL": r + "/artifacts/maven/maven",
		"QITS_MAVEN_CENTRAL_URL":    r + "/artifacts/maven/central",
		"QITS_MAVEN_GOOGLE_URL":     r + "/artifacts/maven/google",
		"QITS_NPM_REGISTRY_URL":     r + "/artifacts/npm/npm/",
		"QITS_NPM_PROXY_URL":        r + "/artifacts/npm/npmjs/",
		"GOPROXY":                   r + "/artifacts/go/go," + r + "/artifacts/go/golang,off",
	}
}

func cs(t *testing.T, p *Policy, o Options) docker.ContainerSpec {
	t.Helper()
	c, err := p.ContainerSpec(o)
	if err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	return c
}

func eq(t *testing.T, want, got any, msg ...string) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("%s\nwant %#v\n got %#v", strings.Join(msg, " "), want, got)
	}
}

func refusal(p *Policy, e protocol.LeaseEntry, i protocol.SlotImages) string {
	why, _ := p.Refusal(e, i)
	return why
}

func refused(p *Policy, e protocol.LeaseEntry) bool {
	_, r := p.Refusal(e, images)
	return r
}

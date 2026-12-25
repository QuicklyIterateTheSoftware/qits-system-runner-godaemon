package slots

import (
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
)

// Java: SlotPolicyTest. Every cell of the table, and the refusals.

var agentTypes = []protocol.SlotType{protocol.SlotWorkspace}
var allTypes = []protocol.SlotType{protocol.SlotWorkspace, protocol.SlotRelease, protocol.SlotImageBuild}

func o(s protocol.LeaseSpec, m Mounts, b *Build, values map[string]string) Options {
	return Options{Name: leaseName, Spec: s, Mounts: m, Build: b, LeaseNetwork: leases, NodeArtifacts: values}
}

func TestTheNodesArtifactsValuesLeaveTheAgentTypesSpecsAlone(t *testing.T) {
	goproxy := "https://registry.qits.example.eu/artifacts/go/go,https://registry.qits.example.eu/artifacts/go/golang,off"
	platform := with(env(), "QITS_MAVEN_REPOSITORY_URL", "https://registry.qits.example.eu/artifacts/maven/maven", "GOPROXY", goproxy)
	node := nodeArtifacts("172.30.0.1")
	for _, k := range names.ArtifactsVariables() {
		if _, ok := node[k]; !ok {
			t.Fatal(k)
		}
	}
	for _, typ := range agentTypes {
		c := cs(t, Of(typ), o(specU(imageOf(typ), platform, "1000"), allMounts, build, node))
		eq(t, platform["QITS_MAVEN_REPOSITORY_URL"], c.Env["QITS_MAVEN_REPOSITORY_URL"], string(typ))
		eq(t, goproxy, c.Env["GOPROXY"])
		if _, ok := c.Env["QITS_NODE_GOPROXY"]; ok {
			t.Fatal(typ)
		}
	}
}

func TestWorkspaceAndDeskMountTheGitRoutingVolumeAtRunQitsNode(t *testing.T) {
	withRouting := allMounts
	withRouting.NodeGit = nodeGitName
	routing := docker.SharedMount{SharedName: nodeGitName, ContainerPath: "/run/qits-node"}
	for _, typ := range agentTypes {
		p := Of(typ)
		if !p.NodeGit {
			t.Fatal(typ)
		}
		c := cs(t, p, o(specU(imageOf(typ), env(), "1000"), withRouting, build, nil))
		eq(t, routing, c.SharedMounts[len(c.SharedMounts)-1])
		n := 0
		for _, m := range c.SharedMounts {
			if m.SharedName == nodeGitName {
				n++
			}
		}
		eq(t, 1, n)
		without := cs(t, p, o(specU(imageOf(typ), env(), "1000"), allMounts, build, nil))
		for _, m := range without.SharedMounts {
			if m.ContainerPath == "/run/qits-node" {
				t.Fatal("no routing volume named, nothing at /run/qits-node")
			}
		}
	}
}

func TestNoLeaseMountsARemovedCiCacheOrAGoCache(t *testing.T) {
	ci := regexp.MustCompile(`.*-ci-(git|daemon|m2|pnpm|gomod)-.*`)
	for _, typ := range agentTypes {
		c := cs(t, Of(typ), o(specU(imageOf(typ), env(), "1000"), allMounts, build, nil))
		for _, m := range c.SharedMounts {
			if strings.HasPrefix(m.ContainerPath, "/caches/go") || ci.MatchString(m.SharedName) || strings.Contains(m.SharedName, "-ci-") {
				t.Fatal(m)
			}
		}
	}
}

func TestAWorkspaceLeaseNeverGetsBuildkitHostAndRunsOnTheLeaseNetwork(t *testing.T) {
	for _, typ := range agentTypes {
		p := Of(typ)
		c := cs(t, p, o(specU(imageOf(typ), env(), "1000"), allMounts, build, nil))
		if _, ok := c.Env["BUILDKIT_HOST"]; ok {
			t.Fatal(typ)
		}
		n1, _ := p.Networks(build, leases)
		n2, _ := p.Networks(nil, leases)
		eq(t, []string{leases}, n1)
		eq(t, []string{leases}, n2)
		eq(t, leases, c.Network)
	}
}

func TestAWorkspaceLeaseWithoutItsLeaseNetworkIsNeverSpecified(t *testing.T) {
	for _, typ := range agentTypes {
		p := Of(typ)
		for _, none := range []string{"", " "} {
			op := o(specU(imageOf(typ), env(), "1000"), mounts, nil, nil)
			op.LeaseNetwork = none
			if _, err := p.ContainerSpec(op); err == nil {
				t.Fatal(typ, none)
			}
			if _, err := p.Networks(nil, none); err == nil {
				t.Fatal(typ, none)
			}
		}
	}
}

func TestAnImageBuildLeaseWithoutItsBuildPlaneIsNeverSpecified(t *testing.T) {
	op := o(specU(relImage, map[string]string{}, "1001"), allMounts, nil, nil)
	op.ImageBuild = &protocol.ImageBuild{}
	if _, err := ImageBuild.ContainerSpec(op); err == nil {
		t.Fatal("no build plane")
	}
	if _, err := ImageBuild.Networks(nil, leases); err == nil {
		t.Fatal("no build network")
	}
}

func assertContainer(t *testing.T, c docker.ContainerSpec, image, user string) {
	t.Helper()
	eq(t, image, c.Image)
	eq(t, leaseName, c.ExplicitName)
	eq(t, user, c.User)
	eq(t, true, c.Init)
	eq(t, leases, c.Network, "the lease network, never bridge (qits-2269)")
	if len(c.ExtraNetworks)+len(c.DNS)+len(c.Aliases)+len(c.AddHosts)+len(c.Entrypoint)+len(c.Args) != 0 || c.HostDockerSocket {
		t.Fatalf("%+v", c)
	}
	eq(t, []docker.VolumeMount{{VolumeName: mounts.WorkVolume, ContainerPath: "/workspace"}}, c.VolumeMounts)
	eq(t, []docker.SharedMount{{SharedName: "qits_shared_dot_claude", ContainerPath: "/claude-home"},
		{SharedName: "qits_shared_m2", ContainerPath: "/caches/m2"}, {SharedName: "qits_shared_pnpm", ContainerPath: "/caches/pnpm"}}, c.SharedMounts)
	eq(t, with(env(), "CLAUDE_CONFIG_DIR", "/claude-home/.claude"), c.Env)
	eq(t, docker.SecurityPosture{Memory: "4g", MemorySwap: "8g", PidsLimit: ptr(int64(512)), Cpus: "2", OomScoreAdj: ptr(800)}, c.Security)
	eq(t, docker.PullMissing, c.PullPolicy)
}

func TestWorkspaceIsTheDossiersColumn(t *testing.T) {
	ws := Of(protocol.SlotWorkspace)
	if !ws.CredentialHome || !ws.WorkVolume || ws.BuildNetwork || ws.InjectsBuildkitHost || ws.CapDropAll || ws.NoNewPrivileges ||
		!ws.Init || ws.RestartUnlessStopped || ws.Lifecycle().RestartsUnlessStopped() || ws.WorkKeyPrefix != "ws-" {
		t.Fatalf("%+v", ws)
	}
	eq(t, []Cache{M2, PNPM}, ws.Caches)
	n, _ := ws.RunNetwork(leases)
	eq(t, leases, n)
	assertContainer(t, cs(t, ws, o(specU(wsImage, env(), "1000"), mounts, nil, nil)), wsImage, "1000")
}

// qits-4856: the DESK type is retired; For and Of know no policy for it, so its lease fails.
func TestTheRetiredDeskTypeHasNoPolicy(t *testing.T) {
	e := entry("DESK", specU(wsImage, env(), "1000"), ptr("desk-1"))
	if Of("DESK") != nil || For(e) != nil {
		t.Fatal("a DESK lease has a policy")
	}
}

func TestAWorkspaceLeaseAlwaysMountsTheCredentialVolumeAtClaudeHome(t *testing.T) {
	for _, typ := range agentTypes {
		for _, cred := range []string{"qits-system-runner-dot-claude-1a2b3c4d", "qits_shared_dot_claude"} {
			c := cs(t, Of(typ), o(specU(imageOf(typ), map[string]string{}, "1000"), Mounts{WorkVolume: "w", Credential: cred, M2: "m", PNPM: "p"}, nil, nil))
			found := false
			for _, m := range c.SharedMounts {
				found = found || m == docker.SharedMount{SharedName: cred, ContainerPath: "/claude-home"}
			}
			if !found || c.Env["CLAUDE_CONFIG_DIR"] != "/claude-home/.claude" {
				t.Fatal(typ, cred)
			}
		}
	}
}

// --- the refusals ---

func TestASpecEnvKeyThePolicyOwnsIsRefusedNamingIt(t *testing.T) {
	for _, typ := range allTypes {
		for _, key := range []string{"BUILDKIT_HOST", "HOME", "CLAUDE_CONFIG_DIR", "QITS_LEASE_ID", "QITS_TARGET_ID"} {
			e := entry(typ, specU(imageOf(typ), with(envOf(typ), key, "/somewhere"), "1000"), keyOf(typ))
			why, r := Of(typ).Refusal(e, images)
			if !r || !strings.Contains(why, key) {
				t.Fatal(typ, key, why)
			}
		}
		if why, r := Of(typ).Refusal(entry(typ, specU(imageOf(typ), envOf(typ), "1000"), keyOf(typ)), images); r {
			t.Fatal(typ, why)
		}
	}
}

func TestTheImageMustStartWithItsTypesPinnedPrefix(t *testing.T) {
	if !strings.Contains(refusal(Workspace, entry(protocol.SlotWorkspace, specU(otherImage, nil, "1000"), ptr("ws-1")), images), "is not a WORKSPACE image") {
		t.Fatal("ws")
	}
	if !strings.Contains(refusal(Workspace, entry(protocol.SlotWorkspace, specU("docker.io/library/alpine:3", nil, "1000"), ptr("ws-1")), images), "is not a WORKSPACE image") {
		t.Fatal("elsewhere")
	}
	if !strings.Contains(refusal(Workspace, entry(protocol.SlotWorkspace, specU(wsImage, nil, "1000"), ptr("ws-1")), protocol.SlotImages{}), "no WORKSPACE image is pinned") {
		t.Fatal("none")
	}
}

func TestTheUserComesFromTheSpecAndIsNeverRoot(t *testing.T) {
	for _, root := range []string{"0", "00", "root", "0:0", "root:1000", "ROOT"} {
		if !refused(Workspace, entry(protocol.SlotWorkspace, specU(wsImage, nil, root), ptr("ws-1"))) {
			t.Fatal(root)
		}
	}
	for _, none := range []*string{nil, ptr(""), ptr("  ")} {
		if !strings.Contains(refusal(Workspace, entry(protocol.SlotWorkspace, spec(wsImage, nil, none), ptr("ws-1")), images), "must name its user") {
			t.Fatal(none)
		}
	}
	for _, user := range []string{"1000", "1001", "1000:1000", "10"} {
		if refused(Workspace, entry(protocol.SlotWorkspace, specU(wsImage, nil, user), ptr("ws-1"))) {
			t.Fatal(user)
		}
	}
}

func TestAWorkspaceLeaseNeedsAWorkKeyOfItsOwnKind(t *testing.T) {
	if !refused(Workspace, entry(protocol.SlotWorkspace, specU(wsImage, nil, "1000"), nil)) ||
		!refused(Workspace, entry(protocol.SlotWorkspace, specU(wsImage, nil, "1000"), ptr("desk-1"))) ||
		!refused(Workspace, entry(protocol.SlotWorkspace, specU(wsImage, nil, "1000"), ptr("ws-../x"))) ||
		refused(Workspace, entry(protocol.SlotWorkspace, specU(wsImage, nil, "1000"), ptr("ws-1000178"))) {
		t.Fatal("work keys")
	}
	eq(t, "a WORKSPACE lease needs a work key ws-<id>, not null", refusal(Workspace, entry(protocol.SlotWorkspace, specU(wsImage, nil, "1000"), nil), images))
}

// --- RELEASE (qits-3372) ---

func TestReleaseIsTheDossiersColumn(t *testing.T) {
	r := Of(protocol.SlotRelease)
	if r.CredentialHome || !r.WorkVolume || len(r.Caches) != 0 || r.BuildNetwork || r.InjectsBuildkitHost || !r.CapDropAll ||
		!r.NoNewPrivileges || !r.Init || r.RestartUnlessStopped || r.Lifecycle().RestartsUnlessStopped() || r.NodeGit ||
		r.AgentVolumes() || r.WorkKeyPrefix != "rel-" || !r.Step {
		t.Fatalf("%+v", r)
	}
	n, _ := r.Networks(nil, leases)
	eq(t, []string{leases}, n)
	s := protocol.LeaseSpec{Image: relImage, Env: stepEnv(), User: ptr("1001"), Limits: memOnly("4000m")}
	c := cs(t, r, o(s, releaseMounts(), nil, nil))
	eq(t, relImage, c.Image)
	eq(t, "1001", c.User)
	eq(t, true, c.Init)
	eq(t, leases, c.Network)
	eq(t, []docker.VolumeMount{{VolumeName: relVolume, ContainerPath: "/workspace"}}, c.VolumeMounts)
	eq(t, []docker.SharedMount(nil), c.SharedMounts, "no credential volume, cache or routing volume")
	eq(t, stepEnv(), c.Env)
	eq(t, []string{"/bin/sh"}, c.Entrypoint)
	eq(t, []string{"-c", StepWrapper}, c.Args)
	eq(t, docker.SecurityPosture{CapDropAll: true, NoNewPrivileges: true, Memory: "4000m"}, c.Security)
}

func TestAReleaseLeaseSeesItsWorkVolumeAtWorkKeyTooWhereThePreparerSeesIt(t *testing.T) {
	s := protocol.LeaseSpec{Image: relImage, Env: stepEnv(), User: ptr("1001"), Limits: memOnly("4000m")}
	m := releaseMounts().WithWorkKey(releaseKey)
	eq(t, releaseKey, m.WorkKey)
	eq(t, []docker.VolumeMount{{VolumeName: relVolume, ContainerPath: "/workspace"}, {VolumeName: relVolume, ContainerPath: "/work/" + releaseKey}},
		cs(t, Release, o(s, m, nil, nil)).VolumeMounts)
	eq(t, []docker.VolumeMount{{VolumeName: relVolume, ContainerPath: "/workspace"}},
		cs(t, Release, o(s, releaseMounts().WithWorkKey("rel-../x"), nil, nil)).VolumeMounts, "a key that could climb out is never a path")
	ps := protocol.LeaseSpec{Image: relImage, Env: map[string]string{}, User: ptr("1001"), Limits: memOnly("1g")}
	eq(t, []docker.VolumeMount{{VolumeName: relVolume, ContainerPath: "/work"}}, cs(t, Preparer, o(ps, m, nil, nil)).VolumeMounts)
	eq(t, "/work/rel-a_b-1", names.WorkAlias(ptr("rel-a_b-1")))
}

func TestReleaseGetsTheNodesArtifactsInTheEnvironmentTheAgentTypesReadTheFile(t *testing.T) {
	eq(t, names.ArtifactsLeaseNetwork, Release.NodeArtifacts)
	for _, a := range []*Policy{Workspace} {
		eq(t, names.ArtifactsSpec, a.NodeArtifacts)
		if !a.NodeGit {
			t.Fatal(a)
		}
	}
}

func releasePlatformEnv() map[string]string {
	return with(stepEnv(),
		"QITS_MAVEN_REPOSITORY_URL", "https://registry.qits.example.eu/artifacts/maven/maven",
		"QITS_MAVEN_CENTRAL_URL", "https://registry.qits.example.eu/artifacts/maven/central",
		"QITS_MAVEN_GOOGLE_URL", "https://registry.qits.example.eu/artifacts/maven/google",
		"QITS_NPM_REGISTRY_URL", "https://registry.qits.example.eu/artifacts/npm/npm/",
		"QITS_NPM_PROXY_URL", "https://registry.qits.example.eu/artifacts/npm/npmjs/",
		"GOPROXY", "https://registry.qits.example.eu/artifacts/go/go,https://registry.qits.example.eu/artifacts/go/golang,off",
		"GONOSUMDB", "qits.example.eu")
}

func assertReleaseHasNoBuildPlaneNoTokenAndNoSharedMount(t *testing.T, c docker.ContainerSpec) {
	t.Helper()
	for k := range c.Env {
		if k == "BUILDKIT_HOST" || k == "CLAUDE_CONFIG_DIR" || strings.Contains(k, "SECRET") || strings.Contains(k, "CLIENT") {
			t.Fatal(k)
		}
	}
	eq(t, leases, c.Network)
	if len(c.ExtraNetworks) != 0 || c.HostDockerSocket || len(c.SharedMounts) != 0 {
		t.Fatalf("%+v", c)
	}
	eq(t, []docker.VolumeMount{{VolumeName: relVolume, ContainerPath: "/workspace"}}, c.VolumeMounts)
}

func TestAReleaseLeaseReadsArtifactsThroughTheNodeWhileTheMirrorRoutesThem(t *testing.T) {
	node := nodeArtifacts("172.30.0.1")
	platform := with(releasePlatformEnv(), "QITS_NODE_GOPROXY", "http://10.0.0.9:47380/artifacts/registry/evil,off")
	c := cs(t, Release, o(specU(relImage, platform, "1001"), releaseMounts(), build, node))
	expected := with(stepEnv(), "GONOSUMDB", "qits.example.eu", "QITS_NODE_GOPROXY", node["GOPROXY"])
	for k, v := range node {
		expected[k] = v
	}
	eq(t, expected, c.Env)
	eq(t, "qits_tok_X", c.Env["QITS_TOKEN"])
	assertReleaseHasNoBuildPlaneNoTokenAndNoSharedMount(t, c)
	partial := cs(t, Release, o(specU(relImage, stepEnv(), "1001"), releaseMounts(), build, node))
	eq(t, stepEnv(), partial.Env, "a key the spec lacks stays out, GOPROXY with it")
}

func TestAReleaseLeaseKeepsItsSpecsAddressesWhileTheMirrorRoutesNone(t *testing.T) {
	platform := releasePlatformEnv()
	forged := with(platform, "QITS_NODE_GOPROXY", "http://10.0.0.9:47380/artifacts/registry/evil,off")
	c := cs(t, Release, o(specU(relImage, forged, "1001"), releaseMounts(), nil, map[string]string{}))
	eq(t, platform, c.Env)
	assertReleaseHasNoBuildPlaneNoTokenAndNoSharedMount(t, c)
	eq(t, cs(t, Release, o(specU(relImage, platform, "1001"), releaseMounts(), nil, nil)).Env, c.Env)
}

func TestAReleaseLeaseGetsTheNodesGitBaseOnlyWhileTheGitRoutingIsWritten(t *testing.T) {
	git := "http://172.30.0.1:47380/git/"
	forged := with(stepEnv(), "QITS_NODE_GIT_URL", "http://10.0.0.9:47380/git/")
	on := cs(t, Release, o(specU(relImage, forged, "1001"), releaseMounts(), nil, map[string]string{"QITS_NODE_GIT_URL": git}))
	eq(t, with(stepEnv(), "QITS_NODE_GIT_URL", git), on.Env)
	assertReleaseHasNoBuildPlaneNoTokenAndNoSharedMount(t, on)
	withArtifacts := with(nodeArtifacts("172.30.0.1"), "QITS_NODE_GIT_URL", git)
	both := cs(t, Release, o(specU(relImage, releasePlatformEnv(), "1001"), releaseMounts(), nil, withArtifacts))
	eq(t, git, both.Env["QITS_NODE_GIT_URL"])
	eq(t, withArtifacts["QITS_MAVEN_REPOSITORY_URL"], both.Env["QITS_MAVEN_REPOSITORY_URL"])
	for _, off := range []map[string]string{{}, nodeArtifacts("172.30.0.1")} {
		c := cs(t, Release, o(specU(relImage, forged, "1001"), releaseMounts(), nil, off))
		eq(t, stepEnv(), c.Env)
	}
}

func TestTheAgentTypesNeverGetTheGitBaseInTheirEnvironment(t *testing.T) {
	for _, a := range []*Policy{Workspace} {
		c := cs(t, a, o(specU(registry+strings.ToLower(string(a.Type))+":1", stepEnv(), "1001"), releaseMounts(), nil,
			map[string]string{"QITS_NODE_GIT_URL": "http://172.30.0.1:47380/git/"}))
		if _, ok := c.Env["QITS_NODE_GIT_URL"]; ok {
			t.Fatal(a)
		}
	}
}

func TestAReleaseSpecMayNotAskForTheBuildPlane(t *testing.T) {
	e := entry(protocol.SlotRelease, specU(relImage, with(stepEnv(), "BUILDKIT_HOST", "tcp://somewhere:1234"), "1001"), ptr(releaseKey))
	if !strings.Contains(refusal(Release, e, images), "spec env BUILDKIT_HOST is set by the RELEASE slot policy") {
		t.Fatal(refusal(Release, e, images))
	}
}

func runShell(t *testing.T, script string, envs ...string) (string, int) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Env = append(os.Environ(), envs...)
	out, err := cmd.Output()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}

func TestTheStepWrapperRunsTheScriptOnceInTheWorkspaceWithStderrJoinedAndItsExitCode(t *testing.T) {
	if !strings.HasPrefix(StepWrapper, "cd /workspace || exit\n") {
		t.Fatal(StepWrapper)
	}
	ws, _ := filepath.EvalSymlinks(t.TempDir())
	out, code := runShell(t, strings.ReplaceAll(StepWrapper, "/workspace", ws),
		protocol.EnvReleaseStep+"=pwd; echo out; echo err >&2; touch made-here; exit 7")
	eq(t, 7, code)
	eq(t, ws+"\nout\nerr\n", out)
	if _, err := os.Stat(filepath.Join(ws, "made-here")); err != nil {
		t.Fatal(err)
	}
}

func TestAReleaseLeaseWithoutAStepScriptIsHeldOpenForTheOwnersCommands(t *testing.T) {
	for _, none := range []*string{nil, ptr(""), ptr("  ")} {
		e := env()
		if none != nil {
			e[protocol.EnvReleaseStep] = *none
		}
		s := specU(relImage, e, "1001")
		if refused(Release, entry(protocol.SlotRelease, s, ptr(releaseKey))) {
			t.Fatal("qits-3601: no step script is a lease the owner runs commands in")
		}
		c := cs(t, Release, o(s, releaseMounts(), nil, nil))
		eq(t, []string{"/bin/sh"}, c.Entrypoint)
		eq(t, []string{"-c", HoldWrapper}, c.Args)
	}
	eq(t, "cd /workspace || exit\nexec tail -f /dev/null\n", HoldWrapper)
	if len(cs(t, Workspace, o(specU(wsImage, stepEnv(), "1000"), mounts, nil, nil)).Entrypoint) != 0 {
		t.Fatal("no other type gets the wrapper")
	}
}

// --- the preparer (qits-3601) ---

func preparerEntry(s protocol.LeaseSpec) protocol.LeaseEntry {
	return protocol.LeaseEntry{LeaseID: "p1", SlotType: protocol.SlotRelease, Desired: protocol.DesiredRunning, Spec: &s,
		SpecHash: ptr("h1"), Role: ptr(protocol.RolePreparer)}
}

func TestAPreparerIsReleaseWithTheWholeReleaseWorkVolumeAndARestart(t *testing.T) {
	s := protocol.LeaseSpec{Image: relImage, Env: env(), User: ptr("1001"), Limits: memOnly("1024m")}
	if For(preparerEntry(s)) != Preparer || For(entry(protocol.SlotRelease, s, ptr(releaseKey))) != Release {
		t.Fatal("policy of")
	}
	w := protocol.LeaseEntry{LeaseID: "w1", SlotType: protocol.SlotWorkspace, Spec: &s, WorkVolume: ptr("ws-1"), Role: ptr(protocol.RolePreparer)}
	if For(w) != Workspace {
		t.Fatal("the role means something on a RELEASE lease alone")
	}
	p := Preparer
	if !p.Preparer() || Release.Preparer() || p.Type != protocol.SlotRelease || p.WorkVolume || p.Step || !p.RestartUnlessStopped ||
		!p.Lifecycle().RestartsUnlessStopped() || !p.CapDropAll || !p.NoNewPrivileges || !p.Init || p.AgentVolumes() {
		t.Fatalf("%+v", p)
	}
	if why, r := p.Refusal(preparerEntry(s), images); r {
		t.Fatal(why)
	}
	if !refused(p, preparerEntry(specU(wsImage, env(), "1001"))) || !refused(p, preparerEntry(specU(relImage, env(), "0"))) {
		t.Fatal("refusals")
	}
	m := Mounts{WorkVolume: "qits-system-runner-release-work-1a2b3c4d", Credential: "qits_shared_dot_claude", M2: "qits_shared_m2", PNPM: "qits_shared_pnpm", NodeGit: nodeGitName}
	c := cs(t, p, o(s, m, nil, nil))
	eq(t, []docker.VolumeMount{{VolumeName: "qits-system-runner-release-work-1a2b3c4d", ContainerPath: "/work"}}, c.VolumeMounts)
	eq(t, []docker.SharedMount(nil), c.SharedMounts)
	eq(t, []string{"/bin/sh"}, c.Entrypoint)
	eq(t, []string{"-c", PreparerWrapper}, c.Args)
	eq(t, docker.SecurityPosture{CapDropAll: true, NoNewPrivileges: true, Memory: "1024m"}, c.Security)
	eq(t, leases, c.Network)
	eq(t, NodeGitWhole, p.NodeGitObjects())
	eq(t, NodeGitRepository, Release.NodeGitObjects())
	eq(t, NodeGitNone, Workspace.NodeGitObjects())
}

func TestThePreparerWrapperRunsItsStepInWorkOrHoldsTheContainerOpen(t *testing.T) {
	work, _ := filepath.EvalSymlinks(t.TempDir())
	wrapper := strings.ReplaceAll(PreparerWrapper, "/work", work)
	out, code := runShell(t, wrapper, protocol.EnvReleaseStep+"=pwd; echo err >&2; exit 4")
	eq(t, 4, code)
	eq(t, work+"\nerr\n", out)
	if !strings.HasSuffix(PreparerWrapper, "exec tail -f /dev/null\n") {
		t.Fatal(PreparerWrapper)
	}
	cmd := exec.Command("/bin/sh", "-c", wrapper)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
		t.Fatal("held open")
	case <-time.After(300 * time.Millisecond):
	}
	cmd.Process.Kill()
	<-done
}

func TestAReleaseImageMustBeInTheBuildImagesDirectory(t *testing.T) {
	for _, image := range []string{registry + "build-images/ci-slot:1", registry + "build-images/go@sha256:abc", registry + "build-images:1"} {
		if why, r := Release.Refusal(entry(protocol.SlotRelease, specU(image, stepEnv(), "1001"), ptr(releaseKey)), images); r {
			t.Fatal(image, why)
		}
	}
	for _, image := range []string{registry + "build-images-other/x:1", registry + "build-images", registry + "workspace:1", "docker.io/library/alpine:3"} {
		if !strings.Contains(refusal(Release, entry(protocol.SlotRelease, specU(image, stepEnv(), "1001"), ptr(releaseKey)), images), "is not a RELEASE image") {
			t.Fatal(image)
		}
	}
	old := protocol.SlotImages{Workspace: ptr(registry + "workspace")}
	if !strings.Contains(refusal(Release, entry(protocol.SlotRelease, specU(relImage, stepEnv(), "1001"), ptr(releaseKey)), old), "no RELEASE image is pinned") {
		t.Fatal("old host")
	}
	if !UnderDirectory("r/qits/build-images/x", "r/qits/build-images/") || UnderDirectory("r/qits/build-images/", "r/qits/build-images/") {
		t.Fatal("under")
	}
}

func TestAReleaseLeaseNeedsARelWorkKeyAndRunsAsNoRoot(t *testing.T) {
	for _, wrong := range []*string{nil, ptr("ws-1"), ptr("rr-1"), ptr("desk-1"), ptr("rel-../x"), ptr("rel-A")} {
		if !refused(Release, entry(protocol.SlotRelease, specU(relImage, stepEnv(), "1001"), wrong)) {
			t.Fatal(wrong)
		}
	}
	for _, root := range []string{"0", "root", "0:0"} {
		if !refused(Release, entry(protocol.SlotRelease, specU(relImage, stepEnv(), root), ptr(releaseKey))) {
			t.Fatal(root)
		}
	}
	if !refused(Workspace, entry(protocol.SlotWorkspace, specU(wsImage, env(), "1000"), ptr(releaseKey))) {
		t.Fatal("a release request's volume is never a workspace's")
	}
}

// --- the request's own image builder (qits-3959) ---

func builderEnv(v string) map[string]string { return with(env(), protocol.EnvReleaseImageBuilder, v) }

func TestARequestLeaseThatAsksForItsBuilderDropsNoNewPrivilegesAndMayMakeUserNamespaces(t *testing.T) {
	b := specU(relImage, builderEnv(protocol.ImageBuilderRootless), "1001")
	if refused(Release, entry(protocol.SlotRelease, b, ptr(releaseKey))) || !Release.ImageBuilder(&b) {
		t.Fatal("builder")
	}
	c := cs(t, Release, o(b, releaseMounts().WithWorkKey(releaseKey), nil, nil))
	if !c.Security.CapDropAll || c.Security.NoNewPrivileges {
		t.Fatal(c.Security)
	}
	plain := specU(relImage, env(), "1001")
	if Release.ImageBuilder(&plain) {
		t.Fatal("absent")
	}
	p := cs(t, Release, o(plain, releaseMounts().WithWorkKey(releaseKey), nil, nil))
	if !p.Security.NoNewPrivileges {
		t.Fatal("nnp")
	}
	eq(t, p.VolumeMounts, c.VolumeMounts)
	eq(t, p.Network, c.Network)
	eq(t, p.Init, c.Init)
}

func TestOnlyARequestLeaseWithItsOwnBuilderGetsTheNodesRegistryTablesAndNeverTheSpecsOwn(t *testing.T) {
	registries := "[registry.\"quay.io\"]\n  mirrors = [\"172.31.0.1:47381/m/quay\"]\n"
	key := protocol.EnvReleaseBuildkitRegistryConfig
	encoded := base64.StdEncoding.EncodeToString([]byte(registries))
	b := specU(relImage, with(builderEnv(protocol.ImageBuilderRootless), key, "c3BlYw=="), "1001")
	op := o(b, releaseMounts().WithWorkKey(releaseKey), nil, nil)
	op.BuilderRegistries = registries
	c := cs(t, Release, op)
	eq(t, encoded, c.Env[key])
	op.BuilderRegistries = ""
	if _, ok := cs(t, Release, op).Env[key]; ok {
		t.Fatal("no tables, nothing: not even the spec's own")
	}
	op = o(specU(relImage, env(), "1001"), releaseMounts().WithWorkKey(releaseKey), nil, nil)
	op.BuilderRegistries = registries
	if _, ok := cs(t, Release, op).Env[key]; ok {
		t.Fatal("a plain request lease builds on the shared builder")
	}
}

func TestAnImageBuilderNeedsANumericUIDThatIsNotZero(t *testing.T) {
	for _, user := range []string{"build", "root", "0", "1001:1001"} {
		if !refused(Release, entry(protocol.SlotRelease, specU(relImage, builderEnv(protocol.ImageBuilderRootless), user), ptr(releaseKey))) {
			t.Fatal(user)
		}
	}
	if !strings.Contains(refusal(Release, entry(protocol.SlotRelease, specU(relImage, builderEnv(protocol.ImageBuilderRootless), "build"), ptr(releaseKey)), images), "numeric uid") {
		t.Fatal("named")
	}
}

func TestAnImageBuilderOfAnotherKindIsRefused(t *testing.T) {
	if !strings.Contains(refusal(Release, entry(protocol.SlotRelease, specU(relImage, builderEnv("privileged"), "1001"), ptr(releaseKey)), images), "takes only rootless-buildkit") {
		t.Fatal("kind")
	}
}

func TestThePreparerAndEveryOtherTypeAreRefusedAnImageBuilder(t *testing.T) {
	ps := protocol.LeaseSpec{Image: relImage, Env: builderEnv(protocol.ImageBuilderRootless), User: ptr("1001"), Limits: memOnly("4g")}
	if !strings.Contains(refusal(Preparer, preparerEntry(ps), images), "release preparer's") {
		t.Fatal(refusal(Preparer, preparerEntry(ps), images))
	}
	for _, typ := range allTypes {
		if typ == protocol.SlotRelease {
			continue
		}
		s := protocol.LeaseSpec{Image: imageOf(typ), Env: with(envOf(typ), protocol.EnvReleaseImageBuilder, protocol.ImageBuilderRootless), User: ptr("1001"), Limits: memOnly("4g")}
		e := entry(typ, s, keyOf(typ))
		p := For(e)
		if !strings.Contains(refusal(p, e, images), "RELEASE request lease's alone") || p.ImageBuilder(&s) {
			t.Fatal(typ, refusal(p, e, images))
		}
	}
}

// --- the request's git store read-only (qits-3510) ---

func gitReadOnly(e map[string]string) protocol.LeaseSpec {
	mp := protocol.MountGitReadOnly
	return protocol.LeaseSpec{Image: relImage, Env: e, User: ptr("1001"), Limits: memOnly("4g"), MountPolicy: &mp}
}

func TestARequestLeaseWithGitReadOnlyKeepsItsWorkVolumeAndSeesItsGitStoreReadOnlyOverIt(t *testing.T) {
	e := entry(protocol.SlotRelease, gitReadOnly(map[string]string{}), ptr(releaseKey))
	if For(e) != Release || refused(Release, e) || !Release.GitReadOnly(e) ||
		Release.GitReadOnly(entry(protocol.SlotRelease, specU(relImage, nil, "1001"), ptr(releaseKey))) {
		t.Fatal("git read-only")
	}
	c := cs(t, Release, o(*e.Spec, releaseMounts().WithWorkKey(releaseKey), nil, nil))
	eq(t, []docker.VolumeMount{{VolumeName: relVolume, ContainerPath: "/workspace"}, {VolumeName: relVolume, ContainerPath: "/work/" + releaseKey}}, c.VolumeMounts)
	eq(t, cs(t, Release, o(specU(relImage, nil, "1001"), releaseMounts().WithWorkKey(releaseKey), nil, nil)).VolumeMounts, c.VolumeMounts)
	git := "qits-system-runner-work-rel-qrels-rr-1-git-1a2b3c4d"
	views, err := GitViews(git, releaseKey)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, []docker.VolumeView{docker.VolumeViewReadOnly(git, "", "/workspace/git"), docker.VolumeViewReadOnly(git, "", "/work/"+releaseKey+"/git")}, views)
	eq(t, "type=volume,source="+git+",target=/workspace/git,readonly", views[0].Spelling())
	for _, bad := range []string{"rel-../x", "ws-1"} {
		if _, err := GitViews(git, bad); err == nil {
			t.Fatal(bad)
		}
	}
}

func TestThePreparerIsRefusedGitReadOnlyItWritesTheStore(t *testing.T) {
	why := refusal(Preparer, preparerEntry(gitReadOnly(env())), images)
	if !strings.Contains(why, "preparer") || !strings.Contains(why, "GIT_READ_ONLY") || Preparer.GitReadOnly(preparerEntry(gitReadOnly(env()))) {
		t.Fatal(why)
	}
}

func TestEveryTypeButReleaseIsRefusedGitReadOnly(t *testing.T) {
	for _, typ := range allTypes {
		if typ == protocol.SlotRelease {
			continue
		}
		s := gitReadOnly(envOf(typ))
		s.Image = imageOf(typ)
		e := entry(typ, s, keyOf(typ))
		p := For(e)
		if !strings.Contains(refusal(p, e, images), "RELEASE request lease's alone") || p.GitReadOnly(e) {
			t.Fatal(typ, refusal(p, e, images))
		}
	}
}

// --- kvm (qits-4172) ---

var kvm = &KVMDevice{Path: "/dev/kvm", GID: 994}

func withKVM(t *testing.T, p *Policy, s protocol.LeaseSpec, k *KVMDevice) (docker.ContainerSpec, error) {
	m := allMounts
	if p == Release {
		m = releaseMounts().WithWorkKey(releaseKey)
	}
	op := o(s, m, nil, map[string]string{})
	op.KVM = k
	return p.ContainerSpec(op)
}

func TestALeaseThatRequiresKVMGetsTheDeviceAndItsHostGroupAndNothingElse(t *testing.T) {
	for _, p := range []*Policy{Workspace, Release} {
		image := wsImage
		if p == Release {
			image = relImage
		}
		plain := specU(image, envOf(p.Type), "1001")
		without, _ := withKVM(t, p, plain, kvm)
		req := plain
		req.Requires = []string{"kvm"}
		w, err := withKVM(t, p, req, kvm)
		if err != nil {
			t.Fatal(err)
		}
		eq(t, []string{"/dev/kvm"}, w.Devices)
		eq(t, []string{"994"}, w.GroupAdd)
		w.Devices, w.GroupAdd = nil, nil
		eq(t, without, w, "every other part is the type's as it was")
	}
}

func TestALeaseThatRequiresNothingGetsNoDeviceOnANodeWithKVMAndIsTheSpecItWasBefore(t *testing.T) {
	plain := specU(wsImage, env(), "1001")
	on, _ := withKVM(t, Workspace, plain, kvm)
	if len(on.Devices)+len(on.GroupAdd) != 0 {
		t.Fatal(on)
	}
	eq(t, cs(t, Workspace, o(plain, allMounts, nil, nil)), on)
}

func TestALeaseThatRequiresKVMOnANodeWithoutItIsRefused(t *testing.T) {
	s := specU(wsImage, env(), "1001")
	s.Requires = []string{"kvm"}
	if _, err := withKVM(t, Workspace, s, nil); err == nil || !strings.Contains(err.Error(), "requires kvm") {
		t.Fatal(err)
	}
}

func TestACapabilityThisRunnerDoesNotKnowIsRefusedNeverIgnored(t *testing.T) {
	s := specU(wsImage, env(), "1001")
	s.Requires = []string{"gpu"}
	_, err := withKVM(t, Workspace, s, kvm)
	if !errors.Is(err, ErrUnknownCapability) || !strings.Contains(err.Error(), "gpu") {
		t.Fatal(err)
	}
}

// --- IMAGE_BUILD (qits-3379) ---

func TestImageBuildRunsFixedWrapperWithBuildPlaneAndNodeMirrorArgs(t *testing.T) {
	p := Of(protocol.SlotImageBuild)
	if !p.BuildNetwork || !p.InjectsBuildkitHost || !p.WorkVolume || !p.CapDropAll || !p.NoNewPrivileges || p.Step {
		t.Fatalf("%+v", p)
	}
	b := &protocol.ImageBuild{Worktree: ptr("worktrees/fold"), Context: ptr("."), DockerfileDir: ptr("docker"), Dockerfile: ptr("Dockerfile"),
		Target: ptr("sbom"), OutputDir: ptr(".sbom"), BuildArgs: map[string]string{"QITS_DOMAIN": "example.eu"}}
	s := specU(relImage, map[string]string{}, "build")
	valid := protocol.LeaseEntry{LeaseID: "l1", SlotType: protocol.SlotImageBuild, Desired: protocol.DesiredRunning, Spec: &s, SpecHash: ptr("h1"), WorkVolume: ptr(releaseKey), ImageBuild: b}
	if why, r := p.Refusal(valid, images); r {
		t.Fatal(why)
	}
	noBuild := valid
	noBuild.ImageBuild = nil
	if !strings.Contains(refusal(p, noBuild, images), "imageBuild") {
		t.Fatal("no build")
	}
	ss := specU(relImage, stepEnv(), "build")
	withStep := valid
	withStep.Spec = &ss
	if !strings.Contains(refusal(p, withStep, images), protocol.EnvReleaseStep) {
		t.Fatal("step")
	}
	op := o(s, allMounts.WithWorkKey(releaseKey), build, map[string]string{
		"GOPROXY": "http://172.18.0.1:47380/artifacts/registry/artifacts/go/go", "QITS_NPM_PROXY_URL": "http://172.18.0.1:47380/artifacts/mirror/npm/npmjs/"})
	op.ImageBuild = b
	c := cs(t, p, op)
	eq(t, build.BuildkitHost, c.Env[BuildkitHost])
	eq(t, []string{"/bin/sh"}, c.Entrypoint)
	script := c.Args[1]
	for _, want := range []string{"buildctl build --frontend dockerfile.v0", "build-arg:GOPROXY=http://172.18.0.1:47380/artifacts/registry/artifacts/go/go",
		"build-arg:QITS_NPM_PROXY_URL=http://172.18.0.1:47380/artifacts/mirror/npm/npmjs/", "build-arg:QITS_NPM_REPLACE_REGISTRY_HOST=always",
		"build-arg:QITS_DOMAIN=example.eu", "--opt target='sbom'", "--output 'type=local,dest=.sbom'"} {
		if !strings.Contains(script, want) {
			t.Fatal(want)
		}
	}
	if strings.Contains(script, "--secret") {
		t.Fatal("secret")
	}
	eq(t, []docker.VolumeMount{{VolumeName: allMounts.WorkVolume, ContainerPath: "/workspace"}, {VolumeName: allMounts.WorkVolume, ContainerPath: "/work/" + releaseKey}}, c.VolumeMounts)
	nets, _ := p.Networks(build, leases)
	eq(t, []string{leases, build.Network}, nets)
}

func pushBuild(tags []string, cacheFrom *string, inline bool, args map[string]string) protocol.ImageBuild {
	return protocol.ImageBuild{Worktree: ptr("worktrees/fold"), Context: ptr("."), DockerfileDir: ptr("docker"), Dockerfile: ptr("Dockerfile"),
		Image: ptr("r.example.eu/qits/x:1"), Push: true, BuildArgs: args, Tags: tags, CacheFrom: cacheFrom, CacheInline: inline}
}

func TestImageBuildWrapperPushWithoutTagsOrCacheIsUnchanged(t *testing.T) {
	s := ImageBuildWrapper(pushBuild(nil, nil, false, nil), nil, false)
	if !strings.Contains(s, " --output 'type=image,name=r.example.eu/qits/x:1,push=true' --metadata-file") ||
		strings.Contains(s, "--import-cache") || strings.Contains(s, "--export-cache") {
		t.Fatal(s)
	}
}

func TestImageBuildWrapperQuotesNameListWhenTagged(t *testing.T) {
	s := ImageBuildWrapper(pushBuild([]string{"r.example.eu/qits/x:latest"}, nil, false, nil), nil, false)
	if !strings.Contains(s, " --output 'type=image,\"name=r.example.eu/qits/x:1,r.example.eu/qits/x:latest\",push=true' --metadata-file") {
		t.Fatal(s)
	}
}

func TestImageBuildWrapperEmitsCacheImportAndInlineExportBeforeMetadata(t *testing.T) {
	s := ImageBuildWrapper(pushBuild(nil, ptr("r.example.eu/qits/x:latest"), true, nil), nil, false)
	if !strings.Contains(s, " --import-cache 'type=registry,ref=r.example.eu/qits/x:latest' --export-cache 'type=inline' --metadata-file") {
		t.Fatal(s)
	}
}

func TestImageBuildPassesTheNodeGoogleMavenURLAsABuildArg(t *testing.T) {
	g := "http://172.18.0.1:47380/artifacts/mirror/mirror/maven/google"
	if !strings.Contains(ImageBuildWrapper(pushBuild(nil, nil, false, nil), map[string]string{"QITS_MAVEN_GOOGLE_URL": g}, false), "build-arg:QITS_MAVEN_GOOGLE_URL="+g) {
		t.Fatal("google")
	}
}

func TestExplicitEmptyBuildArgSuppressesNodeArtifactInjection(t *testing.T) {
	s := ImageBuildWrapper(pushBuild(nil, nil, false, map[string]string{"QITS_MAVEN_CENTRAL_URL": ""}), map[string]string{"QITS_MAVEN_CENTRAL_URL": "http://node/central"}, false)
	if strings.Contains(s, "http://node/central") || strings.Count(s, "build-arg:QITS_MAVEN_CENTRAL_URL=") != 1 || !strings.Contains(s, "'build-arg:QITS_MAVEN_CENTRAL_URL='") {
		t.Fatal(s)
	}
}

func TestRootAndShellQuote(t *testing.T) {
	if !Root(" 0 ") || !Root("Root:1") || Root("1000") || Root("10") {
		t.Fatal("root")
	}
	eq(t, `'a'\''b'`, shellQuote("a'b"))
}

// --- lease and target id (qits-5338) ---

func TestAReleaseLeaseAndThePreparerGetTheirLeaseAndTargetIdOthersNeither(t *testing.T) {
	rel := o(specU(relImage, stepEnv(), "1001"), releaseMounts().WithWorkKey(releaseKey), nil, nil)
	rel.LeaseID, rel.TargetID = "l1", "target-7"
	c := cs(t, Release, rel)
	eq(t, "l1", c.Env["QITS_LEASE_ID"])
	eq(t, "target-7", c.Env["QITS_TARGET_ID"])

	prep := o(specU(relImage, env(), "1001"), releaseMounts(), nil, nil)
	prep.LeaseID, prep.TargetID = "p1", "target-7"
	c = cs(t, Preparer, prep)
	eq(t, "p1", c.Env["QITS_LEASE_ID"])
	eq(t, "target-7", c.Env["QITS_TARGET_ID"])

	ws := o(specU(wsImage, env(), "1000"), allMounts, nil, nil)
	ws.LeaseID, ws.TargetID = "w1", "target-7"
	ib := o(specU(relImage, map[string]string{}, "1001"), allMounts, build, nil)
	ib.ImageBuild = &protocol.ImageBuild{}
	ib.LeaseID, ib.TargetID = "i1", "target-7"
	for p, op := range map[*Policy]Options{Workspace: ws, ImageBuild: ib} {
		c := cs(t, p, op)
		for _, k := range []string{"QITS_LEASE_ID", "QITS_TARGET_ID"} {
			if _, ok := c.Env[k]; ok {
				t.Fatal(p, k)
			}
		}
	}
}

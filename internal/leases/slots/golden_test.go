package slots

import (
	"os"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"
)

// Java: SlotPolicyGoldenTest. The docker create argv of every WORKSPACE and
// DESK lease shape, and of RELEASE per spec environment and node mirror state,
// compared byte for byte with the Java runner's recordings (testdata, copied
// from system-runner/src/test/resources/golden). Record again with
// QITS_GOLDEN_RECORD=1 and review the diff.

var goldenMounts = Mounts{WorkVolume: "qits-system-runner-work-x-1a2b3c4d", Credential: "qits_shared_dot_claude",
	M2: "qits_shared_m2", PNPM: "qits_shared_pnpm", NodeGit: nodeGitName}

type named struct {
	name string
	env  map[string]string
}

func plainEnv() map[string]string { return map[string]string{"QITS_TOKEN": "qits_tok_X", "TZ": "UTC"} }

func platformEnv() map[string]string {
	return with(plainEnv(),
		"QITS_MAVEN_REPOSITORY_URL", "https://registry.qits.example.eu/artifacts/maven/maven",
		"QITS_MAVEN_CENTRAL_URL", "https://registry.qits.example.eu/artifacts/maven/central",
		"QITS_NPM_REGISTRY_URL", "https://registry.qits.example.eu/artifacts/npm/npm/",
		"QITS_NPM_PROXY_URL", "https://registry.qits.example.eu/artifacts/npm/npmjs/",
		"GOPROXY", "https://registry.qits.example.eu/artifacts/go/go,https://registry.qits.example.eu/artifacts/go/golang,off",
		"GONOSUMDB", "qits.example.eu")
}

func block(t *testing.T, out *strings.Builder, head string, p *Policy, s protocol.LeaseSpec, b *Build, values map[string]string) {
	t.Helper()
	c := cs(t, p, Options{Name: leaseName, Spec: s, Mounts: goldenMounts, Build: b, LeaseNetwork: leases, NodeArtifacts: values})
	argv, err := docker.Argv{Binary: "docker"}.Create(ns, leaseName, c, map[string]string{ns.Prefix() + "spec-hash": "h1"}, p.Lifecycle(), docker.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	out.WriteString("# " + head + "\n")
	for _, a := range argv {
		out.WriteString(a + "\n")
	}
	nets, err := p.Networks(b, leases)
	if err != nil {
		t.Fatal(err)
	}
	out.WriteString("# networks [" + strings.Join(nets, ", ") + "]\n\n")
}

func compare(t *testing.T, file, rendered string) {
	t.Helper()
	path := "testdata/" + file
	if os.Getenv("QITS_GOLDEN_RECORD") != "" {
		if err := os.WriteFile(path, []byte(rendered), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != rendered {
		wl, gl := strings.Split(string(want), "\n"), strings.Split(rendered, "\n")
		for i := range min(len(wl), len(gl)) {
			if wl[i] != gl[i] {
				t.Fatalf("%s differs at line %d: want %q got %q", file, i+1, wl[i], gl[i])
			}
		}
		t.Fatalf("%s differs in length: want %d lines got %d", file, len(wl), len(gl))
	}
}

func TestTheAgentTypesCreateExactlyTheRecordedArgv(t *testing.T) {
	forged := with(platformEnv(), "QITS_NODE_GOPROXY", "http://10.0.0.9:47380/artifacts/registry/evil,off")
	envs := []named{{"plain", plainEnv()}, {"platform-addresses", platformEnv()}, {"forged-node-goproxy", forged}}
	mirrors := []named{{"mirror-off", map[string]string{}}, {"mirror-on", nodeArtifacts("172.30.0.1")}}
	var out strings.Builder
	for _, typ := range []protocol.SlotType{protocol.SlotWorkspace, protocol.SlotDesk} {
		p := Of(typ)
		for _, e := range envs {
			for _, m := range mirrors {
				s := protocol.LeaseSpec{Image: registry + strings.ToLower(string(typ)) + ":1", Env: e.env, User: ptr("1001"), Limits: limits()}
				block(t, &out, string(typ)+" "+e.name+" "+m.name, p, s, build, m.env)
			}
		}
	}
	compare(t, "slot-policy-create-argv.txt", out.String())
}

// qits-4739: a lease that names its project has the session volume's paths
// mounted writable below /claude-home, and is otherwise the lease it was.
func TestAnAgentLeaseWithAProjectCreatesExactlyTheRecordedArgv(t *testing.T) {
	var out strings.Builder
	for _, typ := range []protocol.SlotType{protocol.SlotWorkspace, protocol.SlotDesk} {
		p := Of(typ)
		s := protocol.LeaseSpec{Image: registry + strings.ToLower(string(typ)) + ":1", Env: plainEnv(), User: ptr("1000"),
			Limits: limits(), Project: ptr(project)}
		c := cs(t, p, Options{Name: leaseName, Spec: s, Mounts: goldenMounts, LeaseNetwork: leases})
		argv, err := docker.Argv{Binary: "docker"}.Create(ns, leaseName, c, map[string]string{ns.Prefix() + "spec-hash": "h1"},
			p.Lifecycle(), docker.CreateOptions{Views: SessionViews("qits-system-runner-sessions-" + project + "-1a2b3c4d")})
		if err != nil {
			t.Fatal(err)
		}
		out.WriteString("# " + string(typ) + " with a project\n" + strings.Join(argv, "\n") + "\n\n")
	}
	compare(t, "slot-policy-project-create-argv.txt", out.String())
}

func TestAProjectIsAnAgentLeasesAlone(t *testing.T) {
	for _, typ := range []protocol.SlotType{protocol.SlotWorkspace, protocol.SlotDesk, protocol.SlotRelease} {
		s := specU(imageOf(typ), envOf(typ), "1001")
		s.Project = ptr(project)
		why := refusal(Of(typ), entry(typ, s, keyOf(typ)), images)
		if typ == protocol.SlotRelease {
			eq(t, "project "+project+" is a WORKSPACE or DESK lease's alone, not a RELEASE lease's", why)
			continue
		}
		eq(t, "", why)
		for _, bad := range []string{"", "-a", "a/b", "a:b", "..", strings.Repeat("a", 65)} {
			s.Project = &bad
			if !refused(Of(typ), entry(typ, s, keyOf(typ))) {
				t.Fatalf("%q is no project", bad)
			}
		}
	}
}

func TestReleaseCreatesExactlyTheRecordedArgv(t *testing.T) {
	artifacts := nodeArtifacts("172.30.0.1")
	git := map[string]string{"QITS_NODE_GIT_URL": "http://172.30.0.1:47380/git/"}
	both := with(artifacts, "QITS_NODE_GIT_URL", "http://172.30.0.1:47380/git/")
	platform := with(platformEnv(), "QITS_RELEASE_STEP", "echo step")
	forged := with(platform, "QITS_NODE_GOPROXY", "http://10.0.0.9:47380/artifacts/registry/evil,off",
		"QITS_NODE_GIT_URL", "http://10.0.0.9:47380/git/")
	envs := []named{{"plain", with(plainEnv(), "QITS_RELEASE_STEP", "echo step")}, {"platform-addresses", platform}, {"forged-node-values", forged}}
	mirrors := []named{{"mirror-off", map[string]string{}}, {"mirror-artifacts", artifacts}, {"mirror-git", git}, {"mirror-artifacts-and-git", both}}
	var out strings.Builder
	for _, e := range envs {
		for _, m := range mirrors {
			s := protocol.LeaseSpec{Image: registry + "build-images/ci-slot:1", Env: e.env, User: ptr("1001"), Limits: limits()}
			block(t, &out, "RELEASE "+e.name+" "+m.name, Release, s, nil, m.env)
		}
	}
	compare(t, "slot-policy-release-create-argv.txt", out.String())
}

// Java: LeaseLauncherCreateArgvTest (qits-2270): the create argv is the
// driver's run argv with create for run -d.
func TestTheCreateArgvIsTheDriversRunArgvWithCreateForRunMinusDetach(t *testing.T) {
	c := docker.ContainerSpec{Image: "registry.example/ci-slot:1", Network: "bridge", DNS: []string{"100.96.0.1", "10.255.255.254"},
		Init: true, Env: map[string]string{"TZ": "UTC"}}
	labels := map[string]string{ns.Prefix() + "spec-hash": "h1"}
	name := "qits-system-runner-lease-l1-r1"
	a := docker.Argv{Binary: "docker"}
	create, err := a.Create(ns, name, c, labels, docker.ExplicitLifetime(), docker.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	run, err := a.Run(ns, name, c, labels, docker.ExplicitLifetime(), docker.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, []string{"docker", "run", "-d"}, run[:3])
	eq(t, append([]string{"docker", "create"}, run[3:]...), create)
	eq(t, []string{"docker", "create", "--init", "--name", name}, create[:5])
}

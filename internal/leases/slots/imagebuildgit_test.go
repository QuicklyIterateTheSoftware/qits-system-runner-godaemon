package slots

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"
)

// Java: ImageBuildFromGitTest (qits-3952), the policy's part: an IMAGE_BUILD
// entry naming a repository runs under ImageBuildGit, with no work volume and
// a wrapper that fetches the commit and builds from it.

const (
	gitImage = registry + "build-images/ci-slot:2026.1215.1"
	gitSHA1  = "0123456789abcdef0123456789abcdef01234567"
	gitURL1  = "https://githost.qits.example.eu/git/qits/qits-x-service"
)

var repo = &protocol.LeaseRepository{ProjectID: "11111111-2222-3333-4444-555555555555", Name: "qits-x-service"}

func gitPush(worktree *string) *protocol.ImageBuild {
	return &protocol.ImageBuild{Worktree: worktree, Context: ptr("."), DockerfileDir: ptr("docker"), Dockerfile: ptr("Dockerfile"),
		Image: ptr("registry.qits.example.eu/qits/x:2026.1215.1"), Push: true, BuildArgs: map[string]string{"QITS_DOMAIN": "example.eu"},
		CacheFrom: ptr("registry.qits.example.eu/qits/x:2026.1214.1"), CacheInline: true}
}

func gitEnv() map[string]string {
	return map[string]string{protocol.EnvImageBuildRegistryAuth: "{}", protocol.EnvImageBuildGitURL: gitURL1,
		protocol.EnvImageBuildGitSHA: gitSHA1, protocol.EnvImageBuildGitToken: "tok"}
}

func gitEntry(e map[string]string, workKey *string, r *protocol.LeaseRepository, b *protocol.ImageBuild) protocol.LeaseEntry {
	s := protocol.LeaseSpec{Image: gitImage, Env: e, User: ptr("1001"), Limits: memOnly("6000m")}
	return protocol.LeaseEntry{LeaseID: "l1", SlotType: protocol.SlotImageBuild, Desired: protocol.DesiredRunning, Spec: &s,
		SpecHash: ptr("h1"), WorkVolume: workKey, Repository: r, ImageBuild: b}
}

func TestAnImageBuildThatNamesARepositoryBuildsFromGitWithNoWorkVolume(t *testing.T) {
	e := gitEntry(gitEnv(), nil, repo, gitPush(nil))
	p := For(e)
	if p != ImageBuildGit || p.Type != protocol.SlotImageBuild || p.WorkVolume || p.WorkKeyPrefix != "" || !p.BuildNetwork ||
		!p.InjectsBuildkitHost || !p.CapDropAll || !p.NoNewPrivileges || p.Step || !GitImageBuild(e) {
		t.Fatalf("%+v", p)
	}
	if why, r := p.Refusal(e, images); r {
		t.Fatal(why)
	}
	op := Options{Name: leaseName, Spec: *e.Spec, Build: &Build{Network: "qits-system-runner-build-1a2b3c4d", BuildkitHost: "tcp://buildkitd:1234"},
		LeaseNetwork: leases, ImageBuild: e.ImageBuild}
	c := cs(t, p, op)
	eq(t, []docker.VolumeMount(nil), c.VolumeMounts, "nothing of the node: no volume")
	s := c.Args[1]
	if !strings.Contains(s, "fetch --quiet --depth 1") || strings.Contains(s, "cd '/workspace") ||
		!strings.Contains(s, "--import-cache 'type=registry,ref=registry.qits.example.eu/qits/x:2026.1214.1'") {
		t.Fatal(s)
	}
}

func TestAnImageBuildThatNamesAWorktreeStillBuildsFromItsWorkVolume(t *testing.T) {
	e := gitEntry(map[string]string{}, ptr("rel-qrels-rr-1"), nil, gitPush(ptr("rel/2026.1215.1")))
	p := For(e)
	if p != ImageBuild || !p.WorkVolume {
		t.Fatal(p)
	}
	if why, r := p.Refusal(e, images); r {
		t.Fatal(why)
	}
	op := Options{Name: leaseName, Spec: *e.Spec, Mounts: Mounts{WorkVolume: relVolume}.WithWorkKey("rel-qrels-rr-1"),
		Build: &Build{Network: "n", BuildkitHost: "tcp://buildkitd:1234"}, LeaseNetwork: leases, ImageBuild: e.ImageBuild}
	c := cs(t, p, op)
	if c.VolumeMounts[0] != (docker.VolumeMount{VolumeName: relVolume, ContainerPath: "/workspace"}) {
		t.Fatal(c.VolumeMounts)
	}
	if s := c.Args[1]; !strings.Contains(s, "cd '/workspace/rel/2026.1215.1' || exit 1") || strings.Contains(s, "git") {
		t.Fatal(s)
	}
}

func TestAGitImageBuildWithoutItsAddressCommitOrTokenOrWithAVolumePathIsRefused(t *testing.T) {
	noToken := gitEnv()
	delete(noToken, protocol.EnvImageBuildGitToken)
	export := &protocol.ImageBuild{Context: ptr("."), DockerfileDir: ptr("docker"), Dockerfile: ptr("Dockerfile"), Target: ptr("sbom"), OutputDir: ptr("out")}
	for why, e := range map[string]protocol.LeaseEntry{
		"commit id":         gitEntry(with(gitEnv(), protocol.EnvImageBuildGitSHA, "main"), nil, repo, gitPush(nil)),
		"https address":     gitEntry(with(gitEnv(), protocol.EnvImageBuildGitURL, "http://githost/git/a/b"), nil, repo, gitPush(nil)),
		"an https address":  gitEntry(with(gitEnv(), protocol.EnvImageBuildGitURL, "https://githost/git/../b"), nil, repo, gitPush(nil)),
		"token":             gitEntry(noToken, nil, repo, gitPush(nil)),
		"names no worktree": gitEntry(gitEnv(), nil, repo, gitPush(ptr("rel/1"))),
		"exports nothing":   gitEntry(gitEnv(), nil, repo, export),
	} {
		if got := refusal(For(e), e, images); !strings.Contains(got, why) {
			t.Fatal(why, got)
		}
	}
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", args, out)
	}
	return string(out)
}

func TestTheWrapperBuildsTheCommitItIsGivenAndNotTheBranchTip(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	tmp := t.TempDir()
	origin := filepath.Join(tmp, "origin")
	os.MkdirAll(filepath.Join(origin, "docker"), 0o755)
	gitRun(t, tmp, "git", "init", "-q", "-b", "main", origin)
	gitRun(t, tmp, "git", "-C", origin, "config", "uploadpack.allowAnySHA1InWant", "true")
	os.WriteFile(filepath.Join(origin, "docker/Dockerfile"), []byte("FROM scratch\nCOPY . .\n"), 0o644)
	os.WriteFile(filepath.Join(origin, "app.txt"), []byte("first\n"), 0o644)
	gitRun(t, tmp, "git", "-C", origin, "add", "-A")
	gitRun(t, tmp, "git", "-C", origin, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "one")
	first := strings.TrimSpace(gitRun(t, tmp, "git", "-C", origin, "rev-parse", "HEAD"))
	os.WriteFile(filepath.Join(origin, "app.txt"), []byte("second\n"), 0o644)
	gitRun(t, tmp, "git", "-C", origin, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qam", "two")

	bin := filepath.Join(tmp, "bin")
	os.MkdirAll(bin, 0o755)
	seen := filepath.Join(tmp, "seen")
	os.WriteFile(filepath.Join(bin, "buildctl"), []byte("#!/bin/sh\n"+
		"{ pwd; cat app.txt; ls -A; echo \"token=${"+protocol.EnvImageBuildGitToken+":-unset}\"; for a in \"$@\"; do echo \"arg=$a\"; done; } > '"+seen+"'\n"+
		"while [ $# -gt 0 ]; do [ \"$1\" = --metadata-file ] && printf '{\"containerimage.digest\": \"sha256:feed\"}' > \"$2\"; shift; done\n"), 0o755)

	cmd := exec.Command("/bin/sh", "-c", ImageBuildWrapper(*gitPush(nil), nil, true))
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	for k, v := range with(gitEnv(), protocol.EnvImageBuildGitSHA, first) {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=url.file://"+origin+".insteadOf", "GIT_CONFIG_VALUE_0="+gitURL1)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if !strings.Contains(string(out), "QITS_IMAGE_DIGEST=sha256:feed") {
		t.Fatal(string(out))
	}
	b, _ := os.ReadFile(seen)
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	has := func(l string) bool {
		for _, x := range lines {
			if x == l {
				return true
			}
		}
		return false
	}
	if !strings.HasPrefix(lines[0], "/tmp/qits-build-src.") || lines[1] != "first" || has(".git") || !has("token=unset") ||
		!has("arg=context=.") || !has("arg=dockerfile=docker") ||
		!has("arg=type=image,name=registry.qits.example.eu/qits/x:2026.1215.1,push=true") ||
		!has("arg=type=registry,ref=registry.qits.example.eu/qits/x:2026.1214.1") {
		t.Fatal(lines)
	}
	if _, err := os.Stat(lines[0]); err == nil {
		t.Fatal("the checkout is removed after the build")
	}
}

func TestTheWrapperRefusesACommitThatIsNotAnID(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", ImageBuildWrapper(*gitPush(nil), nil, true))
	cmd.Env = os.Environ()
	for k, v := range with(gitEnv(), protocol.EnvImageBuildGitSHA, "main") {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, _ := cmd.CombinedOutput()
	if cmd.ProcessState.ExitCode() != 2 || !strings.Contains(string(out), "names no commit id") {
		t.Fatal(cmd.ProcessState.ExitCode(), string(out))
	}
}

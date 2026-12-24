package edge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// NodeTunnelUpdateTest: the derived URL, the helper's argv, one round against
// a scripted node and server, leaving (qits-4390), and the helper's script
// itself against a directory standing in for the host.

var (
	oldBinary = []byte("old binary\n")
	newBinary = []byte("good binary\n")
	oldSha    = Sha256(oldBinary)
	newSha    = Sha256(newBinary)
)

func TestTheNetworkAccessBaseIsTheServerUrlsSibling(t *testing.T) {
	eq(t, "https://network-access.qits.example.eu/network-access", NetworkAccessURL("https://system.qits.example.eu"))
	eq(t, "https://network-access.qits.example.eu:8443/network-access", NetworkAccessURL("https://System.qits.example.eu:8443/"))
	for _, refused := range []string{"http://system.qits.example.eu", "https://qits.example.eu", "https://system.example.eu",
		"https://ci.qits.example.eu", "https://system.1.2.3", "https://127.0.0.1:8080", "http://localhost:8080", ""} {
		eq(t, "", NetworkAccessURL(refused), refused)
	}
	eq(t, "https://egress.qits.example.eu/egress", ApplicationURL("https://system.qits.example.eu", "egress"))
}

func TestTheHelperIsOneFixedPrivilegedShape(t *testing.T) {
	argv, err := TunnelHelperArgv(docker.Argv{Binary: "docker"}, "28272007-0418-45c1-97f3-6505a89c6502",
		"registry.qits.example.eu/qits/qits-system-runner:2026.1119.1", "install", newSha)
	eq(t, nil, err)
	eq(t, []string{"docker", "run", "--rm", "--name", "qits-system-runner-node-tunnel-28272007",
		"--label", identity.OwnerLabel() + "=28272007-0418-45c1-97f3-6505a89c6502",
		"--privileged", "--pid=host", "--network", "none",
		"-v", "qits-system-runner-state-28272007:/state:ro",
		"--entrypoint", "/bin/sh", "registry.qits.example.eu/qits/qits-system-runner:2026.1119.1",
		"-c", TunnelScript, "sh", "install", newSha}, argv)
}

type updateFixture struct {
	t         *testing.T
	dir       string
	installs  []string
	asked     [][]string
	digest    string
	digestOK  bool
	installEx int
	leaves    int
	leaveEx   int
	shared    bool
	known     bool
	answer    Answer
	stdout    string // of an install
	stderr    string
}

func newUpdateFixture(t *testing.T, digest string, digestOK bool, installExit int, answer Answer) *updateFixture {
	return &updateFixture{t: t, dir: t.TempDir(), digest: digest, digestOK: digestOK, installEx: installExit,
		answer: answer, known: true}
}

func (f *updateFixture) Digest(context.Context) (string, bool) { return f.digest, f.digestOK }
func (f *updateFixture) Install(_ context.Context, sha string) runner.DockerResult {
	f.installs = append(f.installs, sha)
	check(f.t, exists(filepath.Join(f.dir, StagedTunnelBinary)), "staged before")
	return runner.DockerResult{ExitCode: f.installEx, Stdout: f.stdout, Stderr: f.stderr}
}
func (f *updateFixture) Leave(context.Context) runner.DockerResult {
	f.leaves++
	return runner.DockerResult{ExitCode: f.leaveEx, Stdout: "left"}
}
func (f *updateFixture) SharedWithAnotherRunner(context.Context) (bool, bool) {
	return f.shared, f.known
}

func (f *updateFixture) update() *TunnelUpdate {
	u := NewTunnelUpdate(accessURL, f.dir, f, func(_ context.Context, url, bearer string, known []string) (Answer, error) {
		eq(f.t, accessURL+"/api/nodes/qits-node-tunnel", url)
		eq(f.t, "the-bearer", bearer)
		f.asked = append(f.asked, append([]string(nil), known...))
		return f.answer, nil
	}, func(context.Context) (string, error) { return "the-bearer", nil }, nil)
	f.t.Cleanup(u.Close)
	return u
}

func served(body []byte) Answer {
	return Answer{Status: 200, Body: body, ETag: `"` + Sha256(body) + `"`, Version: "2026.1119.150507"}
}

var notModified = Answer{Status: 304}

// qits-4383: a helper that may be between the swap and its check is never cut off.
func TestOnlyAHelperThatCannotBeSwappingIsALeftover(t *testing.T) {
	for _, gone := range []string{`created|["-c","x","sh","install","ab"]`, "exited|[\"-c\",\"x\",\"sh\",\"tunnel-restore\"]\n",
		"running|[\"-c\",\"x\",\"sh\",\"digest\"]\n", `running|["-c","x","sh","tunnel-read"]`} {
		check(t, Leftover(gone), gone)
	}
	for _, atWork := range []string{`running|["-c","digest","sh","install","ab"]`, `running|["-c","x","sh","tunnel-install","ab"]`,
		`running|["-c","x","sh","tunnel-restore"]`, `removing|["-c","x","sh","digest"]`, "running", ""} {
		check(t, !Leftover(atWork), atWork)
	}
}

func TestALeftoverUnderTheHelpersNameIsRemovedAndTheHelperRunsAgain(t *testing.T) {
	fake := newScripted()
	d := fake.docker(10 * time.Second)
	name := identity.MustNodeName("r1", TunnelPurpose)
	fake.prefix("docker run --rm", failed(125, `Conflict. The container name "/`+name+`" is already in use by container "c1".`))
	fake.prefix("docker inspect", ok("h1|running|[\"sh\",\"install\",\"ab\"]\n"))
	tunnelHelp(bg, d, "r1", "img", "tunnel-restore", "", nil)
	eq(t, 0, len(fake.callsWith("docker rm")), fake.recorded())
	eq(t, 1, len(fake.callsWith("docker run")))

	fake.prefix("docker inspect", ok("h1|created|[\"sh\",\"install\",\"ab\"]\n"))
	tunnelHelp(bg, d, "r1", "img", "tunnel-restore", "", nil)
	eq(t, [][]string{{"docker", "rm", "h1"}}, fake.callsWith("docker rm"), "never by force: it may start just now")
	eq(t, 3, len(fake.callsWith("docker run")))
	calls := fake.recorded()
	eq(t, "run", calls[len(calls)-1][1], "after the removal")

	fake.prefix("docker inspect", ok("h2|running|[\"sh\",\"digest\"]\n"))
	tunnelHelp(bg, d, "r1", "img", "tunnel-restore", "", nil)
	rms := fake.callsWith("docker rm")
	eq(t, []string{"docker", "rm", "-f", "h2"}, rms[len(rms)-1], "that very read, by its id")
}

func TestAReadDockerDidNotAnswerInTimeHasItsLeftoverRemovedInTheBackground(t *testing.T) {
	fake := newScripted()
	d := fake.docker(10 * time.Second)
	fake.prefix("docker run --rm", timedOut())
	fake.prefix("docker inspect", ok("h3|running|[\"sh\",\"digest\"]\n"))
	tunnelHelp(bg, d, "r1", "img", "digest", "", nil)
	waitFor(t, func() bool { return len(fake.callsWith("docker rm -f h3")) == 1 })

	fake2 := newScripted()
	fake2.prefix("docker run --rm", timedOut())
	tunnelHelp(bg, fake2.docker(10*time.Second), "r1", "img", "install", "ab", nil)
	time.Sleep(50 * time.Millisecond)
	eq(t, 0, len(fake2.callsWith("inspect")), "a run that changes the host is never cut off")
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestACurrentNodeAsksByItsDigestAndInstallsNothing(t *testing.T) {
	f := newUpdateFixture(t, oldSha, true, 0, notModified)
	check(t, f.update().Check(bg))
	eq(t, [][]string{{oldSha}}, f.asked)
	eq(t, 0, len(f.installs))
}

func TestANewReleaseIsInstalledOnceAndTheStagedFileRemoved(t *testing.T) {
	f := newUpdateFixture(t, oldSha, true, 0, served(newBinary))
	u := f.update()
	check(t, u.Check(bg))
	eq(t, []string{newSha}, f.installs)
	check(t, !exists(filepath.Join(f.dir, StagedTunnelBinary)))
	u.Check(bg)
	eq(t, []string{newSha}, f.asked[1], "the next round asks by the new digest")
}

func TestARolledBackDigestIsNotTriedAgain(t *testing.T) {
	f := newUpdateFixture(t, oldSha, true, RolledBack, served(newBinary))
	u := f.update()
	u.Check(bg)
	u.Check(bg)
	eq(t, []string{newSha}, f.installs)
	eq(t, []string{oldSha, newSha}, f.asked[1])
}

func TestADigestWhoseOldOneIsNotBackIsAnErrorAndNotTriedAgain(t *testing.T) {
	for name, onHost := range map[string]string{"the new one is still there": newSha, "somebody put the old one back": oldSha} {
		t.Run(name, func(t *testing.T) {
			f := newUpdateFixture(t, oldSha, true, NotPutBack, served(newBinary))
			f.stdout, f.stderr = "on the way\nthe helper's sentence\n", "mv: no space left\n"
			u := f.update()
			log, buf := newLog()
			u.log = log
			check(t, u.Check(bg))
			said := buf.String()
			eq(t, 1, strings.Count(said, "level=ERROR"), said)
			check(t, strings.Contains(said, ": the helper's sentence. On the node: mv -f /usr/local/bin/qits-node-tunnel.old"+
				" /usr/local/bin/qits-node-tunnel && systemctl restart qits-node-tunnel"), said)
			f.digest = onHost
			u.Check(bg)
			u.Check(bg)
			eq(t, []string{newSha}, f.installs)
			eq(t, []string{onHost, newSha}, f.asked[1], "the host is read again")
			eq(t, 1, strings.Count(buf.String(), "level=ERROR"))
		})
	}
}

func TestABodyThatIsNotItsEtagIsRefused(t *testing.T) {
	f := newUpdateFixture(t, oldSha, true, 0, Answer{Status: 200, Body: newBinary, ETag: `"` + strings.ReplaceAll(oldSha, "a", "b") + `"`})
	f.update().Check(bg)
	eq(t, 0, len(f.installs))
}

func TestABodyWithoutAnEtagIsRefused(t *testing.T) {
	f := newUpdateFixture(t, oldSha, true, 0, Answer{Status: 200, Body: newBinary})
	f.update().Check(bg)
	eq(t, 0, len(f.installs))
	check(t, !exists(filepath.Join(f.dir, StagedTunnelBinary)))
}

func TestAServerUrlThatDerivesNoHostSendsNoRequest(t *testing.T) {
	f := newUpdateFixture(t, oldSha, true, 0, served(newBinary))
	u := NewTunnelUpdate(NetworkAccessURL("https://qits.example.eu"), f.dir, f,
		func(context.Context, string, string, []string) (Answer, error) {
			t.Fatal("no request")
			return Answer{}, nil
		},
		func(context.Context) (string, error) { return "the-bearer", nil }, nil)
	u.Start()
	check(t, !u.Scheduled(), "nothing scheduled")
}

func TestTheDownloadRefusesAnHttpUrl(t *testing.T) {
	_, err := HTTPFetch("application/octet-stream")(bg, "http://network-access.qits.example.eu/x", "the-bearer", nil)
	check(t, err != nil && strings.Contains(err.Error(), "non-https"), err)
}

func TestANodeThatNeverJoinedEndsTheSchedule(t *testing.T) {
	f := newUpdateFixture(t, "absent", true, 0, served(newBinary))
	u := f.update()
	check(t, !u.Check(bg))
	eq(t, 0, len(f.asked))
	u.mu.Lock()
	stopped := u.stopped
	u.mu.Unlock()
	check(t, stopped, "the schedule ends")
}

type noFileHost struct{ rounds *[]string }

func (h noFileHost) ReadTunnel(context.Context) (string, bool) {
	*h.rounds = append(*h.rounds, "read")
	return "", false
}
func (noFileHost) InstallTunnel(context.Context, string) runner.DockerResult {
	panic("nothing to install")
}
func (noFileHost) RestoreTunnel(context.Context) runner.DockerResult { panic("nothing to restore") }

func TestTheFileIsRefreshedAfterEachRoundOfAJoinedNodeOnly(t *testing.T) {
	for _, digest := range []string{oldSha, "absent"} {
		var rounds []string
		f := newUpdateFixture(t, digest, true, 0, notModified)
		u := f.update().WithFile(NewTunnelFile(accessURL, tunnelTarget, f.dir, noFileHost{&rounds},
			func(context.Context, string, string, []string) (Answer, error) {
				rounds = append(rounds, "fetch")
				return Answer{Status: 403}, nil
			}, func(context.Context) (string, error) { return "the-bearer", nil }, NeverProbe, "system.qits.example.eu", nil, nil))
		u.checkSafely(bg)
		if digest == "absent" {
			eq(t, 0, len(rounds), digest)
		} else {
			eq(t, []string{"fetch"}, rounds, digest)
		}
	}
}

func TestAnUnreadableHostIsAskedAgainNextRound(t *testing.T) {
	f := newUpdateFixture(t, "", false, 0, served(newBinary))
	check(t, f.update().Check(bg))
	eq(t, 0, len(f.asked))
}

func TestTheScheduleRunsOnItsOwnGoroutineAndStartIsIdempotent(t *testing.T) {
	f := newUpdateFixture(t, oldSha, true, 0, notModified)
	u := f.update()
	u.Start()
	u.Start()
	check(t, u.Scheduled())
	u.Close()
	waitFor(t, func() bool { return !u.Scheduled() })
	eq(t, 0, len(f.asked), "closed before the first round")
}

// --- leaving, when the target is deleted (qits-4390) -------------------------------------------

func TestADeletedTargetsNodeLeavesTheTunnelAndIsNotUpdatedAgain(t *testing.T) {
	f := newUpdateFixture(t, oldSha, true, 0, served(newBinary))
	u := f.update()
	u.Start()
	u.Leave(bg)
	eq(t, 1, f.leaves)
	check(t, !u.Scheduled())
	u.Start()
	check(t, !u.Scheduled(), "never again")
}

func TestAFailedLeaveDoesNotPanic(t *testing.T) {
	f := newUpdateFixture(t, oldSha, true, 0, served(newBinary))
	f.leaveEx = 12
	log, buf := newLog()
	u := NewTunnelUpdate(accessURL, f.dir, f, nil, nil, log)
	u.Leave(bg)
	eq(t, 1, f.leaves)
	check(t, strings.Contains(buf.String(), "systemctl disable --now qits-node-tunnel"), buf.String())
}

func TestTheTunnelStaysWhenAnotherRunnerIsOnTheNodeOrDockerDoesNotSay(t *testing.T) {
	for _, c := range []struct{ shared, known bool }{{true, true}, {false, false}} {
		f := newUpdateFixture(t, oldSha, true, 0, served(newBinary))
		f.shared, f.known = c.shared, c.known
		f.update().Leave(bg)
		eq(t, 0, f.leaves, c)
	}
}

func TestLeaveWaitsForARoundUnderWay(t *testing.T) {
	f := newUpdateFixture(t, oldSha, true, 0, notModified)
	release := make(chan struct{})
	var order []string
	u := NewTunnelUpdate(accessURL, f.dir, f, func(context.Context, string, string, []string) (Answer, error) {
		<-release
		order = append(order, "round")
		return notModified, nil
	}, func(context.Context) (string, error) { return "the-bearer", nil }, nil)
	u.done = make(chan struct{})
	u.started = true
	go func() { defer close(u.done); u.checkSafely(bg) }()
	left := make(chan struct{})
	go func() { u.Leave(bg); order = append(order, "leave"); close(left) }()
	time.Sleep(20 * time.Millisecond)
	eq(t, 0, f.leaves, "not before the round ends")
	close(release)
	<-left
	eq(t, []string{"round", "leave"}, order)
	eq(t, 1, f.leaves)
}

func TestAnotherRunnerIsToldFromThisOneByItsLabel(t *testing.T) {
	fake := newScripted()
	host := &dockerTunnelHost{docker: fake.docker(10 * time.Second), runnerID: "me", image: func(context.Context) string { return "img" }}
	fake.prefix("docker ps", ok("me\nme\n"))
	shared, known := host.SharedWithAnotherRunner(bg)
	check(t, known && !shared)
	eq(t, []string{"docker", "ps", "--format", `{{.Label "qits.system.runner.process"}}`, "--filter", "label=qits.system.runner.process"},
		fake.recorded()[0])
	fake.prefix("docker ps", ok("me\nother\n"))
	shared, known = host.SharedWithAnotherRunner(bg)
	check(t, known && shared)
	fake.prefix("docker ps", failed(1, ""))
	_, known = host.SharedWithAnotherRunner(bg)
	check(t, !known)
}

func TestTheLeaveHelperRunsTheScriptsLeaveMode(t *testing.T) {
	fake := newScripted()
	host := &dockerTunnelHost{docker: fake.docker(10 * time.Second), runnerID: "28272007-x", image: func(context.Context) string { return "img:1" },
		log: nil}
	fake.prefix("docker run", ok("left\n"))
	r := host.Leave(bg)
	check(t, r.OK())
	want, _ := TunnelHelperArgv(docker.Argv{Binary: "docker"}, "28272007-x", "img:1", "leave", "")
	eq(t, [][]string{want}, fake.recorded())
	noOwn := &dockerTunnelHost{docker: fake.docker(time.Second), runnerID: "r", image: func(context.Context) string { return "" }}
	check(t, !noOwn.Leave(bg).OK(), "no image of its own")
}

// --- the helper's script, against a directory ---------------------------------------------------

// binarySystemctl keeps a unit up only for "good" or "old" bytes: any other
// binary is a new PID at every look (a crash loop).
const binarySystemctl = "#!/bin/sh\n" +
	"B=\"$QITS_HOST_ROOT/usr/local/bin/qits-node-tunnel\"\n" +
	"echo \"$*\" >> \"$QITS_HOST_ROOT/systemctl.log\"\n" +
	"case \"$1\" in\n" +
	"  restart) exit 0 ;;\n" +
	"  show) if grep -q good \"$B\" || grep -q old \"$B\"; then echo 42; else date +%N; fi ;;\n" +
	"  is-active) if grep -q good \"$B\" || grep -q old \"$B\"; then echo active; else echo activating; fi ;;\n" +
	"  disable) exit 0 ;;\n" +
	"esac\n"

func joinedBinaryHost(t *testing.T, dir string) string {
	host := filepath.Join(dir, "host")
	for _, d := range []string{"usr/local/bin", "etc/systemd/system"} {
		if err := os.MkdirAll(filepath.Join(host, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(host, "etc/systemd/system/qits-node-tunnel.service"), "[Unit]\n")
	binary := filepath.Join(host, "usr/local/bin/qits-node-tunnel")
	if err := os.WriteFile(binary, oldBinary, 0o755); err != nil {
		t.Fatal(err)
	}
	return binary
}

func TestTheScriptStopsAndDisablesTheUnit(t *testing.T) {
	dir := t.TempDir()
	joinedBinaryHost(t, dir)
	r := runScript(t, dir, binarySystemctl, "leave", "")
	eq(t, scriptRun{0, "left"}, r)
	eq(t, "disable --now qits-node-tunnel\n", readFile(t, filepath.Join(dir, "host/systemctl.log")))
}

func TestTheScriptHasNothingToLeaveOnAHostThatNeverJoined(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "host"), 0o755)
	r := runScript(t, dir, binarySystemctl, "leave", "")
	eq(t, 0, r.exit)
	check(t, !exists(filepath.Join(dir, "host/systemctl.log")))
}

func TestTheScriptSaysWhenItCannotDisable(t *testing.T) {
	dir := t.TempDir()
	joinedBinaryHost(t, dir)
	r := runScript(t, dir, "#!/bin/sh\nexit 1\n", "leave", "")
	eq(t, scriptRun{12, "could not disable qits-node-tunnel"}, r)
}

func TestTheScriptReadsTheHostsDigestOrSaysAbsent(t *testing.T) {
	dir := t.TempDir()
	eq(t, scriptRun{0, "absent"}, runScript(t, dir, binarySystemctl, "digest", ""))
	joinedBinaryHost(t, dir)
	eq(t, scriptRun{0, oldSha}, runScript(t, dir, binarySystemctl, "digest", ""))
}

func TestTheScriptSwapsAndRestarts(t *testing.T) {
	dir := t.TempDir()
	binary := joinedBinaryHost(t, dir)
	stageAt(t, dir, StagedTunnelBinary, newBinary)
	r := runScript(t, dir, binarySystemctl, "install", newSha)
	eq(t, 0, r.exit, r.out)
	eq(t, newSha, Sha256([]byte(readFile(t, binary))))
	st, _ := os.Stat(binary)
	check(t, st.Mode().Perm()&0o111 != 0, "executable")
	check(t, !exists(binary+".old"))
	check(t, !exists(binary+".new"))
}

func TestABinaryThatDoesNotStayUpIsPutBack(t *testing.T) {
	dir := t.TempDir()
	binary := joinedBinaryHost(t, dir)
	bad := []byte("crashing binary\n")
	stageAt(t, dir, StagedTunnelBinary, bad)
	r := runScript(t, dir, binarySystemctl, "install", Sha256(bad))
	eq(t, RolledBack, r.exit, r.out)
	eq(t, oldSha, Sha256([]byte(readFile(t, binary))))
	eq(t, 2, strings.Count(readFile(t, filepath.Join(dir, "host/systemctl.log")), "restart"))
}

func TestAStagedBinaryOfAnotherDigestTouchesNothing(t *testing.T) {
	dir := t.TempDir()
	binary := joinedBinaryHost(t, dir)
	stageAt(t, dir, StagedTunnelBinary, newBinary)
	r := runScript(t, dir, binarySystemctl, "install", oldSha)
	eq(t, 11, r.exit, r.out)
	eq(t, oldSha, Sha256([]byte(readFile(t, binary))))
	check(t, !exists(filepath.Join(dir, "host/systemctl.log")))
}

package volumes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// Java: TargetVolumesTest.

func TestTheRetiredCICachesAreRemovedAndNeverALeasesNodeVolume(t *testing.T) {
	v := New("r1", settings.ExternalVolumes{})
	want := []string{"qits-system-runner-ci-git-r1", "qits-system-runner-ci-daemon-r1", "qits-system-runner-ci-m2-r1",
		"qits-system-runner-ci-pnpm-r1", "qits-system-runner-ci-gomod-r1"}
	if !reflect.DeepEqual(want, v.RetiredCICaches()) {
		t.Fatal(v.RetiredCICaches())
	}
	for _, old := range v.RetiredCICaches() {
		if slices.Contains(v.Owned(), old) {
			t.Fatal(old)
		}
	}
	if !reflect.DeepEqual([]string{"qits-system-runner-dot-claude-r1", "qits-system-runner-m2-r1", "qits-system-runner-pnpm-r1"}, v.Owned()) {
		t.Fatal(v.Owned())
	}
}

func TestALeaseWithoutVolumesKeepsTheMountsHashItHad(t *testing.T) {
	v := New("r1", settings.ExternalVolumes{})
	// IMAGE_BUILD_GIT: no agent volumes, no work volume
	if h := v.MountsHash(Shape{Type: protocol.SlotImageBuild}, "", nil); h != "60f91fff36f9" {
		t.Fatal(h)
	}
}

func TestTheGitRoutingVolumeIsNotInTheMountsHash(t *testing.T) {
	v := New("r1", settings.ExternalVolumes{})
	if v.NodeGit() != "qits-system-runner-node-git-r1" {
		t.Fatal(v.NodeGit())
	}
	d := sha256.Sum256([]byte(strings.Join([]string{"w", v.Credential(), v.M2(), v.Pnpm()}, "\n")))
	if got := v.MountsHash(Shape{Type: protocol.SlotWorkspace, AgentVolumes: true, WorkVolume: true}, "w", nil); got != hex.EncodeToString(d[:6]) {
		t.Fatal(got)
	}
}

func TestTheSessionVolumeIsInTheMountsHashOnlyWithAProjectAndIsNoWorkVolume(t *testing.T) {
	v := New("1a2b3c4d-0000", settings.ExternalVolumes{})
	const project = "0b7c1f0e-3f54-4f0e-9a55-0d5c2f6c9e11"
	name, err := v.Sessions(project)
	if err != nil || name != "qits-system-runner-sessions-"+project+"-1a2b3c4d" {
		t.Fatal(name, err)
	}
	if long, err := v.Sessions(strings.Repeat("A", 64)); err != nil {
		t.Fatal(err)
	} else if _, err := docker.RequireVolumeName(long); err != nil || len(long) != 101 {
		t.Fatal(len(long), err)
	}
	if _, err := v.Sessions("a/b"); err == nil {
		t.Fatal("no name for it")
	}
	if v.IsWork(name) {
		t.Fatal("never reported or purged as a work volume")
	}
	agent := Shape{Type: protocol.SlotWorkspace, AgentVolumes: true, WorkVolume: true}
	if v.MountsHash(agent, "w", nil) != v.AgentMountsHash("w") {
		t.Fatal("without a project the hash is what it was")
	}
	with := agent
	with.Sessions = name
	if v.MountsHash(with, "w", nil) == v.AgentMountsHash("w") {
		t.Fatal("a lease that gains a project is recreated")
	}
}

func TestReleaseAndPreparerHashesAndTheMountPolicy(t *testing.T) {
	v := New("r1", settings.ExternalVolumes{})
	rel := Shape{Type: protocol.SlotRelease, WorkVolume: true}
	h := func(s string) string { d := sha256.Sum256([]byte(s)); return hex.EncodeToString(d[:6]) }
	if v.MountsHash(rel, "w", nil) != h("RELEASE\nw") {
		t.Fatal("release")
	}
	mp := protocol.MountGitReadOnly
	if v.MountsHash(rel, "w", &mp) != h("RELEASE\nw\nGIT_READ_ONLY") {
		t.Fatal("policy")
	}
	if v.MountsHash(Shape{Type: protocol.SlotRelease, Preparer: true, WorkVolume: true}, "pw", nil) != h("PREPARER\npw") {
		t.Fatal("preparer")
	}
	if v.AgentMountsHash("") != h(strings.Join([]string{"-", v.Credential(), v.M2(), v.Pnpm()}, "\n")) {
		t.Fatal("none")
	}
}

func TestExternalVolumesAreNamedAndAskedAfter(t *testing.T) {
	v := New("r1", settings.ExternalVolumes{Credential: "my-claude", M2: "", Pnpm: "my-pnpm"})
	if v.Credential() != "my-claude" || v.M2() != "qits-system-runner-m2-r1" || !v.CredentialExternal() {
		t.Fatal(v.Credential())
	}
	if !reflect.DeepEqual([]External{{"my-claude", "QITS_SYSTEM_RUNNER_CREDENTIAL_VOLUME"}, {"my-pnpm", "QITS_SYSTEM_RUNNER_PNPM_VOLUME"}}, v.External()) {
		t.Fatal(v.External())
	}
	f := fakedocker.New()
	d := f.Docker(time.Second)
	f.AnswerFor("volume-inspect", "my-claude", 0, "my-claude\n", "")
	f.AnswerFor("volume-inspect", "my-pnpm", 1, "", "Error: No such volume: my-pnpm")
	ctx := context.Background()
	if why := v.Missing(ctx, d); why != "node volume my-pnpm named by QITS_SYSTEM_RUNNER_PNPM_VOLUME does not exist" {
		t.Fatal(why)
	}
	if why := v.CredentialMissing(ctx, d); why != "" {
		t.Fatal(why)
	}
	f.AnswerFor("volume-inspect", "my-pnpm", 1, "", "Cannot connect to the Docker daemon")
	if why := v.Missing(ctx, d); !strings.HasPrefix(why, "docker could not say whether node volume my-pnpm") {
		t.Fatal(why)
	}
	if why := AdoptedMissing(ctx, d, "gone"); why != "" && !strings.Contains(why, "adopted volume gone") {
		t.Fatal(why)
	}
}

func TestDockersWordsForAMissingVolumeAreAbsent(t *testing.T) {
	// names.Absent: TargetVolumes.absent
	f := fakedocker.New()
	d := f.Docker(time.Second)
	f.Answer("volume-rm", 1, "", "Error response from daemon: volume qits-system-runner-m2-x not found")
	if RemoveUnused(context.Background(), d, "qits-system-runner-m2-x") != AbsentVolume {
		t.Fatal("absent")
	}
	f.Answer("volume-rm", 1, "", "Error response from daemon: volume is in use - [abc]")
	if RemoveUnused(context.Background(), d, "qits-system-runner-m2-x") != Kept {
		t.Fatal("kept")
	}
	f.Answer("volume-rm", 0, "", "")
	if RemoveUnused(context.Background(), d, "qits-system-runner-m2-x") != Removed {
		t.Fatal("removed")
	}
}

func TestEnsureWorkIsLabelledWithItsKey(t *testing.T) {
	f := fakedocker.New()
	d := f.Docker(time.Second)
	v := New("r1", settings.ExternalVolumes{})
	if r := v.EnsureWork(context.Background(), d.Driver, "ws-1", time.Second); !r.OK {
		t.Fatal(r)
	}
	want := map[string]string{"qits.system.runner": "r1", "qits.system.runner.work-key": "ws-1"}
	if got := f.Volumes()["qits-system-runner-work-ws-1-r1"]; !reflect.DeepEqual(want, got) {
		t.Fatal(got)
	}
	f.Hang("volume-create", time.Second)
	r := v.EnsureNode(context.Background(), d.Driver, "qits-system-runner-m2-r1", 20*time.Millisecond)
	if r.OK || !runner.DockerSilent(r.Detail) {
		t.Fatalf("a create docker did not answer says so: %+v", r)
	}
}

// ---- Java: ReleaseWorkTest ----

const (
	target     = "r1"
	rootVol    = "qits-system-runner-release-work-r1"
	key        = "rel-qrels-rr-1"
	work       = "qits-system-runner-work-rel-qrels-rr-1-r1"
	gitVol     = "qits-system-runner-work-rel-qrels-rr-1-git-r1"
	selfImage  = "registry.example/qits/qits-system-runner:2026.1209.1"
	mountpoint = "/var/lib/docker/volumes/" + rootVol + "/_data"
	deadline   = 2 * time.Second
	keeper     = "qits-system-runner-release-work-keeper-r1"
)

type fixture struct {
	f     *fakedocker.Fake
	d     *runner.Docker
	w     *ReleaseWork
	image string
	at    time.Time
	mu    sync.Mutex
}

func newFixture(t *testing.T) *fixture {
	fx := &fixture{f: fakedocker.New().Modelled(), image: selfImage, at: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}
	fx.d = fx.f.Docker(deadline)
	fx.w = NewReleaseWork(fx.d, New(target, settings.ExternalVolumes{}), func() string {
		fx.mu.Lock()
		defer fx.mu.Unlock()
		return fx.image
	}, nil)
	fx.w.now = func() time.Time { fx.mu.Lock(); defer fx.mu.Unlock(); return fx.at }
	return fx
}

func (fx *fixture) setImage(i string) { fx.mu.Lock(); fx.image = i; fx.mu.Unlock() }

func (fx *fixture) advance(d time.Duration) { fx.mu.Lock(); fx.at = fx.at.Add(d); fx.mu.Unlock() }

// execs is every docker exec but the looks at the keeper's processes, without the binary.
func (fx *fixture) execs() [][]string {
	var out [][]string
	for _, e := range fx.f.CallsOf("exec") {
		if !slices.Equal(e[2:], PsLook) {
			out = append(out, e)
		}
	}
	return out
}

// looks is every look at the keeper's processes.
func (fx *fixture) looks() [][]string {
	return slices.DeleteFunc(fx.f.CallsOf("exec"), func(e []string) bool { return !slices.Equal(e[2:], PsLook) })
}

// helpers is every run of a short helper container: none since qits-5028.
func (fx *fixture) helpers() [][]string {
	var out [][]string
	for _, r := range fx.runs() {
		if len(r) > 1 && r[1] == "--rm" {
			out = append(out, r)
		}
	}
	return out
}

// keepers is every run -d of the keeper.
func (fx *fixture) keepers() [][]string {
	var out [][]string
	for _, r := range fx.runs() {
		if len(r) > 1 && r[1] == "-d" && slices.Contains(r, keeper) {
			out = append(out, r)
		}
	}
	return out
}

// inKeeper is the exec of script with args in the keeper, as docker is asked it.
func inKeeper(script string, args ...string) []string {
	return append([]string{"exec", keeper, "/bin/sh", "-c", script, "sh"}, args...)
}

func (fx *fixture) noHelper(t *testing.T) {
	t.Helper()
	if h := fx.helpers(); len(h) != 0 {
		t.Fatalf("no helper container starts (qits-5028): %v", h)
	}
}

func (fx *fixture) absent(volume string) {
	fx.f.AnswerFor("volume-inspect", volume, 1, "", "Error: No such volume: "+volume)
}

func (fx *fixture) runs() [][]string { return fx.f.CallsOf("run") }

func last(argv []string, n int) []string { return argv[len(argv)-n:] }

func eq(t *testing.T, want, got any) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("want %#v\n got %#v", want, got)
	}
}

func rendered(t *testing.T, fx *fixture, argv []string, err error) []string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return argv[1:]
}

// qits-5028: Ensure starts no helper: the directory is made by an exec in the
// keeper, the volume bound by docker volume create, labelled as before.
func TestARequestVolumeIsBoundToItsDirectoryMadeInTheKeeperFirst(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.absent(work)
	fx.f.AnswerFor("volume-inspect", rootVol, 0, mountpoint+"\n", "")
	eq(t, rootVol, fx.w.Volume())
	eq(t, keeper, fx.w.Keeper())
	if fx.w.Active() {
		t.Fatal("active")
	}
	fx.w.SetActive(true)
	if fx.w.Made(key) {
		t.Fatal("made")
	}
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); why != "" {
		t.Fatal(why)
	}
	if !fx.w.Made(key) {
		t.Fatal("its directory is there now")
	}
	fx.noHelper(t)
	eq(t, map[string]string{"qits.system.runner": target}, fx.f.Volumes()[rootVol])
	eq(t, [][]string{{"run", "-d", "--name", keeper, "--label", "qits.system.runner=r1",
		"--label", "qits.system.runner.keeper=release-work", "--network", "none", "--restart", "unless-stopped",
		"-v", rootVol + ":/work", "--entrypoint", "/bin/sh", selfImage, "-c", Keep}}, fx.runs())
	eq(t, [][]string{inKeeper(Mkdir, key)}, fx.execs())
	var create []string
	for _, c := range fx.f.CallsOf("volume") {
		if c[1] == "create" && c[len(c)-1] == work {
			create = c
		}
	}
	eq(t, []string{"volume", "create", "--driver", "local", "--opt", "type=none", "--opt", "o=bind",
		"--opt", "device=" + mountpoint + "/" + key, "--label", "qits.system.runner=r1",
		"--label", "qits.system.runner.work-key=" + key, work}, create)
	eq(t, map[string]string{"qits.system.runner": target, "qits.system.runner.work-key": key}, fx.f.Volumes()[work])
	eq(t, map[string]string{"driver": "local", "type": "none", "o": "bind", "device": mountpoint + "/" + key},
		fx.f.VolumeOptions(work))
}

func TestANodeWhereAPreparerRanBindsWhileItIsReplaced(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.absent(rootVol)
	if fx.w.Binds(ctx) {
		t.Fatal("no preparer, never one: plain")
	}
	fx.w.SetActive(true)
	if !fx.w.Binds(ctx) {
		t.Fatal("a preparer runs")
	}
	fx.w.SetActive(false)
	fx.f.AnswerFor("volume-inspect", rootVol, 0, rootVol+"\n", "")
	if !fx.w.Binds(ctx) {
		t.Fatal("a preparer ran")
	}
	fx.absent(rootVol)
	if !fx.w.Binds(ctx) {
		t.Fatal("kept")
	}
}

func TestAHeldVolumeIsBoundBeforeTheFirstPreparerComes(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.absent(rootVol)
	if !fx.w.BindsHeld(ctx) {
		t.Fatal("held")
	}
	fx.setImage("")
	if fx.w.BindsHeld(ctx) || fx.w.Unsure() == "" {
		t.Fatal("its own image is not known yet")
	}
	fx.setImage(selfImage)
	if !fx.w.BindsHeld(ctx) || fx.w.Unsure() != "" {
		t.Fatal("asked again")
	}
	fx.f.AnswerFor("volume-inspect", rootVol, 1, "", "Cannot connect to the Docker daemon")
	if fx.w.BindsHeld(ctx) || fx.w.Unsure() == "" {
		t.Fatal("nor plain, for now")
	}
}

func TestANodeWhoseDockerCannotSayIsAskedAgain(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.f.AnswerFor("volume-inspect", rootVol, 1, "", "Cannot connect to the Docker daemon")
	if fx.w.Binds(ctx) || !strings.Contains(fx.w.Unsure(), "Cannot connect") {
		t.Fatal(fx.w.Unsure())
	}
	fx.f.AnswerFor("volume-inspect", rootVol, 0, rootVol+"\n", "")
	if !fx.w.Binds(ctx) || fx.w.Unsure() != "" {
		t.Fatal("asked again")
	}
}

func TestAVolumeThatIsThereAlreadyIsKeptAsItIs(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.f.AnswerFor("volume-inspect", work, 0, work+"|\n", "")
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); why != "" {
		t.Fatal(why)
	}
	if len(fx.runs()) != 0 || len(fx.execs()) != 0 || fx.w.Made(key) {
		t.Fatal("a plain volume has no directory")
	}
	n := len(fx.f.CallsOf("volume"))
	fx.w.Ensure(ctx, fx.d.Driver, key, deadline)
	eq(t, n, len(fx.f.CallsOf("volume")))
}

func TestABoundVolumeThatIsThereAlreadyHasItsDirectory(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.f.AnswerFor("volume-inspect", work, 0, work+"|"+mountpoint+"/"+key+"\n", "")
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); why != "" {
		t.Fatal(why)
	}
	if len(fx.runs()) != 0 || len(fx.execs()) != 0 || !fx.w.Made(key) {
		t.Fatal("made")
	}
	n := len(fx.f.CallsOf("volume"))
	fx.w.Ensure(ctx, fx.d.Driver, key, deadline)
	eq(t, n, len(fx.f.CallsOf("volume")))
	fx.absent(rootVol)
	fx.w.RemoveDirectory(ctx, key, deadline)
	if fx.w.Made(key) {
		t.Fatal("a purge forgets it")
	}
}

func TestEachStepThatFailsSaysWhy(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	if why := fx.w.Ensure(ctx, fx.d.Driver, "Not_A_Key", deadline); !strings.Contains(why, "cannot be part") {
		t.Fatal(why)
	}
	fx.f.AnswerFor("volume-inspect", work, 1, "", "Cannot connect to the Docker daemon")
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); !strings.Contains(why, "could not say whether") {
		t.Fatal(why)
	}
	fx.absent(work)
	fx.setImage("")
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); !strings.Contains(why, "no image of its own") || !runner.DockerUnsettled(why) {
		t.Fatal(why)
	}
	fx.setImage(selfImage)
	fx.f.AnswerFor("volume-inspect", rootVol, 0, "not-a-path\n", "")
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); !strings.Contains(why, "did not say where") {
		t.Fatal(why)
	}
	fx.f.AnswerFor("volume-inspect", rootVol, 0, mountpoint+"\n", "")
	fx.f.AnswerFor("inspect", keeper, 1, "", "Error response from daemon: database locked")
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); !strings.Contains(why, "whether the release work keeper") ||
		!strings.Contains(why, "database locked") {
		t.Fatal(why)
	}
	fx.f.Unanswer("inspect+" + keeper)
	fx.f.Answer("run", 125, "", "docker: Error response from daemon: Conflict. The container name \"/"+keeper+"\" is already in use")
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); !strings.Contains(why, "could not start the release work keeper") ||
		!runner.DockerUnsettled(why) {
		t.Fatal(why)
	}
	fx.f.Unanswer("run")
	fx.f.Answer("exec", 1, "", "/work/"+key+" is a symlink")
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); !strings.Contains(why, "is a symlink") {
		t.Fatal(why)
	}
	fx.f.Unanswer("exec")
	fx.f.AnswerFor("volume-create", work, 1, "", "invalid mount config")
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); !strings.Contains(why, "invalid mount config") ||
		!strings.Contains(why, "could not create the volume "+work) {
		t.Fatal(why)
	}
	fx.noHelper(t)
}

func TestARootVolumeDockerCannotMakeFailsTheRequestVolume(t *testing.T) {
	fx := newFixture(t)
	fx.absent(work)
	fx.f.Answer("volume-create", 1, "", "no space left on device")
	if why := fx.w.Ensure(context.Background(), fx.d.Driver, key, deadline); !strings.Contains(why, "could not create") {
		t.Fatal(why)
	}
}

// qits-5028: the removal is an exec in the keeper, never a helper.
func TestAPurgedRequestsDirectoryIsRemovedInTheKeeperWhenTheReleaseWorkVolumeExists(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.absent(rootVol)
	fx.w.RemoveDirectory(ctx, key, deadline)
	if len(fx.runs()) != 0 || len(fx.execs()) != 0 {
		t.Fatal("no release work volume: nothing to remove")
	}
	fx.f.AnswerFor("volume-inspect", rootVol, 0, rootVol+"\n", "")
	fx.w.RemoveDirectory(ctx, key, deadline)
	eq(t, [][]string{inKeeper(Remove, key)}, fx.execs())
	eq(t, 1, len(fx.keepers()))
	fx.noHelper(t)
	before := len(fx.execs())
	fx.w.RemoveDirectory(ctx, "Not_A_Key", deadline)
	fx.setImage("")
	fx.w.RemoveDirectory(ctx, key, deadline)
	eq(t, before, len(fx.execs()))
	fx.setImage(selfImage)
	fx.f.Answer("exec", 1, "", "busy")
	fx.w.RemoveDirectory(ctx, key, deadline)
	fx.f.AnswerFor("volume-inspect", rootVol, 1, "", "Cannot connect to the Docker daemon")
	fx.w.RemoveDirectory(ctx, key, deadline)
	eq(t, 1, len(fx.keepers()))
}

func TestAnyOtherAnswerThanNoSuchVolumeIsNoNodeWithoutAPreparer(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.f.AnswerFor("volume-inspect", rootVol, 1, "", "Error response from daemon: database locked")
	if fx.w.Binds(ctx) || !strings.Contains(fx.w.Unsure(), "database locked") {
		t.Fatal(fx.w.Unsure())
	}
	fx.absent(rootVol)
	if fx.w.Binds(ctx) || fx.w.Unsure() != "" {
		t.Fatal("no such volume is an answer")
	}
}

const listed = `{{.ID}}|{{.State}}|{{.Label "qits.system.runner.lease"}}|{{.Label "qits.system.runner.keeper"}}`

func (fx *fixture) mounting(lines ...string) {
	fx.f.AnswerFor("ps", listed, 0, strings.Join(lines, "\n")+"\n", "")
}

func (fx *fixture) args(id, script, k string) {
	fx.f.AnswerFor("inspect", id, 0, argsJSON("-c", script, "sh", k)+"\n", "")
}

func (fx *fixture) requestVolumeAbsent() {
	fx.f.AnswerFor("volume-inspect", rootVol, 0, mountpoint+"\n", "")
	fx.absent(work)
}

// qits-4383 with the keeper (qits-5028): an rm that timed out is killed in the
// keeper; while it still runs there, the directory is not made beside it; then
// what it left goes first.
func TestADirectoryIsNotMadeAgainWhileItsPurgeRunsAndThenFromNothing(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.f.AnswerFor("volume-inspect", rootVol, 0, rootVol+"\n", "")
	killed := make(chan string, 1)
	fx.w.killed = func(pattern string, _ runner.DockerResult) { killed <- pattern }
	fx.f.Hang("exec+"+key, time.Second)
	fx.w.RemoveDirectory(ctx, key, 30*time.Millisecond)
	fx.f.Hang("exec+"+key, 0)
	select {
	case p := <-killed:
		eq(t, KillPattern(Remove, key), p)
	case <-time.After(2 * time.Second):
		t.Fatal("never killed")
	}
	execs := fx.execs()
	eq(t, []string{"exec", keeper, "pkill", "-KILL", "-f", "--", KillPattern(Remove, key)}, execs[len(execs)-1])
	if len(fx.f.CallsOf("rm")) != 0 {
		t.Fatal("the keeper stays")
	}
	fx.requestVolumeAbsent()
	fx.f.Processes(keeper, "/bin/sh -c "+Keep, "sleep 3600", `/bin/sh -c rm -rf -- "/work/$1"? sh `+key)
	n := len(fx.execs())
	why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline)
	if !strings.Contains(why, "still purges") || !runner.DockerUnsettled(why) {
		t.Fatal(why)
	}
	if fx.w.Made(key) || len(fx.execs()) != n {
		t.Fatal("nothing is made beside it")
	}
	looks := fx.looks()
	eq(t, []string{"exec", keeper, "ps", "-o", "pid,args"}, looks[len(looks)-1]) // the image's ps, never docker top
	for _, c := range fx.f.Calls() {
		if c[0] == "top" {
			t.Fatal(c)
		}
	}
	fx.f.Processes(keeper, "/bin/sh -c "+Keep, `/bin/sh -c rm -rf -- "/work/$1"  sh `+key) // its newline as a space
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); !strings.Contains(why, "still purges") {
		t.Fatal(why)
	}
	fx.f.Processes(keeper, "/bin/sh -c "+Keep, "rm -rf -- /work/"+key) // the shell became its rm
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); !strings.Contains(why, "still purges") {
		t.Fatal(why)
	}
	fx.f.Processes(keeper, "/bin/sh -c "+Keep, "rm -rf -- /work/rel-other-rr-2") // another request's
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); why != "" {
		t.Fatal(why)
	}
	eq(t, [][]string{inKeeper(Remove, key), inKeeper(Mkdir, key)}, fx.execs()[n:])
	eq(t, 1, len(fx.keepers()))
	fx.noHelper(t)
}

// A helper an older runner left (before qits-5028) is still found by what it
// mounts and its args: a running one holds the directory back, an exited one
// is removed and what it purged is finished in the keeper.
func TestAPurgeThatWasCutOffIsFinishedFirst(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.requestVolumeAbsent()
	fx.mounting("p1|running||")
	fx.args("p1", Remove, key)
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); !strings.Contains(why, "the helper p1 still purges") ||
		!runner.DockerUnsettled(why) {
		t.Fatal(why)
	}
	fx.mounting("p1|exited||")
	fx.f.AnswerFor("rm", "p1", 1, "", "removal of container p1 is already in progress")
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); !runner.DockerUnsettled(why) {
		t.Fatal(why)
	}
	if len(fx.runs()) != 0 || len(fx.execs()) != 0 {
		t.Fatal("nothing run")
	}
	fx.f.AnswerFor("rm", "p1", 0, "", "")
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); why != "" {
		t.Fatal(why)
	}
	eq(t, [][]string{inKeeper(Remove, key), inKeeper(Mkdir, key)}, fx.execs())
	fx.noHelper(t)
}

func TestALeasesContainerOrAnotherRequestsHelperIsNeverTouched(t *testing.T) {
	fx := newFixture(t)
	fx.requestVolumeAbsent()
	fx.mounting("lease1|exited|8273c743", "p2|exited|", "m1|running|", "k1|running||release-work")
	fx.args("lease1", Remove, key)
	fx.args("p2", Remove, "rel-other-rr-2")
	fx.args("m1", Mkdir, key)
	fx.args("k1", Remove, key) // never asked: the keeper is looked into, not at
	if why := fx.w.Ensure(context.Background(), fx.d.Driver, key, deadline); why != "" {
		t.Fatal(why)
	}
	if len(fx.f.CallsOf("rm")) != 0 {
		t.Fatal(fx.f.Calls())
	}
	for _, c := range fx.f.CallsOf("inspect") {
		if slices.Contains(c, "k1") {
			t.Fatal(c)
		}
	}
	for _, e := range fx.execs() {
		if slices.Contains(e, Remove) {
			t.Fatal(e)
		}
	}
	ps := fx.f.CallsOf("ps")
	p := ps[len(ps)-1]
	if !slices.Contains(p, "volume="+rootVol) || !slices.Contains(p, "label=qits.system.runner=r1") {
		t.Fatal(p)
	}
}

func (fx *fixture) made(t *testing.T) {
	fx.absent(work)
	fx.f.AnswerFor("volume-inspect", rootVol, 0, mountpoint+"\n", "")
	fx.w.SetActive(true)
	if why := fx.w.Ensure(context.Background(), fx.d.Driver, key, deadline); why != "" {
		t.Fatal(why)
	}
}

// qits-5028: EnsureGit starts no helper either.
func TestARequestsGitVolumeIsBoundToItsGitDirectoryWhichTheKeeperMakesFirstEveryTime(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.made(t)
	eq(t, [][]string{inKeeper(Mkdir, key)}, fx.execs())
	before := len(fx.execs())
	fx.absent(gitVol)
	if why := fx.w.EnsureGit(ctx, fx.d.Driver, key, deadline); why != "" {
		t.Fatal(why)
	}
	eq(t, [][]string{inKeeper(Mkdir, key, "git")}, fx.execs()[before:])
	var create []string
	for _, c := range fx.f.CallsOf("volume") {
		if c[1] == "create" && c[len(c)-1] == gitVol {
			create = c
		}
	}
	eq(t, []string{"volume", "create", "--driver", "local", "--opt", "type=none", "--opt", "o=bind",
		"--opt", "device=" + mountpoint + "/" + key + "/git", "--label", "qits.system.runner=r1",
		"--label", "qits.system.runner.work-key=" + key, gitVol}, create)
	fx.f.AnswerFor("volume-inspect", gitVol, 0, gitVol+"|"+mountpoint+"/"+key+"/git\n", "")
	again := len(fx.execs())
	if why := fx.w.EnsureGit(ctx, fx.d.Driver, key, deadline); why != "" {
		t.Fatal(why)
	}
	eq(t, again+1, len(fx.execs()))
	eq(t, 1, len(fx.keepers()))
	fx.noHelper(t)
}

func TestAGitVolumeIsRefusedUnboundElsewhereOrWithoutItsDirectory(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	if why := fx.w.EnsureGit(ctx, fx.d.Driver, key, deadline); !strings.Contains(why, "not bound into") {
		t.Fatal(why)
	}
	fx.made(t)
	fx.f.AnswerFor("volume-inspect", gitVol, 0, gitVol+"|/somewhere/else\n", "")
	if why := fx.w.EnsureGit(ctx, fx.d.Driver, key, deadline); !strings.Contains(why, "is not bound to") {
		t.Fatal(why)
	}
	fx.f.AnswerFor("exec", "git", 1, "", "/work/"+key+"/git is a symlink")
	if why := fx.w.EnsureGit(ctx, fx.d.Driver, key, deadline); !strings.Contains(why, "git is a symlink") {
		t.Fatal(why)
	}
	fx.f.Unanswer("exec+git")
	fx.absent(gitVol)
	fx.f.AnswerFor("volume-create", gitVol, 1, "", "invalid mount config")
	if why := fx.w.EnsureGit(ctx, fx.d.Driver, key, deadline); !strings.Contains(why, "invalid mount config") {
		t.Fatal(why)
	}
	fx.setImage("")
	if why := fx.w.EnsureGit(ctx, fx.d.Driver, key, deadline); !strings.Contains(why, "no image of its own") {
		t.Fatal(why)
	}
}

func sh(t *testing.T, script string, args ...string) int {
	cmd := exec.Command("sh", append([]string{"-c", script, "sh"}, args...)...)
	if err := cmd.Run(); err != nil {
		if e, ok := err.(*exec.ExitError); ok {
			return e.ExitCode()
		}
		t.Fatal(err)
	}
	return 0
}

func TestTheDirectoryHelperMakesTheGitDirectoryOnlyWhenAskedAndNeverThroughASymlink(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	root := filepath.Join(t.TempDir(), "release-work")
	_ = os.MkdirAll(root, 0o755)
	script := strings.ReplaceAll(strings.Replace(Mkdir, "chown 0:0 "+Root+"\n", "", 1), Root, root)
	eq(t, 0, sh(t, script, key))
	if fi, err := os.Stat(filepath.Join(root, key)); err != nil || !fi.IsDir() {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, key, "git")); err == nil {
		t.Fatal("not without git")
	}
	eq(t, 0, sh(t, script, key, "git"))
	fi, err := os.Stat(filepath.Join(root, key, "git"))
	if err != nil || fi.Mode().Perm() != 0o777 {
		t.Fatal(fi.Mode())
	}
	eq(t, 0, sh(t, script, key, "git"))
	other := "rel-qrels-rr-2"
	_ = os.MkdirAll(filepath.Join(root, other), 0o755)
	_ = os.Symlink("/", filepath.Join(root, other, "git"))
	eq(t, 1, sh(t, script, other, "git"))
}

func TestTheDirectoryHelperMakesADirectoryOpenToAllFromTheStart(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	chmod, err := exec.LookPath("chmod")
	if err != nil {
		t.Fatal(err)
	}
	// A chmod that first logs the mode its target has.
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	if err := os.WriteFile(log, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	stub := "#!/bin/sh\necho \"$(stat -c %a \"$2\") $2\" >>'" + log + "'\nexec '" + chmod + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "chmod"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	root := filepath.Join(t.TempDir(), "release-work")
	_ = os.MkdirAll(root, 0o755)
	script := "umask 0222\n" + strings.ReplaceAll(strings.Replace(Mkdir, "chown 0:0 "+Root+"\n", "", 1), Root, root)
	dir := filepath.Join(root, key)
	git := filepath.Join(dir, "git")
	mode := func(path string, want os.FileMode) {
		t.Helper()
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		eq(t, want, fi.Mode().Perm())
	}

	eq(t, 0, sh(t, script, key, "git"))
	logged, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(logged), "\n")
	for _, d := range []string{dir, git} {
		if !slices.Contains(lines, "777 "+d) {
			t.Fatalf("%s was not 777 before its chmod: %q", d, logged)
		}
	}
	mode(root, 0o755)

	for _, d := range []string{dir, git} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	eq(t, 0, sh(t, script, key, "git"))
	mode(dir, 0o777)
	mode(git, 0o777)
}

func TestAPurgeRemovesTheGitVolumeBeforeTheDirectory(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.f.Volume(gitVol, map[string]string{"qits.system.runner": target})
	fx.f.AnswerFor("volume-inspect", rootVol, 0, rootVol+"\n", "")
	fx.w.Remove(ctx, fx.d.Driver, key, deadline)
	if _, ok := fx.f.Volumes()[gitVol]; ok {
		t.Fatal("the git volume is gone")
	}
	rm, removal := -1, -1
	for i, c := range fx.f.Calls() {
		if len(c) > 2 && c[0] == "volume" && c[1] == "rm" && slices.Contains(c, gitVol) {
			rm = i
		}
		if slices.Equal(c, inKeeper(Remove, key)) {
			removal = i
		}
	}
	if rm < 0 || removal <= rm {
		t.Fatal(fx.f.Calls())
	}
	before := len(fx.execs())
	fx.w.Remove(ctx, fx.d.Driver, key, deadline)
	eq(t, before+1, len(fx.execs()))
	fx.noHelper(t)
}

// ---- qits-4386 part 4: helpers ----

func TestEachHelperCallHasItsOwnNameAndOneThatTimesOutIsRemovedInTheBackground(t *testing.T) {
	f := fakedocker.New()
	d := f.Docker(time.Second)
	h := NewHelpers(target, d, nil)
	a, b := h.Name("qits-system-runner-x-r1"), h.Name("qits-system-runner-x-r1")
	if a == b || !strings.HasPrefix(a, "qits-system-runner-x-r1-") || len(a) != len("qits-system-runner-x-r1-")+6 {
		t.Fatal(a, b)
	}
	f.Hang("run-rm", time.Second)
	f.Hang("rm", 300*time.Millisecond)
	done := make(chan string, 1)
	h.removed = func(name string, _ runner.DockerResult) { done <- name }
	start := time.Now()
	r := h.Run(context.Background(), h.Removed("img", a).Entrypoint("/bin/true").Build(), 30*time.Millisecond)
	if !r.TimedOut || time.Since(start) > 250*time.Millisecond {
		t.Fatalf("the caller is not held by the removal: %+v %v", r, time.Since(start))
	}
	select {
	case name := <-done:
		eq(t, a, name)
	case <-time.After(2 * time.Second):
		t.Fatal("never removed")
	}
	eq(t, []string{"rm", "-f", a}, f.CallsOf("rm")[0])
	eq(t, []string{"run", "--rm", "--name", a, "--label", "qits.system.runner=r1", "--entrypoint", "/bin/true", "img"}, f.CallsOf("run")[0])
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("not in time")
}

// SlotPolicyTest.theMountsLabelOfAReleaseLeaseGainsTheMountPolicyOnlyWhenItHasOne.
func TestTheMountsLabelOfAReleaseLeaseGainsTheMountPolicyOnlyWhenItHasOne(t *testing.T) {
	v := New("1a2b3c4d", settings.ExternalVolumes{})
	work := "qits-system-runner-work-rel-qrels-rr-1-1a2b3c4d"
	rel := Shape{Type: protocol.SlotRelease, WorkVolume: true}
	mp := protocol.MountGitReadOnly
	if v.MountsHash(rel, work, nil) == v.MountsHash(rel, work, &mp) {
		t.Fatal("one whose policy came is recreated")
	}
	git, err := v.WorkGit("rel-qrels-rr-1")
	if err != nil || git != "qits-system-runner-work-rel-qrels-rr-1-git-1a2b3c4d" {
		t.Fatal(git, err)
	}
	if v.IsWork(git) {
		t.Fatal("the git volume is never reported or purged as a work volume of its own")
	}
	if !v.IsWork(work) || !v.IsWork("qits-system-runner-work-ws-git-1a2b3c4d") {
		t.Fatal("a workspace's is")
	}
}

// ws-proof 2026-12-22 22:35Z: docker was already removing the --rm helper when
// the background rm came; that is the helper going, not a fault worth a WARN.
func TestAHelperDockerIsAlreadyRemovingIsNoWarning(t *testing.T) {
	for _, tc := range []struct {
		stderr string
		warns  bool
	}{
		{"Error response from daemon: removal of container %s is already in progress", false},
		{"Error response from daemon: No such container: %s", false},
		{"Error response from daemon: something else about %s", true},
	} {
		f := fakedocker.New()
		d := f.Docker(time.Second)
		var buf strings.Builder
		var mu sync.Mutex
		log := slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			return buf.Write(p)
		}), nil))
		h := NewHelpers(target, d, log)
		name := h.Name("qits-system-runner-first-run-r1")
		f.Hang("run-rm", time.Second)
		f.AnswerFor("rm", name, 1, "", fmt.Sprintf(tc.stderr, name))
		done := make(chan struct{})
		h.removed = func(string, runner.DockerResult) { close(done) }
		if r := h.Run(context.Background(), h.Removed("img", name).Entrypoint("/bin/true").Build(), 30*time.Millisecond); !r.TimedOut {
			t.Fatalf("%+v", r)
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("never removed")
		}
		mu.Lock()
		got := strings.Contains(buf.String(), "could not remove the helper")
		mu.Unlock()
		if got != tc.warns {
			t.Fatalf("%q: warned %v, want %v: %s", tc.stderr, got, tc.warns, buf.String())
		}
	}
}

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }

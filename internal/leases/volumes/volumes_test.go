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
)

type fixture struct {
	f     *fakedocker.Fake
	d     *runner.Docker
	w     *ReleaseWork
	image string
	mu    sync.Mutex
}

func newFixture(t *testing.T) *fixture {
	fx := &fixture{f: fakedocker.New(), image: selfImage}
	fx.d = fx.f.Docker(deadline)
	h := NewHelpers(target, fx.d, nil)
	h.Suffix = func() string { return "abc123" }
	fx.w = NewReleaseWork(fx.d, New(target, settings.ExternalVolumes{}), func() string {
		fx.mu.Lock()
		defer fx.mu.Unlock()
		return fx.image
	}, h, nil)
	return fx
}

func (fx *fixture) setImage(i string) { fx.mu.Lock(); fx.image = i; fx.mu.Unlock() }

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

func TestARequestVolumeIsBoundToItsDirectoryWhichAHelperMakesFirst(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.absent(work)
	fx.f.AnswerFor("volume-inspect", rootVol, 0, mountpoint+"\n", "")
	eq(t, rootVol, fx.w.Volume())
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
	eq(t, map[string]string{"qits.system.runner": target}, fx.f.Volumes()[rootVol])
	runs := fx.runs()
	eq(t, 2, len(runs))
	made, err := fx.d.Argv.HostRun(fx.w.MkdirSpec(selfImage, key, false))
	eq(t, rendered(t, fx, made, err), runs[0])
	mkdir := runs[0]
	eq(t, []string{"run", "--rm", "--name", "qits-system-runner-release-work-mkdir-r1-abc123", "--label", "qits.system.runner=r1",
		"-v", rootVol + ":/work", "--entrypoint", "/bin/sh", selfImage, "-c", Mkdir, "sh", key}, mkdir)
	bind := runs[1]
	eq(t, "type=volume,source="+work+",target=/v,volume-driver=local,volume-opt=type=none,volume-opt=o=bind,"+
		"volume-opt=device="+mountpoint+"/"+key+",volume-label=qits.system.runner=r1,volume-label=qits.system.runner.work-key="+key,
		bind[slices.Index(bind, "--mount")+1])
	eq(t, "/bin/true", bind[slices.Index(bind, "--entrypoint")+1])
	eq(t, "qits-system-runner-release-work-bind-r1-abc123", bind[slices.Index(bind, "--name")+1])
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
	if len(fx.runs()) != 0 || fx.w.Made(key) {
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
	if len(fx.runs()) != 0 || !fx.w.Made(key) {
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
	fx.f.Answer("run-rm", 1, "", "/work/"+key+" is a symlink")
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); !strings.Contains(why, "is a symlink") {
		t.Fatal(why)
	}
	fx.f.AnswerFor("run-rm", key, 0, "", "")
	fx.f.AnswerFor("run-rm", selfImage, 1, "", "invalid mount config")
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); !strings.Contains(why, "invalid mount config") {
		t.Fatal(why)
	}
}

func TestARootVolumeDockerCannotMakeFailsTheRequestVolume(t *testing.T) {
	fx := newFixture(t)
	fx.absent(work)
	fx.f.Answer("volume-create", 1, "", "no space left on device")
	if why := fx.w.Ensure(context.Background(), fx.d.Driver, key, deadline); !strings.Contains(why, "could not create") {
		t.Fatal(why)
	}
}

func TestAPurgedRequestsDirectoryIsRemovedByAHelperWhenTheReleaseWorkVolumeExists(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.absent(rootVol)
	fx.w.RemoveDirectory(ctx, key, deadline)
	if len(fx.runs()) != 0 {
		t.Fatal("no release work volume: nothing to remove")
	}
	fx.f.AnswerFor("volume-inspect", rootVol, 0, rootVol+"\n", "")
	fx.w.RemoveDirectory(ctx, key, deadline)
	rm := fx.runs()[len(fx.runs())-1]
	eq(t, []string{selfImage, "-c", Remove, "sh", key}, last(rm, 5))
	if !slices.Contains(rm, rootVol+":/work") {
		t.Fatal(rm)
	}
	eq(t, "qits-system-runner-release-work-remove-r1-"+key+"-abc123", rm[slices.Index(rm, "--name")+1])
	before := len(fx.runs())
	fx.w.RemoveDirectory(ctx, "Not_A_Key", deadline)
	fx.setImage("")
	fx.w.RemoveDirectory(ctx, key, deadline)
	eq(t, before, len(fx.runs()))
	fx.setImage(selfImage)
	fx.f.Answer("run-rm", 1, "", "busy")
	fx.w.RemoveDirectory(ctx, key, deadline)
	fx.f.AnswerFor("volume-inspect", rootVol, 1, "", "Cannot connect to the Docker daemon")
	fx.w.RemoveDirectory(ctx, key, deadline)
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

const listed = `{{.ID}}|{{.State}}|{{.Label "qits.system.runner.lease"}}`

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

func TestADirectoryIsNotMadeAgainWhileItsPurgeRunsAndThenFromNothing(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.f.AnswerFor("volume-inspect", rootVol, 0, rootVol+"\n", "")
	fx.f.AnswerFor("run-rm", key, 0, "", "")
	fx.f.Hang("run-rm+"+key, time.Second)
	fx.w.RemoveDirectory(ctx, key, 30*time.Millisecond)
	fx.f.Hang("run-rm+"+key, 0)
	waitFor(t, func() bool { return len(fx.f.CallsOf("rm")) == 1 })
	eq(t, []string{"rm", "-f", "qits-system-runner-release-work-remove-r1-" + key + "-abc123"}, fx.f.CallsOf("rm")[0])
	fx.requestVolumeAbsent()
	runs := len(fx.runs())

	fx.mounting("p1|running|")
	fx.args("p1", Remove, key)
	why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline)
	if !strings.Contains(why, "still purges") || !runner.DockerUnsettled(why) {
		t.Fatal(why)
	}
	if fx.w.Made(key) || len(fx.runs()) != runs {
		t.Fatal("nothing is made beside it")
	}
	if len(fx.f.CallsOf("rm")) != 1 {
		t.Fatal("and it is not cut off")
	}
	fx.mounting()
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); why != "" {
		t.Fatal(why)
	}
	made := fx.runs()[runs:]
	if !slices.Contains(made[0], Remove) || !slices.Contains(made[1], Mkdir) {
		t.Fatalf("what is left goes first: %v", made)
	}
}

func TestAPurgeThatWasCutOffIsFinishedFirst(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.requestVolumeAbsent()
	fx.mounting("p1|exited|")
	fx.args("p1", Remove, key)
	fx.f.AnswerFor("rm", "p1", 1, "", "removal of container p1 is already in progress")
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); !runner.DockerUnsettled(why) {
		t.Fatal(why)
	}
	if len(fx.runs()) != 0 {
		t.Fatal("nothing run")
	}
	fx.f.AnswerFor("rm", "p1", 0, "", "")
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); why != "" {
		t.Fatal(why)
	}
	if !slices.Contains(fx.runs()[0], Remove) || !slices.Contains(fx.runs()[1], Mkdir) {
		t.Fatal(fx.runs())
	}
}

func TestALeasesContainerOrAnotherRequestsHelperIsNeverTouched(t *testing.T) {
	fx := newFixture(t)
	fx.requestVolumeAbsent()
	fx.mounting("lease1|exited|8273c743", "p2|exited|", "m1|running|")
	fx.args("lease1", Remove, key)
	fx.args("p2", Remove, "rel-other-rr-2")
	fx.args("m1", Mkdir, key)
	if why := fx.w.Ensure(context.Background(), fx.d.Driver, key, deadline); why != "" {
		t.Fatal(why)
	}
	if len(fx.f.CallsOf("rm")) != 0 {
		t.Fatal(fx.f.Calls())
	}
	for _, r := range fx.runs() {
		if slices.Contains(r, Remove) {
			t.Fatal(r)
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

func TestARequestsGitVolumeIsBoundToItsGitDirectoryWhichTheHelperMakesFirstEveryTime(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.made(t)
	eq(t, []string{"sh", key}, last(fx.runs()[0], 2))
	before := len(fx.runs())
	fx.absent(gitVol)
	if why := fx.w.EnsureGit(ctx, fx.d.Driver, key, deadline); why != "" {
		t.Fatal(why)
	}
	runs := fx.runs()[before:]
	eq(t, 2, len(runs))
	want, err := fx.d.Argv.HostRun(fx.w.MkdirSpec(selfImage, key, true))
	eq(t, rendered(t, fx, want, err), runs[0])
	eq(t, []string{selfImage, "-c", Mkdir, "sh", key, "git"}, last(runs[0], 6))
	bind := runs[1]
	eq(t, "type=volume,source="+gitVol+",target=/v,volume-driver=local,volume-opt=type=none,volume-opt=o=bind,"+
		"volume-opt=device="+mountpoint+"/"+key+"/git,volume-label=qits.system.runner=r1,volume-label=qits.system.runner.work-key="+key,
		bind[slices.Index(bind, "--mount")+1])
	fx.f.AnswerFor("volume-inspect", gitVol, 0, gitVol+"|"+mountpoint+"/"+key+"/git\n", "")
	again := len(fx.runs())
	if why := fx.w.EnsureGit(ctx, fx.d.Driver, key, deadline); why != "" {
		t.Fatal(why)
	}
	eq(t, again+1, len(fx.runs()))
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
	fx.f.AnswerFor("run-rm", "git", 1, "", "/work/"+key+"/git is a symlink")
	if why := fx.w.EnsureGit(ctx, fx.d.Driver, key, deadline); !strings.Contains(why, "git is a symlink") {
		t.Fatal(why)
	}
	fx.f.AnswerFor("run-rm", "git", 0, "", "")
	fx.absent(gitVol)
	fx.f.AnswerFor("run-rm", selfImage, 1, "", "invalid mount config")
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

func TestAPurgeRemovesTheGitVolumeBeforeTheDirectory(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.f.Volume(gitVol, map[string]string{"qits.system.runner": target})
	fx.f.AnswerFor("volume-inspect", rootVol, 0, rootVol+"\n", "")
	fx.w.Remove(ctx, fx.d.Driver, key, deadline)
	if _, ok := fx.f.Volumes()[gitVol]; ok {
		t.Fatal("the git volume is gone")
	}
	rm, helper := -1, -1
	for i, c := range fx.f.Calls() {
		if len(c) > 2 && c[0] == "volume" && c[1] == "rm" && slices.Contains(c, gitVol) {
			rm = i
		}
		if c[0] == "run" && slices.Contains(c, Remove) {
			helper = i
		}
	}
	if rm < 0 || helper <= rm {
		t.Fatal(fx.f.Calls())
	}
	before := len(fx.runs())
	fx.w.Remove(ctx, fx.d.Driver, key, deadline)
	eq(t, before+1, len(fx.runs()))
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

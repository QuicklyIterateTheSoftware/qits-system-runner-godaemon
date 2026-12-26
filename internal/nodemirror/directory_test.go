package nodemirror_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
)

const oldVol = "qits-system-runner-mirror-state-r1"

func (f *fixture) prepares() [][]string { return f.runsWith(nodemirror.PrepareArg0) }

// qits-5400: the repositories are a directory of the host, so that a workspace can link them.
func TestTheMirrorsRepositoriesAreADirectoryOfTheHost(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()
	f.on(on())

	eq(t, map[string]string{"driver": "local", "type": "none", "o": "bind", "device": "/srv/qits/mirror/githost"}, f.fake.VolumeOptions(stateVol))
	made := f.prepares()
	truth(t, len(made) == 1, made)
	truth(t, contains(made[0], "/srv/qits:/srv/qits"), made[0])
	truth(t, !strings.Contains(strings.Join(made[0], " "), oldVol), "no volume of before to copy", made[0])
	calls := f.since(0)
	prepared := indexOf(calls, func(c []string) bool { return contains(c, nodemirror.PrepareArg0) })
	truth(t, prepared < indexOf(calls, func(c []string) bool { return c[0] == "create" }), calls)
}

func TestTheVolumeOfBeforeIsCopiedAndGoesOnceNothingMountsIt(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(oldVol, map[string]string{"qits.system.runner.mirror": "state"})
	f.mirrorAbsent()
	f.on(on())
	truth(t, contains(f.prepares()[0], oldVol+":/old:ro"), f.prepares()[0])
	there := func() bool { _, ok := f.fake.Volumes()[oldVol]; return ok }
	truth(t, there(), "kept until the mirror is healthy")

	f.mirrorIs(f.stamp(on(), gateway), "running", "starting")
	f.on(on())
	truth(t, there(), "kept until the mirror is healthy")

	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
	f.fake.AnswerFor("ps", "{{.Names}}", 0, "qits-system-runner-lease-l1-r1\n", "")
	f.on(on())
	truth(t, there(), "a release still reads it")

	f.fake.AnswerFor("ps", "{{.Names}}", 0, "", "")
	f.on(on())
	truth(t, !there())
	truth(t, len(f.prepares()) == 1, "a mirror that runs is left alone")
}

func TestAMirrorWithoutItsDirectoryIsNotMade(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()
	f.fake.AnswerFor("run", nodemirror.PrepareArg0, 1, "", "no space left on device")
	f.on(on())
	truth(t, len(f.fake.CallsOf("create")) == 0, f.fake.Calls())
}

// A reset would else be undone by the copy of the volume of before.
func TestAResetEmptiesTheDirectoryAndDropsTheVolumeOfBefore(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, nil)
	f.fake.Volume(oldVol, nil)
	f.mirrorAbsent()
	o := off()
	f.converge(&o, resets(1, 0, 0))
	for _, v := range []string{stateVol, oldVol} {
		_, there := f.fake.Volumes()[v]
		truth(t, !there, v)
	}
	truth(t, len(f.runsWith(nodemirror.EmptyArg0)) == 1, f.fake.Calls())
	eq(t, *resets(1, 0, 0), f.a.Applied())
}

// The scripts for real, with a directory of the test in place of the host's and no change of owner.
func TestTheScriptsMakeFillAndEmptyTheDirectory(t *testing.T) {
	root, old := t.TempDir(), t.TempDir()
	sh := func(script string) {
		t.Helper()
		script = strings.NewReplacer(nodemirror.HostRoot, root, nodemirror.OldTarget, old, "chown", ": chown").Replace(script)
		if out, err := exec.Command("/bin/sh", "-c", script).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	pack := filepath.Join(root, "mirror/githost/p1/a.git/pack")
	if err := os.MkdirAll(filepath.Join(old, "p1/a.git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "p1/a.git/pack"), []byte("old"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "mirror/.githost.part/broken"), 0o755); err != nil {
		t.Fatal(err)
	}
	sh(nodemirror.PrepareScript)
	got, err := os.ReadFile(pack)
	truth(t, err == nil && string(got) == "old", err)
	_, err = os.Stat(filepath.Join(root, "mirror/githost/broken"))
	truth(t, os.IsNotExist(err), "what a copy left that broke off is not taken over")
	for dir, mode := range map[string]os.FileMode{"mirror": 0o700, "workspaces": 0o700, "mirror/githost": 0o755} {
		info, err := os.Stat(filepath.Join(root, dir))
		if err != nil {
			t.Fatal(err)
		}
		eq(t, mode, info.Mode().Perm(), dir)
	}

	entries, _ := os.ReadDir(filepath.Join(root, "mirror"))
	truth(t, len(entries) == 2, "the repositories and the lock", entries)

	// What is there stays, and a workspace keeps what it linked.
	linked := filepath.Join(root, "workspaces/pack")
	if err := os.Link(pack, linked); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(old, "p1/a.git/pack")); err != nil {
		t.Fatal(err)
	}
	sh(nodemirror.PrepareScript)
	_, err = os.Stat(pack)
	truth(t, err == nil, "not filled again")
	sh(nodemirror.EmptyScript)
	_, err = os.Stat(filepath.Join(root, "mirror/githost"))
	truth(t, os.IsNotExist(err))
	got, err = os.ReadFile(linked)
	truth(t, err == nil && string(got) == "old", err)
}

// docker makes a volume it does not know: until the mirror was made anew, its volume of before is mounted.
func TestTheMirrorOfBeforeIsReadFromItsOwnVolumeUntilItIsReplaced(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(oldVol, nil)
	f.mirrorIs(staleStamp, "running", "healthy")
	f.fake.AnswerFor("image-inspect", mirrorImg, 1, "", "Error: No such image: "+mirrorImg)
	f.registry.answer = "not reachable" // so the replacement waits
	f.on(on())
	opened := f.opens()
	truth(t, len(opened) == 1 && contains(opened[0], oldVol+":"+nodemirror.OpenerTarget), opened)
	for _, c := range f.since(0) {
		truth(t, !strings.Contains(strings.Join(c, " "), stateVol+":"), "never mounted before it is made", c)
	}
}

// Healthy says that the mirror runs, not that it has its repositories.
func TestTheVolumeOfBeforeStaysWhileTheMirrorsGitIsNotReady(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(oldVol, nil)
	f.probe.answer("http://"+gateway+":47380/ready", refused)
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
	f.on(on())
	f.on(on())
	_, there := f.fake.Volumes()[oldVol]
	truth(t, there, f.probe.all())
}

func TestACopyThatTookTooLongIsNotTriedAgain(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(oldVol, nil)
	f.mirrorAbsent()
	f.fake.Hang("run-rm+"+nodemirror.PrepareArg0, time.Minute)
	f.on(on())
	f.fake.Hang("run-rm+"+nodemirror.PrepareArg0, 0)
	f.on(on())
	made := f.prepares()
	truth(t, len(made) == 2 && contains(made[0], oldVol+":/old:ro") && !contains(made[1], oldVol+":/old:ro"), made)
	truth(t, len(f.fake.CallsOf("create")) == 1, f.fake.Calls())
}

func TestAStoppedMirrorGetsItsDirectoryBackBeforeItStarts(t *testing.T) {
	f := newFixture(t)
	f.mirrorIs(f.stamp(on(), gateway), "exited", "")
	f.on(on())
	calls := f.since(0)
	made := indexOf(calls, func(c []string) bool { return contains(c, nodemirror.PrepareArg0) })
	truth(t, made >= 0 && made < indexOf(calls, is("start", mirrorName)), calls)
}

func TestNoMirrorRunsOnAVolumeThatIsNotTheDirectory(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, nil)
	f.fake.AnswerFor("volume-rm", stateVol, 1, "", "volume is in use")
	f.mirrorAbsent()
	f.on(on())
	truth(t, len(f.fake.CallsOf("create")) == 0, f.fake.Calls())
}

func TestAVolumeOfTheNameThatIsNotTheDirectoryIsMadeAnew(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, nil)
	f.mirrorAbsent()
	f.on(on())
	eq(t, "/srv/qits/mirror/githost", f.fake.VolumeOptions(stateVol)["device"])
	truth(t, len(f.fake.CallsOf("create")) == 1, f.fake.Calls())
}

// Helpers whose runner ended go on beside the next one's.
func TestHelpersAtOnceMakeOneWholeDirectory(t *testing.T) {
	root, old := t.TempDir(), t.TempDir()
	const files = 400
	for i := range files {
		if err := os.WriteFile(filepath.Join(old, fmt.Sprint(i)), make([]byte, 50_000), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script := strings.NewReplacer(nodemirror.HostRoot, root, nodemirror.OldTarget, old, "chown", ": chown").Replace(nodemirror.PrepareScript)
	var all []*exec.Cmd
	for range 4 {
		c := exec.Command("/bin/sh", "-c", script)
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		all = append(all, c)
		time.Sleep(15 * time.Millisecond)
	}
	for _, c := range all {
		truth(t, c.Wait() == nil, c.ProcessState)
	}
	got, _ := os.ReadDir(filepath.Join(root, "mirror/githost"))
	eq(t, files, len(got))
}

// Without room the mirror fills itself, for which it needs the room of the volume of before.
func TestWithoutRoomTheVolumeOfBeforeGoesBeforeGitIsReady(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(oldVol, nil)
	f.probe.answer("http://"+gateway+":47380/ready", refused)
	f.mirrorAbsent()
	f.fake.AnswerFor("run", nodemirror.PrepareArg0, 0, "no room to copy 2 KB, 1 KB are free: the mirror starts empty\n", "")
	f.on(on())
	f.mirrorIs(f.stamp(on(), gateway), "running", "starting")
	f.on(on())
	_, there := f.fake.Volumes()[oldVol]
	truth(t, !there)
}

func TestAStoppedMirrorIsStartedAlsoWhenTheHelperFails(t *testing.T) {
	f := newFixture(t)
	f.fake.AnswerFor("run", nodemirror.PrepareArg0, 125, "", "docker: no space left on device")
	f.mirrorIs(f.stamp(on(), gateway), "exited", "")
	f.on(on())
	truth(t, f.has("start", mirrorName), f.fake.Calls())
}

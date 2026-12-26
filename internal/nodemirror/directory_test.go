package nodemirror_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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
	for dir, mode := range map[string]os.FileMode{"": 0o711, "mirror": 0o700, "workspaces": 0o700, "mirror/githost": 0o755} {
		info, err := os.Stat(filepath.Join(root, dir))
		if err != nil {
			t.Fatal(err)
		}
		eq(t, mode, info.Mode().Perm(), dir)
	}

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

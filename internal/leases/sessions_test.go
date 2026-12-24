package leases

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
)

// qits-4739: a lease that names its project sees that project's session files alone.

const (
	project  = "0b7c1f0e-3f54-4f0e-9a55-0d5c2f6c9e11"
	sessions = "qits-system-runner-sessions-" + project + "-r1"
)

func sessionsFixture(t *testing.T, engine string) *fixture {
	t.Helper()
	fx := newFixture(t)
	fx.node.image(wsImage, wsNext, releaseImage)
	fx.node.script("version", 0, engine+"\n", "")
	fx.d.launcher.sessions.helpers.Suffix = func() string { return "a1b2c3" }
	return fx
}

func of4739(entry protocol.LeaseEntry, project string) protocol.LeaseEntry {
	entry.Spec.Project = &project
	return entry
}

// helperRuns is every run of the helper.
func (fx *fixture) helperRuns() [][]string {
	return fx.runsOf("qits-system-runner-session-files-r1-a1b2c3")
}

func TestALeaseWithAProjectMountsItsSessionVolumeOverTheSharedFiles(t *testing.T) {
	fx := sessionsFixture(t, "29.8.1")
	eq(t, protocol.LeaseRunning, fx.converge(of4739(workspace(l1, h1), project)).State)
	eq(t, map[string]string{"qits.system.runner": target, "qits.system.runner.project": project}, fx.fake.Volumes()[sessions])

	helper := fx.helperRuns()
	eq(t, 1, len(helper))
	eq(t, append([]string{"run", "--rm", "--name", "qits-system-runner-session-files-r1-a1b2c3",
		"--label", "qits.system.runner=r1", "--network", "none", "--user", "1000", "--entrypoint", "/bin/sh",
		"-v", dotClaude + ":/claude-home", "-v", sessions + ":/workspace", wsImage,
		"-c", SessionFilesScript, "qits-session-files"},
		".claude/", ".kimi-code/", ".gemini/", ".gemini/antigravity-cli/", ".cache/", ".claude/projects/", ".claude/file-history/", ".claude/paste-cache/",
		".claude/sessions/", ".claude/session-env/", ".claude/shell-snapshots/", ".claude/plans/", ".claude/debug/",
		".claude/todos/", ".claude/tasks/", ".claude/telemetry/", ".kimi-code/sessions/", ".kimi-code/logs/",
		".gemini/antigravity-cli/brain/", ".cache/claude-cli-nodejs/", ".claude/history.jsonl"), helper[0])

	create := fx.runsOf(lease(l1))
	eq(t, 1, len(create))
	home := slices.Index(create[0], dotClaude+":/claude-home")
	for _, f := range slots.SessionFiles {
		at := slices.Index(create[0], "type=volume,source="+sessions+",target=/claude-home/"+f.Path+",volume-subpath="+f.Path)
		if home < 0 || at < home {
			t.Fatal(f.Path, create[0])
		}
	}
	// the helper is done before the container is made
	calls := fx.fake.Joined()
	made := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "create ") })
	helped := slices.IndexFunc(calls, func(c string) bool { return strings.Contains(c, "session-files") })
	if helped < 0 || helped > made {
		t.Fatal(calls)
	}
	// converged again, it is the same container
	fx.fake.Reset()
	eq(t, protocol.LeaseRunning, fx.converge(of4739(workspace(l1, h1), project)).State)
	eq(t, 0, len(fx.runsOf(lease(l1))))
}

func TestALeaseWithoutAProjectIsMadeAsBefore(t *testing.T) {
	fx := sessionsFixture(t, "25.0.5")
	eq(t, protocol.LeaseRunning, fx.converge(workspace(l1, h1)).State)
	eq(t, mounts(work("ws-42")), fx.node.get(lease(l1)).labels[names.MountsLabel()])
	eq(t, 0, len(fx.helperRuns()))
	eq(t, 0, len(fx.fake.CallsOf("version")))
	if slices.Contains(fx.runsOf(lease(l1))[0], "--mount") {
		t.Fatal(fx.runsOf(lease(l1))[0])
	}
	if _, ok := fx.fake.Volumes()[sessions]; ok {
		t.Fatal("no session volume")
	}
}

func TestALeaseThatGainsAProjectIsMadeAgain(t *testing.T) {
	fx := sessionsFixture(t, "29.8.1")
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	seen, _, err := fx.d.containers.Inspect(context.Background(), lease(l1))
	if err != nil {
		t.Fatal(err)
	}
	if fx.d.launcher.Replaces(workspace(l1, h1), seen) {
		t.Fatal("a runner update alone replaces nothing")
	}
	entry := of4739(workspace(l1, h1), project)
	if !fx.d.launcher.Replaces(entry, seen) {
		t.Fatal("it would go on with the shared files")
	}
	eq(t, protocol.LeaseRunning, fx.converge(entry).State)
	eq(t, 1, len(fx.runsOf(lease(l1))))
}

func TestTheSessionFilesHelperRunsOncePerVolume(t *testing.T) {
	fx := sessionsFixture(t, "29.8.1")
	run := func(id, project string, want int) {
		t.Helper()
		if o := fx.converge(of4739(workspace(id, h1), project)); o.State != protocol.LeaseRunning {
			t.Fatal(detail(o))
		}
		fx.converge(ended(id))
		eq(t, want, len(fx.helperRuns()))
	}
	run(l1, project, 1)
	run(l2, project, 1)
	run(l1, "other", 2)
	run(l1, project, 2)
	// removed by hand: made again, and made ready again
	fx.fake.DropVolume(sessions)
	run(l1, project, 3)
	fx.fake.DropVolume(dotClaude)
	run(l1, project, 4)
	run(l1, project, 4)
	eq(t, 1, len(fx.fake.CallsOf("version")))
}

func TestASessionFilesHelperThatFailsFailsTheLeaseWithItsWords(t *testing.T) {
	fx := sessionsFixture(t, "29.8.1")
	fx.node.script("run-rm", 1, "", "/claude-home/.claude/projects is a symlink\n")
	o := fx.converge(of4739(workspace(l1, h1), project))
	eq(t, protocol.LeaseFailed, o.State)
	eq(t, "the session files of "+sessions+" could not be made ready (exit 1): /claude-home/.claude/projects is a symlink", detail(o))
	eq(t, 0, len(fx.runsOf(lease(l1))))
	fx.node.unscript("run-rm")
	eq(t, protocol.LeaseRunning, fx.converge(of4739(workspace(l1, h1), project)).State)
	eq(t, 2, len(fx.helperRuns()))
}

func TestAContainerDockerWouldNotMakeHasTheHelperRunAgain(t *testing.T) {
	fx := sessionsFixture(t, "29.8.1")
	fx.node.script("create", 1, "", "cannot access path\n")
	eq(t, protocol.LeaseFailed, fx.converge(of4739(workspace(l1, h1), project)).State)
	fx.node.unscript("create")
	eq(t, protocol.LeaseRunning, fx.converge(of4739(workspace(l1, h1), project)).State)
	eq(t, 2, len(fx.helperRuns()))
}

func TestAnOldDockerFailsTheLeaseAndKeepsTheContainerThatRuns(t *testing.T) {
	fx := sessionsFixture(t, "25.0.5")
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	for _, id := range []string{l1, l2} {
		o := fx.converge(of4739(workspace(id, h1), project))
		eq(t, protocol.LeaseFailed, o.State)
		if !strings.Contains(detail(o), "docker 25 cannot mount a volume subpath (26 or newer can)") {
			t.Fatal(detail(o))
		}
		eq(t, 0, len(fx.runsOf(lease(id))))
	}
	if c := fx.node.get(lease(l1)); c == nil || c.status != "running" {
		t.Fatal("it still runs")
	}
}

func TestADockerThatDoesNotSayItsVersionKeepsTheLeaseWaiting(t *testing.T) {
	fx := sessionsFixture(t, "")
	entry := of4739(workspace(l1, h1), project)
	o := fx.converge(entry)
	if o.State != protocol.LeaseStarting || !o.Silent || !strings.Contains(detail(o), "which version it is") {
		t.Fatalf("%+v %s", o, detail(o))
	}
	eq(t, 0, len(fx.runsOf(lease(l1))))
	fx.clock.add(SilentMax)
	eq(t, protocol.LeaseFailed, fx.converge(entry).State)
	fx.node.script("version", 0, "26.0.0\n", "")
	eq(t, protocol.LeaseRunning, fx.converge(entry).State)
}

func TestTheSessionVolumeOutlivesItsLeaseAndIsNoWorkVolume(t *testing.T) {
	fx := sessionsFixture(t, "29.8.1")
	entry := of4739(workspace(l1, h1), project)
	fx.apply(protocol.Estate{WorkVolumes: []string{"ws-42"}, Leases: []protocol.LeaseEntry{entry}})
	look, err := fx.d.Look(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	eq(t, []string{work("ws-42")}, look.Volumes)
	fx.apply(protocol.Estate{Leases: []protocol.LeaseEntry{ended(l1)}})
	fx.d.Remove(context.Background(), l1)
	if _, ok := fx.fake.Volumes()[sessions]; !ok {
		t.Fatal("the project's next lease needs it")
	}
}

// The script itself, in directories of the test's own.
func TestTheSessionFilesScriptMakesWhatIsMissingAndChangesNothing(t *testing.T) {
	home, volume := t.TempDir(), t.TempDir()
	script := strings.NewReplacer(slots.ClaudeHome+" "+names.WorkspaceTarget, home+" "+volume).Replace(SessionFilesScript)
	run := func() (string, error) {
		out, err := exec.Command("/bin/sh", append([]string{"-c", script, "qits-session-files"}, sessionEntries()...)...).CombinedOutput()
		return string(out), err
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(home, ".claude/projects/-workspace"), 0o755))
	must(os.WriteFile(filepath.Join(home, ".claude/history.jsonl"), []byte("kept\n"), 0o644))
	for range 2 {
		if out, err := run(); err != nil || out != "" {
			t.Fatal(out, err)
		}
	}
	for _, root := range []string{home, volume} {
		// the parent that a new credential volume does not have yet
		if info, err := os.Lstat(filepath.Join(root, ".cache")); err != nil || !info.IsDir() {
			t.Fatal(root, err)
		}
		for _, f := range slots.SessionFiles {
			info, err := os.Lstat(filepath.Join(root, f.Path))
			must(err)
			if info.IsDir() == f.File || !f.File && !info.IsDir() {
				t.Fatal(root, f.Path, info.Mode())
			}
		}
	}
	kept, err := os.ReadFile(filepath.Join(home, ".claude/history.jsonl"))
	must(err)
	eq(t, "kept\n", string(kept))
	info, err := os.Stat(filepath.Join(home, ".claude/projects"))
	must(err)
	eq(t, os.FileMode(0o755), info.Mode().Perm())
	if _, err := os.Stat(filepath.Join(home, ".claude/projects/-workspace")); err != nil {
		t.Fatal(err)
	}

	must(os.Remove(filepath.Join(home, ".claude/todos")))
	must(os.Symlink(volume, filepath.Join(home, ".claude/todos")))
	if out, err := run(); err == nil || !strings.Contains(out, ".claude/todos is a symlink") {
		t.Fatal(out, err)
	}
	must(os.Remove(filepath.Join(home, ".claude/todos")))
	must(os.WriteFile(filepath.Join(home, ".claude/todos"), nil, 0o644))
	if out, err := run(); err == nil || !strings.Contains(out, "could not make the directory") {
		t.Fatal(out, err)
	}
}

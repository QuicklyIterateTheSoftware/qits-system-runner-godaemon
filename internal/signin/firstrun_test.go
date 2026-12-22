package signin

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/testexec"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// ClaudeFirstRunTest: the argv and the generated jq programs exactly, the
// check-then-merge order, and the script itself run verbatim by bash with jq,
// CLAUDE_CONFIG_DIR pointed at a temp directory.

func TestTheCheckProgramAsksForEveryKeyOfItsFile(t *testing.T) {
	want := `[(getpath(["hasCompletedOnboarding"]) == true),` +
		` (getpath(["lastOnboardingVersion"]) != null),` +
		` (getpath(["remoteDialogSeen"]) == true),` +
		` (getpath(["fullscreenUpsellSeenCount"]) != null),` +
		` (getpath(["passesUpsellSeenCount"]) != null),` +
		` (getpath(["hasSeenAutoModeEntryWarning"]) == true),` +
		` (getpath(["hasSeenTasksHint"]) == true),` +
		` (getpath(["projects","/workspace","hasTrustDialogAccepted"]) == true)]` +
		` | all`
	if got := CheckProgram(FirstRunConfig); got != want {
		t.Fatalf("check:\n%s\n%s", want, got)
	}
	merge := `reduce ([["skipDangerousModePermissionPrompt"], true], [["tui"], "fullscreen"],` +
		` [["theme"], "dark"]) as [$p, $x]` +
		` (.; if getpath($p) == null or ($x == true and getpath($p) == false)` +
		` then setpath($p; $x) else . end)`
	if got := MergeProgram(FirstRunSettings); got != merge {
		t.Fatalf("merge:\n%s\n%s", merge, got)
	}
	if !strings.Contains(MergeProgram(FirstRunConfig), `[["lastOnboardingVersion"], $v]`) {
		t.Fatal("the version is the CLI's, read in the container")
	}
	if FirstRunConfig != "/claude-home/.claude/.claude.json" || FirstRunSettings != "/claude-home/.claude/settings.json" {
		t.Fatal(FirstRunConfig, FirstRunSettings)
	}
}

func TestItRunsTheProbeImageAsUID1000UnderAHelperNameOfItsOwnAndChecksBeforeItMerges(t *testing.T) {
	n := newNode(settings.ExternalVolumes{})
	f := NewFirstRun(n.docker, n.helpers, n.volumes, n.names.FirstRun())
	spec, err := f.Spec(testImage, FirstRunApply)
	if err != nil {
		t.Fatal(err)
	}
	argv, _ := n.docker.Argv.HostRun(spec)
	eqStrings(t, "argv", []string{"docker", "run", "--rm", "--name", firstRunBox, "--label", owner, "--user", "1000",
		"--entrypoint", "bash", "-v", dotClaude + ":/claude-home", "-e", "HOME=/claude-home", "-e",
		"CLAUDE_CONFIG_DIR=/claude-home/.claude", testImage, "-c", FirstRunScript, "qits-first-run", "apply"}, argv)

	if !f.Ensure(context.Background(), testImage).OK() {
		t.Fatal("present: nothing to merge")
	}
	eqStrings(t, "check only", []string{"check"}, n.lastArgs())

	n.answerFor("run", "check", 1, "", "")
	n.answerFor("run", "apply", 0, "", "")
	if !f.Ensure(context.Background(), testImage).OK() {
		t.Fatal("merged")
	}
	eqStrings(t, "check, then apply", []string{"check", "check", "apply"}, n.lastArgs())
	if len(n.fake.CallsOf("rm")) != 0 {
		t.Fatal("a name of its own per call: nothing to remove first")
	}
}

func TestAnEnsureUnderWayIsJoinedForTheSameImage(t *testing.T) {
	n := newNode(settings.ExternalVolumes{})
	f := NewFirstRun(n.docker, n.helpers, n.volumes, n.names.FirstRun())
	n.fake.Hang("run-rm", 200*time.Millisecond)
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !f.Ensure(context.Background(), testImage).OK() {
				t.Error("not ok")
			}
		}()
	}
	wg.Wait()
	if got := len(n.runs()); got > 2 {
		t.Fatalf("three callers, at most two flights (one may arrive after the first ended): %d runs", got)
	}
}

func TestATimedOutHelperIsRemovedInTheBackground(t *testing.T) {
	n := newNode(settings.ExternalVolumes{})
	n.docker.Deadline = 50 * time.Millisecond
	f := NewFirstRun(n.docker, n.helpers, n.volumes, n.names.FirstRun())
	n.fake.Hang("run-rm", time.Second)
	r := f.Ensure(context.Background(), testImage)
	if r.OK() || !r.TimedOut {
		t.Fatalf("%+v", r)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, c := range n.fake.CallsOf("rm") {
			if contains(c, firstRunBox) {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no rm -f of %s: %q", firstRunBox, n.fake.Joined())
}

// --- the script, run --------------------------------------------------------------------------

func needs(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("needs " + tool)
		}
	}
}

// firstRunScript runs FirstRunScript verbatim as bash -c does in the
// container, CLAUDE_CONFIG_DIR at home/.claude unless withConfigDir is false.
func runFirstRunScript(t *testing.T, home, bin, mode string, withConfigDir bool) (int, string) {
	t.Helper()
	cmd := exec.Command("bash", "-c", FirstRunScript, "qits-first-run", mode)
	cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + home}
	if withConfigDir {
		cmd.Env = append(cmd.Env, "CLAUDE_CONFIG_DIR="+filepath.Join(home, ".claude"))
	}
	out, err := cmd.CombinedOutput()
	return exitCode(err), string(out)
}

func fakeClaude(t *testing.T, dir, version string) string {
	t.Helper()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\nexit 127\n"
	if version != "" {
		body = "#!/bin/sh\necho '" + version + "'\n"
	}
	if err := testexec.Write(filepath.Join(bin, "claude"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func jq(t *testing.T, file, filter string) string {
	t.Helper()
	out, err := exec.Command("jq", "-c", filter, file).Output()
	if err != nil {
		t.Fatalf("jq %s: %v", filter, err)
	}
	return strings.TrimSpace(string(out))
}

func TestTheScriptWritesOnlyMissingKeysAndOpenFlagsAndKeepsEveryOtherValue(t *testing.T) {
	needs(t, "bash", "jq")
	dir := t.TempDir()
	home := filepath.Join(dir, "claude-home")
	config := filepath.Join(home, ".claude", ".claude.json")
	_ = os.MkdirAll(filepath.Dir(config), 0o755)
	_ = os.WriteFile(config, []byte(`{"hasCompletedOnboarding": false, "theme": "keep", "oauthAccount": {"a": 1},`+
		` "projects": {"/workspace": {"allowedTools": ["x"]}, "/other": {}}, "fullscreenUpsellSeenCount": null}`), 0o600)
	bin := fakeClaude(t, dir, "2.1.300 (Claude Code)")

	if code, _ := runFirstRunScript(t, home, bin, "check", true); code != 1 {
		t.Fatalf("keys are missing: %d", code)
	}
	if code, out := runFirstRunScript(t, home, bin, "apply", true); code != 0 {
		t.Fatal(out)
	}
	if code, _ := runFirstRunScript(t, home, bin, "check", true); code != 0 {
		t.Fatal("present after the merge")
	}
	for filter, want := range map[string]string{
		".hasCompletedOnboarding":              "true",
		".theme":                               `"keep"`,
		".oauthAccount":                        `{"a":1}`,
		`.projects["/workspace"].allowedTools`: `["x"]`,
		`.projects["/workspace"].hasTrustDialogAccepted`: "true",
		`.projects["/other"]`:                            "{}",
		".lastOnboardingVersion":                         `"2.1.300"`,
		".fullscreenUpsellSeenCount":                     "3",
		".passesUpsellSeenCount":                         "3",
		".remoteDialogSeen":                              "true",
		".hasSeenAutoModeEntryWarning":                   "true",
		".hasSeenTasksHint":                              "true",
	} {
		if got := jq(t, config, filter); got != want {
			t.Errorf("%s: want %s, got %s", filter, want, got)
		}
	}
	settingsFile := filepath.Join(home, ".claude", "settings.json")
	for filter, want := range map[string]string{
		".skipDangerousModePermissionPrompt": "true", ".tui": `"fullscreen"`, ".theme": `"dark"`,
	} {
		if got := jq(t, settingsFile, filter); got != want {
			t.Errorf("%s: want %s, got %s", filter, want, got)
		}
	}
	if st, _ := os.Stat(settingsFile); st.Mode().Perm() != 0o644 {
		t.Fatalf("created 644: %v", st.Mode())
	}
	before, _ := os.ReadFile(config)
	if code, _ := runFirstRunScript(t, home, bin, "apply", true); code != 0 {
		t.Fatal("second apply")
	}
	if after, _ := os.ReadFile(config); string(after) != string(before) {
		t.Fatal("a second merge changes nothing")
	}
}

func TestTheScriptCreatesTheFilesWhenMissingAndFallsBackToTheKnownVersion(t *testing.T) {
	needs(t, "bash", "jq")
	dir := t.TempDir()
	home := filepath.Join(dir, "claude-home")
	_ = os.MkdirAll(home, 0o755)
	bin := fakeClaude(t, dir, "")
	if code, out := runFirstRunScript(t, home, bin, "apply", true); code != 0 {
		t.Fatal(out)
	}
	config := filepath.Join(home, ".claude", ".claude.json")
	if st, _ := os.Stat(config); st.Mode().Perm() != 0o600 {
		t.Fatalf("600: %v", st.Mode())
	}
	if got := jq(t, config, ".lastOnboardingVersion"); got != `"`+FallbackVersion+`"` {
		t.Fatal(got)
	}
	if got := jq(t, config, ".hasCompletedOnboarding"); got != "true" {
		t.Fatal(got)
	}
}

func TestTheScriptNeverSpellsTheCredentialVolumePath(t *testing.T) {
	if strings.Contains(FirstRunScript, "/claude-home") {
		t.Fatal(FirstRunScript)
	}
}

func TestTheScriptRefusesWithoutConfigDirAndTouchesNothing(t *testing.T) {
	needs(t, "bash", "jq")
	dir := t.TempDir()
	home := filepath.Join(dir, "claude-home")
	_ = os.MkdirAll(home, 0o755)
	bin := fakeClaude(t, dir, "2.1.300 (Claude Code)")
	code, out := runFirstRunScript(t, home, bin, "apply", false)
	if code == 0 || !strings.Contains(out, "CLAUDE_CONFIG_DIR is not set") {
		t.Fatalf("%d %s", code, out)
	}
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Fatal("nothing was created under home")
	}
}

func TestAFileJqCannotReadIsLeftAsItIsAndTheMergeFails(t *testing.T) {
	needs(t, "bash", "jq")
	dir := t.TempDir()
	home := filepath.Join(dir, "claude-home")
	config := filepath.Join(home, ".claude", ".claude.json")
	_ = os.MkdirAll(filepath.Dir(config), 0o755)
	_ = os.WriteFile(config, []byte("{not json"), 0o600)
	code, out := runFirstRunScript(t, home, fakeClaude(t, dir, "2.1.283 (Claude Code)"), "apply", true)
	if code != 1 || !strings.Contains(out, "is not JSON jq can read") {
		t.Fatalf("%d %s", code, out)
	}
	if b, _ := os.ReadFile(config); string(b) != "{not json" {
		t.Fatal(string(b))
	}
}

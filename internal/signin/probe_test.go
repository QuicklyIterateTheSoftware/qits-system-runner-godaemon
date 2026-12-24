package signin

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// LoginProbeTest: the two argvs exactly, PRESENT, ABSENT and UNKNOWN, the
// mounted volume named in every answer, and the probe image pulled when it is
// not on the node.

var probeNow = time.Date(2026, 10, 23, 7, 38, 19, 0, time.UTC)

const probeChecked = "2026-10-23T07:38:19Z"

type probeFixture struct {
	*node
	p      *Probe
	mu     sync.Mutex
	pulled []string
}

func newProbe(t *testing.T, external settings.ExternalVolumes) *probeFixture {
	n := newNode(external)
	return &probeFixture{node: n, p: n.probe(nil, probeNow)}
}

func (f *probeFixture) pull(_ context.Context, image string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulled = append(f.pulled, image)
	return ""
}

func (f *probeFixture) probe(image string) protocol.LoginState {
	return f.p.Probe(context.Background(), image, f.pull)
}

func (f *probeFixture) claudeSays(code int, out string) {
	f.answerFor("run", "status", code, out+"\n", "")
}
func (f *probeFixture) kimiExits(code int) { f.answerFor("run", KimiCheck, code, "", "") }
func (f *probeFixture) agyExits(code int)  { f.answerFor("run", AgyCheck, code, "", "") }

func login(claude, kimi, agy protocol.LoginPresence, volume string) protocol.LoginState {
	checked := probeChecked
	return protocol.LoginState{Claude: claude, Kimi: kimi, Agy: agy, CheckedAt: &checked, Volume: &volume}
}

func sameState(t *testing.T, want, got protocol.LoginState) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("want %v %v %v %v %v, got %v %v %v %v %v", want.Claude, want.Kimi, want.Agy, *want.CheckedAt, *want.Volume,
			got.Claude, got.Kimi, got.Agy, deref(got.CheckedAt), deref(got.Volume))
	}
}

func deref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

func TestTheProbesRunTheProbeImageAgainstTheCredentialVolumeExactly(t *testing.T) {
	f := newProbe(t, settings.ExternalVolumes{})
	f.claudeSays(0, `{"loggedIn": true}`)
	f.kimiExits(0)
	f.agyExits(0)
	f.probe(testImage)
	runs := f.runs()
	if len(runs) != 4 {
		t.Fatalf("%q", runs)
	}
	eqStrings(t, "claude", []string{"run", "--rm", "--name", probeBox, "--label", owner, "--user", "1000",
		"--entrypoint", "claude", "-v", dotClaude + ":/claude-home", "-e", "HOME=/claude-home", "-e",
		"CLAUDE_CONFIG_DIR=/claude-home/.claude", testImage, "auth", "status"}, runs[0])
	eqStrings(t, "first run", []string{"run", "--rm", "--name", firstRunBox, "--label", owner, "--user", "1000",
		"--entrypoint", "bash", "-v", dotClaude + ":/claude-home", "-e", "HOME=/claude-home", "-e",
		"CLAUDE_CONFIG_DIR=/claude-home/.claude", testImage, "-c", FirstRunScript, "qits-first-run", "check"}, runs[1])
	eqStrings(t, "kimi", []string{"run", "--rm", "--name", probeBox, "--label", owner, "--user", "1000",
		"--entrypoint", "bash", "-v", dotClaude + ":/claude-home", "-e", "KIMI_CODE_HOME=/claude-home/.kimi-code",
		testImage, "-c", `test -f "$KIMI_CODE_HOME/credentials" || test -f "$KIMI_CODE_HOME/credentials/kimi-code.json"`}, runs[2])
	eqStrings(t, "agy", []string{"run", "--rm", "--name", probeBox, "--label", owner, "--user", "1000",
		"--entrypoint", "bash", "-v", dotClaude + ":/claude-home", "-e", "HOME=/claude-home",
		testImage, "-c", `test -f "$HOME/.gemini/antigravity-cli/antigravity-oauth-token"`}, runs[3])
	if got := f.fake.Volumes()[dotClaude]; !reflect.DeepEqual(got, map[string]string{"qits.system.runner": "r1"}) {
		t.Fatalf("the credential volume is made labelled before a probe mounts it: %v", got)
	}
	if len(f.pulled) != 0 {
		t.Fatal("the image is here: no pull")
	}
}

func TestLoggedInIsPresentAndCarriesTheVolume(t *testing.T) {
	f := newProbe(t, settings.ExternalVolumes{})
	f.claudeSays(0, `{"loggedIn": true, "authMethod": "claude.ai"}`)
	f.kimiExits(0)
	f.agyExits(0)
	sameState(t, login(protocol.LoginPresent, protocol.LoginPresent, protocol.LoginPresent, dotClaude), f.probe(testImage))
}

func TestLoggedInFalseIsAbsentWhateverTheExitCodeAndNoKimiCredentialIsAbsent(t *testing.T) {
	f := newProbe(t, settings.ExternalVolumes{})
	f.claudeSays(1, "{\n  \"loggedIn\": false\n}")
	f.kimiExits(1)
	f.agyExits(1)
	sameState(t, login(protocol.LoginAbsent, protocol.LoginAbsent, protocol.LoginAbsent, dotClaude), f.probe(testImage))
}

func TestARunThatNeverReachedTheCliIsUnknownNotAbsent(t *testing.T) {
	f := newProbe(t, settings.ExternalVolumes{})
	f.answerFor("run", "status", 125, "", "docker: Error response from daemon: no space left")
	f.answerFor("run", KimiCheck, 127, "", `exec: "bash": not found`)
	f.answerFor("run", AgyCheck, 127, "", `exec: "bash": not found`)
	sameState(t, login(protocol.LoginUnknown, protocol.LoginUnknown, protocol.LoginUnknown, dotClaude), f.probe(testImage))
}

func TestAnAbsentProbeImageIsPulledFirstAndThenProbed(t *testing.T) {
	f := newProbe(t, settings.ExternalVolumes{})
	f.answerFor("image-inspect", testImage, 1, "", "Error: No such image: "+testImage)
	f.claudeSays(0, `{"loggedIn": true}`)
	f.kimiExits(1)
	f.agyExits(0)
	sameState(t, login(protocol.LoginPresent, protocol.LoginAbsent, protocol.LoginPresent, dotClaude), f.probe(testImage))
	eqStrings(t, "pulled", []string{testImage}, f.pulled)
	if len(f.runs()) != 4 {
		t.Fatal("claude, its first-run keys, kimi, agy")
	}
}

func TestAPullThatFailsOrNoProbeImageIsUnknownAndRunsNothing(t *testing.T) {
	f := newProbe(t, settings.ExternalVolumes{})
	f.answerFor("image-inspect", testImage, 1, "", "Error: No such image: "+testImage)
	refused := func(context.Context, string) string { return "unauthorized" }
	sameState(t, login(protocol.LoginUnknown, protocol.LoginUnknown, protocol.LoginUnknown, dotClaude), f.p.Probe(context.Background(), testImage, refused))
	sameState(t, login(protocol.LoginUnknown, protocol.LoginUnknown, protocol.LoginUnknown, dotClaude), f.probe(""))
	if len(f.runs()) != 0 {
		t.Fatalf("%q", f.fake.Joined())
	}
	f.logs.any(t, "INFO", "the host named no probe image")
	f.logs.any(t, "WARN", "could not pull "+testImage+": unauthorized")
}

func TestAnExternalCredentialVolumeIsMountedAndNamedAndNeverCreated(t *testing.T) {
	f := newProbe(t, settings.ExternalVolumes{Credential: "qits_shared_dot_claude"})
	f.answerFor("volume-inspect", "qits_shared_dot_claude", 0, "qits_shared_dot_claude\n", "")
	f.claudeSays(0, `{"loggedIn": true}`)
	f.kimiExits(0)
	f.agyExits(0)
	state := f.probe(testImage)
	if *state.Volume != "qits_shared_dot_claude" || state.Claude != protocol.LoginPresent || state.Agy != protocol.LoginPresent {
		t.Fatal(state)
	}
	if !contains(f.runs()[0], "qits_shared_dot_claude:/claude-home") {
		t.Fatal(f.runs()[0])
	}
	if _, made := f.fake.Volumes()["qits_shared_dot_claude"]; made {
		t.Fatal("never created")
	}
	f.answerFor("volume-inspect", "qits_shared_dot_claude", 1, "", "Error: No such volume")
	sameState(t, login(protocol.LoginUnknown, protocol.LoginUnknown, protocol.LoginUnknown, "qits_shared_dot_claude"), f.probe(testImage))
}

func TestALoginWithoutItsFirstRunKeysHasThemMergedInAndIsPresentOnceTheyAre(t *testing.T) {
	f := newProbe(t, settings.ExternalVolumes{})
	f.claudeSays(0, `{"loggedIn": true}`)
	f.kimiExits(0)
	f.agyExits(0)
	f.answerFor("run", "check", 1, "", "")
	f.answerFor("run", "apply", 0, "", "")
	sameState(t, login(protocol.LoginPresent, protocol.LoginPresent, protocol.LoginPresent, dotClaude), f.probe(testImage))
	eqStrings(t, "runs", []string{"status", "check", "apply", KimiCheck, AgyCheck}, f.lastArgs())
}

func TestALoginWhoseKeysCannotBeWrittenIsAbsentAndADockerFaultThereIsUnknown(t *testing.T) {
	f := newProbe(t, settings.ExternalVolumes{})
	f.claudeSays(0, `{"loggedIn": true}`)
	f.kimiExits(0)
	f.answerFor("run", "check", 1, "", "")
	f.answerFor("run", "apply", 1, "", "qits-first-run: the first-run keys are still missing")
	if got := f.probe(testImage).Claude; got != protocol.LoginAbsent {
		t.Fatal(got)
	}
	f.answerFor("run", "apply", 125, "", "docker: Error response from daemon: no space left")
	if got := f.probe(testImage).Claude; got != protocol.LoginUnknown {
		t.Fatal(got)
	}
}

// qits-2088: the onboarding keys are not login state, so a signed-out volume gets them too.
func TestASignedOutCliHasItsKeysMergedInAndStillReadsAbsentWhateverTheMergeDid(t *testing.T) {
	f := newProbe(t, settings.ExternalVolumes{})
	f.claudeSays(1, `{"loggedIn": false}`)
	f.kimiExits(1)
	f.agyExits(1)
	f.answerFor("run", "check", 1, "", "")
	f.answerFor("run", "apply", 0, "", "")
	sameState(t, login(protocol.LoginAbsent, protocol.LoginAbsent, protocol.LoginAbsent, dotClaude), f.probe(testImage))
	eqStrings(t, "runs", []string{"status", "check", "apply", KimiCheck, AgyCheck}, f.lastArgs())
	f.answerFor("run", "apply", 125, "", "docker: Error response from daemon: no space left")
	if got := f.probe(testImage).Claude; got != protocol.LoginAbsent {
		t.Fatal("a failed merge never turns a signed-out CLI into UNKNOWN")
	}
}

func TestACliThatNeverAnsweredHasNoKeysWritten(t *testing.T) {
	f := newProbe(t, settings.ExternalVolumes{})
	f.answerFor("run", "status", 125, "", "docker: Error response from daemon: no space left")
	f.kimiExits(1)
	f.agyExits(1)
	f.probe(testImage)
	eqStrings(t, "runs", []string{"status", KimiCheck, AgyCheck}, f.lastArgs())
}

// --- the login held by qits-egress (qits-2665) --------------------------------------------------

func newProbeHandingOver(t *testing.T, door *fakeDoor) *probeFixture {
	n := newNode(settings.ExternalVolumes{})
	return &probeFixture{node: n, p: n.probe(n.handOver(door, probeNow), probeNow)}
}

func TestWithThePlaceholderOnTheVolumeAHeldLoginWithNoRefreshErrorIsPresent(t *testing.T) {
	door := newFakeDoor()
	f := newProbeHandingOver(t, door)
	f.answerFor("run", "read", 0, readOutput(placeholderLogin), "")
	f.kimiExits(0)
	f.agyExits(0)
	sameState(t, login(protocol.LoginPresent, protocol.LoginPresent, protocol.LoginPresent, dotClaude), f.probe(testImage))
	if door.gets != 1 || len(door.puts) != 0 {
		t.Fatal("a placeholder is never handed over", door.gets, len(door.puts))
	}
	if contains(f.lastArgs(), "status") {
		t.Fatal("auth status says yes to a placeholder whatever qits-egress holds: not asked")
	}
	if !contains(f.lastArgs(), "check") {
		t.Fatal("the first-run keys are still made sure of")
	}
}

func TestWithThePlaceholderOnTheVolumeNothingHeldIsAbsent(t *testing.T) {
	door := newFakeDoor()
	door.getBody = notHeldBody
	f := newProbeHandingOver(t, door)
	f.answerFor("run", "read", 0, readOutput(placeholderLogin), "")
	f.kimiExits(0)
	if got := f.probe(testImage).Claude; got != protocol.LoginAbsent {
		t.Fatal(got)
	}
}

func TestWithThePlaceholderOnTheVolumeARefreshErrorIsAbsentAndAnUnreachableEgressUnknown(t *testing.T) {
	door := newFakeDoor()
	door.getBody = heldBody("invalid_grant: refresh token revoked")
	f := newProbeHandingOver(t, door)
	f.answerFor("run", "read", 0, readOutput(placeholderLogin), "")
	f.kimiExits(0)
	if got := f.probe(testImage).Claude; got != protocol.LoginAbsent {
		t.Fatal(got)
	}
	door.getStatus = 503
	if got := f.probe(testImage).Claude; got != protocol.LoginUnknown {
		t.Fatal("qits-egress not answering is no reason to sign in again")
	}
}

func TestARealLoginIsHandedOverOnTheProbeTickAndThenReadsQitsEgresssState(t *testing.T) {
	door := newFakeDoor()
	f := newProbeHandingOver(t, door)
	f.answerFor("run", "read", 0, readOutput(realLogin), "")
	f.kimiExits(0)
	if got := f.probe(testImage).Claude; got != protocol.LoginPresent {
		t.Fatal(got)
	}
	eqStrings(t, "modes", []string{"adopt"}, door.modes())
	eqStrings(t, "runs", []string{"read", "read", "write", "check", KimiCheck, AgyCheck}, f.lastArgs())
}

func TestALoginTheGuardHoldsBackIsStillProbedWithAuthStatus(t *testing.T) {
	door := newFakeDoor()
	f := newProbeHandingOver(t, door)
	f.answerFor("run", "read", 0, readOutput(realLogin), "")
	f.answerFor("ps", PsFormat, 0, "c0ffee000001 running qits-workspace-old\n", "")
	f.claudeSays(0, `{"loggedIn": true}`)
	f.kimiExits(0)
	if got := f.probe(testImage).Claude; got != protocol.LoginPresent {
		t.Fatal(got)
	}
	if len(door.puts) != 0 || door.gets != 0 {
		t.Fatal(door.puts, door.gets)
	}
	eqStrings(t, "runs", []string{"read", "status", "check", KimiCheck, AgyCheck}, f.lastArgs())
}

func TestTheReadingsAreTheWorkspacesRunners(t *testing.T) {
	r := func(code int, out string, timedOut bool) runner.DockerResult {
		return runner.DockerResult{ExitCode: code, Stdout: out, TimedOut: timedOut}
	}
	for _, c := range []struct {
		got, want protocol.LoginPresence
	}{
		{Claude(r(0, `{"loggedIn":true}`, false)), protocol.LoginPresent},
		{Claude(r(1, `{"loggedIn": false}`, false)), protocol.LoginAbsent},
		{Claude(r(0, "", false)), protocol.LoginPresent},
		{Claude(r(1, "", false)), protocol.LoginAbsent},
		{Claude(r(125, "", false)), protocol.LoginUnknown},
		{Claude(r(0, `{"loggedIn":true}`, true)), protocol.LoginUnknown},
		{Kimi(r(126, "", false)), protocol.LoginUnknown},
		{Kimi(r(-1, "", false)), protocol.LoginUnknown},
		{Agy(r(0, "", false)), protocol.LoginPresent},
		{Agy(r(1, "", false)), protocol.LoginAbsent},
		{Agy(r(125, "", false)), protocol.LoginUnknown},
		{Agy(r(0, "", true)), protocol.LoginUnknown},
	} {
		if c.got != c.want {
			t.Errorf("want %s, got %s", c.want, c.got)
		}
	}
}

func TestJavaInstantSpellsTheFractionAsJavaDoes(t *testing.T) {
	base := time.Date(2026, 10, 23, 7, 38, 19, 0, time.UTC)
	for nanos, want := range map[int]string{
		0: "2026-10-23T07:38:19Z", 120_000_000: "2026-10-23T07:38:19.120Z",
		123_456_000: "2026-10-23T07:38:19.123456Z", 123_456_789: "2026-10-23T07:38:19.123456789Z",
	} {
		if got := JavaInstant(base.Add(time.Duration(nanos))); got != want {
			t.Errorf("%d: %s", nanos, got)
		}
	}
}

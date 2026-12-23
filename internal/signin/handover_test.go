package signin

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// ClaudeHandOverTest: the guard (hooked image and trust anchor, for every
// container mounting the credential volume), adopt then rewrite, 409
// rewriting too, a refused PUT leaving the file alone, the refresh race, and
// no token ever in a log line or a written argv.

var handOverNow = time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)

const (
	realAccess  = "sk-ant-oat01-THE-REAL-ACCESS-TOKEN"
	realRefresh = "sk-ant-ort01-THE-REAL-REFRESH-TOKEN"
	labelFormat = `{{index .Config.Labels "eu.wohlben.qits.egress-hook"}}`

	// realLogin is a real login as Claude Code writes it, with a key of its own beside claudeAiOauth.
	realLogin = `{"claudeAiOauth":{"accessToken":"` + realAccess + `","refreshToken":"` + realRefresh +
		`","expiresAt":1796126400000,"refreshTokenExpiresAt":1827662400000,` +
		`"scopes":["user:file_upload","user:inference","user:mcp_servers",` +
		`"user:plugins","user:profile","user:sessions:claude_code"],` +
		`"subscriptionType":"max","rateLimitTier":"default_claude_max_20x"},` +
		`"mcpOAuth":{}}`

	// placeholderLogin is the dossier's placeholder, for realLogin.
	placeholderLogin = `{"claudeAiOauth":{"accessToken":"qits-egress-placeholder",` +
		`"refreshToken":"qits-egress-placeholder","expiresAt":4102444800000,` +
		`"refreshTokenExpiresAt":4102444800000,` +
		`"scopes":["user:file_upload","user:inference","user:mcp_servers",` +
		`"user:plugins","user:profile","user:sessions:claude_code"],` +
		`"subscriptionType":"max","rateLimitTier":"default_claude_max_20x"}}`
)

// readOutput is what the read mode prints for a file holding text: its SHA-256, then it.
func readOutput(text string) string {
	file := text + "\n"
	return sha256Of(file) + "\n" + file
}

type handOverFixture struct {
	*node
	door *fakeDoor
	h    *HandOver
}

func newHandOver(t *testing.T) *handOverFixture {
	n := newNode(settings.ExternalVolumes{})
	door := newFakeDoor()
	return &handOverFixture{node: n, door: door, h: n.handOver(door, handOverNow)}
}

func (f *handOverFixture) fileHolds(text string) { f.answerFor("run", "read", 0, readOutput(text), "") }

func (f *handOverFixture) running(rows ...string) {
	f.answerFor("ps", PsFormat, 0, strings.Join(rows, "\n")+"\n", "")
}

func (f *handOverFixture) imageOf(container, imageID, label string) {
	f.answerFor("inspect", container, 0, imageID+"\n", "")
	f.answerFor("image-inspect", imageID, 0, label+"\n", "")
}

func (f *handOverFixture) handOver() Kind { return f.h.HandOver(context.Background(), testImage) }

// written is the content the last write run was handed.
func (f *handOverFixture) written(t *testing.T) string {
	t.Helper()
	runs := f.runs()
	last := runs[len(runs)-1]
	if last[len(last)-1] != "write" {
		t.Fatalf("the last run is no write: %q", runs)
	}
	for _, a := range last {
		if strings.HasPrefix(a, ContentEnv+"=") {
			return strings.TrimPrefix(a, ContentEnv+"=")
		}
	}
	t.Fatal("no content")
	return ""
}

func sameJSON(t *testing.T, what, want, got string) {
	t.Helper()
	var w, g any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("%s: not JSON", what)
	}
	if !reflect.DeepEqual(w, g) {
		t.Fatalf("%s:\nwant %s\ngot  %s", what, want, got)
	}
}

// nothingCarriesATokenButTheBody: the tokens went to the PUT's body and nowhere else: no argv, no log line.
func (f *handOverFixture) nothingCarriesATokenButTheBody(t *testing.T) {
	t.Helper()
	for _, call := range f.fake.Calls() {
		for _, a := range call {
			if strings.Contains(a, realAccess) || strings.Contains(a, realRefresh) {
				t.Fatalf("a token in %q", call)
			}
		}
	}
	f.logs.none(t, realAccess, realRefresh)
}

func oauthOf(t *testing.T, text string) string {
	var file map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &file); err != nil {
		t.Fatal(err)
	}
	return string(file["claudeAiOauth"])
}

// --- adopt, rewrite ----------------------------------------------------------------------------

func TestARealLoginIsAdoptedThenTheFileIsRewrittenToThePlaceholder(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(realLogin)
	if got := f.handOver(); got != KindPlaceholder {
		t.Fatal(got)
	}
	if len(f.door.puts) != 1 || f.door.puts[0].mode != "adopt" {
		t.Fatalf("%v", f.door.modes())
	}
	sameJSON(t, "the body is the claudeAiOauth object, field for field", oauthOf(t, realLogin), f.door.puts[0].body)
	eqStrings(t, "read through a throwaway container as the probe runs, user 1000",
		[]string{"run", "--rm", "--name", credentialBox, "--label", owner, "--user", "1000", "--entrypoint", "bash",
			"-v", dotClaude + ":/claude-home", "-e", "HOME=/claude-home", "-e", "CLAUDE_CONFIG_DIR=/claude-home/.claude",
			testImage, "-c", CredentialScript, "qits-claude-credential", "read"}, f.runs()[0])
	sameJSON(t, "the placeholder", placeholderLogin, f.written(t))
	runs := f.runs()
	if !contains(runs[len(runs)-1], dotClaude+":/claude-home") {
		t.Fatal("the placeholder goes to the credential volume")
	}
	f.nothingCarriesATokenButTheBody(t)
}

func TestAConflictMeansQitsEgressHoldsOneAlreadyAndTheFileIsRewrittenAllTheSame(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(realLogin)
	f.door.putStatus = 409
	if got := f.handOver(); got != KindPlaceholder {
		t.Fatal(got)
	}
	sameJSON(t, "placeholder", placeholderLogin, f.written(t))
	f.nothingCarriesATokenButTheBody(t)
}

func TestAConflictWhileQitsEgressHoldsALoginItCannotUseLeavesTheLiveLoginAlone(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(realLogin)
	f.door.putStatus = 409
	f.door.getBody = strings.Replace(heldBody(""), `{"held":true,`, `{"held":true,"usable":false,`, 1)
	if got := f.handOver(); got != KindReal {
		t.Fatal(got)
	}
	if f.door.gets != 1 {
		t.Fatal("the status door is asked after the 409")
	}
	eqStrings(t, "never a write", []string{"read"}, f.lastArgs())
	f.logs.any(t, "qits-egress holds a login it cannot use; the live login on "+dotClaude+" stays")
	f.nothingCarriesATokenButTheBody(t)
}

func TestAConflictWhileQitsEgressHoldsAUsableLoginRewritesTheFile(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(realLogin)
	f.door.putStatus = 409
	f.door.getBody = strings.Replace(heldBody(""), `{"held":true,`, `{"held":true,"usable":true,`, 1)
	if got := f.handOver(); got != KindPlaceholder {
		t.Fatal(got)
	}
	if f.door.gets != 1 {
		t.Fatal(f.door.gets)
	}
	sameJSON(t, "placeholder", placeholderLogin, f.written(t))
}

func TestAConflictWhoseStatusSaysNothingOfUsableCountsAsUsable(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(realLogin)
	f.door.putStatus = 409
	if got := f.handOver(); got != KindPlaceholder {
		t.Fatal(got)
	}
	sameJSON(t, "placeholder", placeholderLogin, f.written(t))
}

func TestAnAdoptionStoredWith204NeverAsksTheStatusDoor(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(realLogin)
	if got := f.handOver(); got != KindPlaceholder || f.door.gets != 0 {
		t.Fatal(got, f.door.gets)
	}
}

func refreshedLogin() string {
	return strings.NewReplacer(realAccess, "sk-ant-oat01-REFRESHED-ACCESS", realRefresh, "sk-ant-ort01-REFRESHED-REFRESH").
		Replace(realLogin)
}

func TestAReplaceAnswered422LeavesTheFileAlone(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(realLogin)
	f.door.onPut = func() {
		f.door.mu.Lock()
		n := len(f.door.puts)
		f.door.mu.Unlock()
		if n == 1 {
			f.fileHolds(refreshedLogin())
		} else {
			f.door.mu.Lock()
			f.door.putStatus = 422
			f.door.mu.Unlock()
		}
	}
	if got := f.handOver(); got != KindReal {
		t.Fatal(got)
	}
	eqStrings(t, "modes", []string{"adopt", "replace"}, f.door.modes())
	if contains(f.lastArgs(), "write") {
		t.Fatal("never renamed")
	}
	f.logs.any(t, "(replace): it answered 422")
	f.logs.none(t, "REFRESHED")
}

func TestAServerErrorOrAnUnreachableEgressLeavesTheFileUntouched(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(realLogin)
	f.door.putStatus = 503
	if got := f.handOver(); got != KindReal {
		t.Fatal(got)
	}
	eqStrings(t, "no write, no re-read", []string{"read"}, f.lastArgs())
	f.door.putStatus = 400
	if got := f.handOver(); got != KindReal {
		t.Fatal(got)
	}
	f.door.putErr = errors.New("connection refused")
	if got := f.handOver(); got != KindReal {
		t.Fatal(got)
	}
	eqStrings(t, "never a write", []string{"read", "read", "read"}, f.lastArgs())
	if len(f.door.puts) != 3 {
		t.Fatal(len(f.door.puts))
	}
	f.nothingCarriesATokenButTheBody(t)
}

func TestAPlaceholderThatCouldNotBeWrittenKeepsTheLoginOnTheVolume(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(realLogin)
	f.answerFor("run", "write", 1, "", "qits-claude-credential: could not write")
	if got := f.handOver(); got != KindReal {
		t.Fatal(got)
	}
}

// --- the guard ---------------------------------------------------------------------------------

func TestTheGuardBlocksOnAContainerWhoseImageIsNotLabelledWithTheHook(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(realLogin)
	f.running("c0ffee000001 running qits-workspace-old")
	f.imageOf("c0ffee000001", "sha256:0ld", "")
	if got := f.handOver(); got != KindReal {
		t.Fatal(got)
	}
	if len(f.door.puts) != 0 {
		t.Fatal("nothing is handed over")
	}
	eqStrings(t, "the file is not touched", []string{"read"}, f.lastArgs())
	f.logs.any(t, "qits-workspace-old", "eu.wohlben.qits.egress-hook=1", "the next login probe asks again")
}

func TestTheGuardBlocksOnAHookedContainerWithoutAPlatformTrustAnchor(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(realLogin)
	f.running("c0ffee000002 running qits-desk-unanchored")
	f.imageOf("c0ffee000002", "sha256:h00k", "1")
	f.answerFor("exec", AnchorCheck, 1, "", "")
	if got := f.handOver(); got != KindReal {
		t.Fatal(got)
	}
	if len(f.door.puts) != 0 {
		t.Fatal("without an anchor the hook is off")
	}
	eqStrings(t, "runs", []string{"read"}, f.lastArgs())
	execs := f.fake.CallsOf("exec")
	if len(execs) != 1 {
		t.Fatal(execs)
	}
	eqStrings(t, "exec", []string{"exec", "c0ffee000002", "sh", "-c",
		"test -s /etc/ssl/qits/anchors.pem && grep -q -F -e '-----BEGIN CERTIFICATE-----' /etc/ssl/qits/anchors.pem"}, execs[0])
	f.logs.any(t, "qits-desk-unanchored", "/etc/ssl/qits/anchors.pem")
}

func TestAnExecThatCannotRunIsNoAnchorEither(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(realLogin)
	f.running("c0ffee000003 running qits-agent-noshell")
	f.imageOf("c0ffee000003", "sha256:h00k", "1")
	f.answerFor("exec", AnchorCheck, 126, "", "OCI runtime exec failed")
	if got := f.handOver(); got != KindReal || len(f.door.puts) != 0 {
		t.Fatal(got)
	}
}

func TestAHookedAnchoredContainerPassesAndItsImageIsReadByTheIDItRunsNotATag(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(realLogin)
	f.running("c0ffee000004 running qits-workspace-new")
	f.imageOf("c0ffee000004", "sha256:h00k", "1")
	if got := f.handOver(); got != KindPlaceholder {
		t.Fatal(got)
	}
	eqStrings(t, "every container mounting the credential volume, running or stopped",
		[]string{"ps", "-a", "--filter", "volume=" + dotClaude, "--format", PsFormat}, f.fake.CallsOf("ps")[0])
	eqStrings(t, "inspect", []string{"inspect", "--type", "container", "--format", "{{.Image}}", "c0ffee000004"},
		f.fake.CallsOf("inspect")[0])
	found := false
	for _, c := range f.fake.CallsOf("image") {
		if reflect.DeepEqual(c, []string{"image", "inspect", "--format", labelFormat, "sha256:h00k"}) {
			found = true
		}
	}
	if !found {
		t.Fatal(f.fake.CallsOf("image"))
	}
	if len(f.door.puts) != 1 {
		t.Fatal(len(f.door.puts))
	}
}

func TestAStoppedContainerOnAnUnhookedImageBlocks(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(realLogin)
	f.running("c0ffee000005 exited qits-workspace-stopped-old")
	f.imageOf("c0ffee000005", "sha256:0ld", "")
	if got := f.handOver(); got != KindReal || len(f.door.puts) != 0 {
		t.Fatal(got)
	}
	eqStrings(t, "runs", []string{"read"}, f.lastArgs())
	f.logs.any(t, "qits-workspace-stopped-old (exited)", "eu.wohlben.qits.egress-hook=1")
}

func TestAStoppedContainerOnAHookedImageBlocksTooForItsAnchorCannotBeChecked(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(realLogin)
	f.running("c0ffee000006 running qits-workspace-new", "c0ffee000007 exited qits-desk-stopped",
		"c0ffee000008 created qits-agent-created")
	f.imageOf("c0ffee000006", "sha256:h00k", "1")
	f.imageOf("c0ffee000007", "sha256:h00k", "1")
	f.imageOf("c0ffee000008", "sha256:h00k", "1")
	if got := f.handOver(); got != KindReal || len(f.door.puts) != 0 {
		t.Fatal(got)
	}
	eqStrings(t, "runs", []string{"read"}, f.lastArgs())
	execs := f.fake.CallsOf("exec")
	if len(execs) != 1 || !reflect.DeepEqual(execs[0], []string{"exec", "c0ffee000006", "sh", "-c", AnchorCheck}) {
		t.Fatalf("only a running container is exec'd into: %q", execs)
	}
	f.logs.any(t, "qits-desk-stopped (exited)", "qits-agent-created (created)", "start or remove them")
	for _, l := range f.logs.all() {
		if strings.Contains(l, "start or remove them") && strings.Contains(l, "qits-workspace-new") {
			t.Fatal(l)
		}
	}
}

// qits-4739: the helper that makes a project's session files ready mounts the
// credential volume for a moment. It never holds the hand-over back.
func TestTheSessionFilesHelperDoesNotHoldTheHandOverBack(t *testing.T) {
	n := newNode(settings.ExternalVolumes{})
	n.answerFor("ps", PsFormat, 0, "c0ffee000001 running qits-system-runner-session-files-r1-a1b2c3\n", "")
	if why := n.handOver(&fakeDoor{}, time.Now()).Guard(context.Background()); why != "" {
		t.Fatal(why)
	}
	n.answerFor("ps", PsFormat, 0, "c0ffee000001 running qits-system-runner-session-files-r2-a1b2c3\n", "")
	if why := n.handOver(&fakeDoor{}, time.Now()).Guard(context.Background()); why == "" {
		t.Fatal("another runner's is not known here")
	}
}

func TestAListingDockerWouldNotGiveHoldsTheHandOverBack(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(realLogin)
	f.answerFor("ps", PsFormat, 1, "", "Cannot connect to the Docker daemon")
	if got := f.handOver(); got != KindReal || len(f.door.puts) != 0 {
		t.Fatal(got)
	}
}

// --- the refresh race --------------------------------------------------------------------------

func TestALoginExpiringWithinTwoHoursWaitsForTheNextTick(t *testing.T) {
	f := newHandOver(t)
	soon := handOverNow.Add(119 * time.Minute).UnixMilli()
	f.fileHolds(strings.Replace(realLogin, `"expiresAt":1796126400000`, `"expiresAt":`+strconv.FormatInt(soon, 10), 1))
	if got := f.handOver(); got != KindReal || len(f.door.puts) != 0 {
		t.Fatal(got)
	}
	if len(f.fake.CallsOf("ps")) != 0 {
		t.Fatal("not even the guard is asked")
	}
	eqStrings(t, "runs", []string{"read"}, f.lastArgs())
	f.logs.any(t, "expires within 2 h")
}

func TestAnAlreadyExpiredLoginProceedsToTheHandOverAllTheSame(t *testing.T) {
	f := newHandOver(t)
	past := handOverNow.Add(-time.Minute).UnixMilli()
	f.fileHolds(strings.Replace(realLogin, `"expiresAt":1796126400000`, `"expiresAt":`+strconv.FormatInt(past, 10), 1))
	if got := f.handOver(); got != KindPlaceholder {
		t.Fatal(got)
	}
	eqStrings(t, "modes", []string{"adopt"}, f.door.modes())
	sameJSON(t, "placeholder", placeholderLogin, f.written(t))
	for _, l := range f.logs.all() {
		if strings.Contains(l, "expires within 2 h") {
			t.Fatal(l)
		}
	}
}

func TestAFileRefreshedBetweenThePutAndTheRenameIsReplacedThenRenamed(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(realLogin)
	refreshed := refreshedLogin()
	f.door.onPut = func() {
		f.door.mu.Lock()
		n := len(f.door.puts)
		f.door.mu.Unlock()
		if n == 1 {
			f.fileHolds(refreshed)
		}
	}
	if got := f.handOver(); got != KindPlaceholder {
		t.Fatal(got)
	}
	eqStrings(t, "modes", []string{"adopt", "replace"}, f.door.modes())
	var last map[string]any
	_ = json.Unmarshal([]byte(f.door.puts[1].body), &last)
	if last["refreshToken"] != "sk-ant-ort01-REFRESHED-REFRESH" {
		t.Fatal("the refreshed login is what qits-egress ends up holding")
	}
	eqStrings(t, "runs", []string{"read", "read", "read", "write"}, f.lastArgs())
	runs := f.runs()
	if !contains(runs[len(runs)-1], ExpectEnv+"="+readOutput(refreshed)[:64]) {
		t.Fatal("the rename is conditional on the file still being the one egress holds")
	}
	f.logs.none(t, "REFRESHED")
}

func TestAFileThatChangesInEveryRoundIsNeverRenamed(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(realLogin)
	version := 0
	f.door.onPut = func() {
		version++
		v := strconv.Itoa(version)
		f.fileHolds(strings.NewReplacer(realRefresh, "sk-ant-ort01-ROUND-"+v, realAccess, "sk-ant-oat01-ROUND-"+v).Replace(realLogin))
	}
	if got := f.handOver(); got != KindReal {
		t.Fatal(got)
	}
	eqStrings(t, "the adoption, then one replace per round", []string{"adopt", "replace", "replace", "replace"}, f.door.modes())
	if contains(f.lastArgs(), "write") {
		t.Fatal("never renamed")
	}
	f.logs.any(t, "changed in each of 3 rounds")
}

func TestARenameTheScriptRefusesBecauseTheFileChangedIsReadAgainNotTakenForDone(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(realLogin)
	f.answerFor("run", "write", ChangedExit, "", "changed since it was read")
	if got := f.handOver(); got != KindReal {
		t.Fatal(got)
	}
	eqStrings(t, "runs", []string{"read", "read", "write", "read", "write", "read", "write"}, f.lastArgs())
}

func runCredentialScript(t *testing.T, config, mode, content, expect string) (int, string) {
	t.Helper()
	cmd := exec.Command("bash", "-c", CredentialScript, CredentialScriptName, mode)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "CLAUDE_CONFIG_DIR=" + config}
	if content != "" {
		cmd.Env = append(cmd.Env, ContentEnv+"="+content)
	}
	if expect != "" {
		cmd.Env = append(cmd.Env, ExpectEnv+"="+expect)
	}
	out, err := cmd.Output()
	return exitCode(err), string(out)
}

func TestTheScriptReadsWithADigestAndRenamesOnlyWhileTheFileIsUnchanged(t *testing.T) {
	needs(t, "bash", "sha256sum")
	config := filepath.Join(t.TempDir(), "home", ".claude")
	if code, _ := runCredentialScript(t, config, "read", "", ""); code != 3 {
		t.Fatal("no file yet", code)
	}
	if code, _ := runCredentialScript(t, config, "write", realLogin, ""); code != 0 {
		t.Fatal("an unconditional write", code)
	}
	file := filepath.Join(config, ".credentials.json")
	if st, _ := os.Stat(file); st.Mode().Perm() != 0o600 {
		t.Fatal("chmod 600", st.Mode())
	}
	code, out := runCredentialScript(t, config, "read", "", "")
	if code != 0 || out != readOutput(realLogin) {
		t.Fatalf("the digest of the file, then the file: %d", code)
	}
	digest := out[:64]
	_ = os.WriteFile(file, []byte("{\"changed\":true}\n"), 0o600)
	if code, _ := runCredentialScript(t, config, "write", placeholderLogin, digest); code != 4 {
		t.Fatal("changed: no rename", code)
	}
	if b, _ := os.ReadFile(file); string(b) != "{\"changed\":true}\n" {
		t.Fatal(string(b))
	}
	if entries, _ := os.ReadDir(config); len(entries) != 1 {
		t.Fatal("no temp file left behind", entries)
	}
	_, now := runCredentialScript(t, config, "read", "", "")
	if code, _ := runCredentialScript(t, config, "write", placeholderLogin, now[:64]); code != 0 {
		t.Fatal(code)
	}
	if b, _ := os.ReadFile(file); string(b) != placeholderLogin+"\n" {
		t.Fatal(string(b))
	}
}

// --- nothing to hand over ----------------------------------------------------------------------

func TestNoFileAPlaceholderOrAnUnreadableFileHandsNothingOver(t *testing.T) {
	f := newHandOver(t)
	f.answerFor("run", "read", 3, "", "")
	if got := f.handOver(); got != KindMissing {
		t.Fatal(got)
	}
	f.fileHolds(placeholderLogin)
	if got := f.handOver(); got != KindPlaceholder {
		t.Fatal(got)
	}
	f.fileHolds(`{"claudeAiOauth": {"accessToken": "sk-ant-`)
	if got := f.handOver(); got != KindUnreadable {
		t.Fatal(got)
	}
	f.answerFor("run", "read", 125, "", "docker: Error response from daemon")
	if got := f.handOver(); got != KindUnreadable {
		t.Fatal(got)
	}
	if len(f.door.puts) != 0 || len(f.fake.CallsOf("ps")) != 0 || contains(f.lastArgs(), "write") {
		t.Fatal("nothing handed over, no guard asked, nothing written")
	}
	f.logs.none(t, "sk-ant-")
}

func TestAPlaceholderClaudeCodeBlankedIsPutBackWholeWithNoPut(t *testing.T) {
	f := newHandOver(t)
	f.fileHolds(`{"claudeAiOauth":{"accessToken":"","refreshToken":"qits-egress-placeholder",` +
		`"expiresAt":0,"refreshTokenExpiresAt":4102444800000,` +
		`"scopes":["user:file_upload","user:inference","user:mcp_servers",` +
		`"user:plugins","user:profile","user:sessions:claude_code"],` +
		`"subscriptionType":"max","rateLimitTier":"default_claude_max_20x"}}`)
	if got := f.handOver(); got != KindPlaceholder || len(f.door.puts) != 0 {
		t.Fatal(got)
	}
	sameJSON(t, "placeholder", placeholderLogin, f.written(t))
}

func TestACredentialNeverPrintsItsTokens(t *testing.T) {
	c := ParseCredential(realLogin, nil)
	for _, s := range []string{c.String(), c.GoString()} {
		if strings.Contains(s, realAccess) || strings.Contains(s, realRefresh) {
			t.Fatal(s)
		}
	}
}

// --- the kill switch ---------------------------------------------------------------------------

// The kill switch is settings.Runner.ClaudeHandover (Java ClaudeHandOver.enabled).
func TestTheKillSwitchDefaultsToOnAndRefusesAnythingButTrueOrFalse(t *testing.T) {
	name := "QITS_SYSTEM_RUNNER_CLAUDE_HANDOVER"
	parse := func(value *string) (bool, error) {
		m := map[string]string{"QITS_SYSTEM_RUNNER_URL": "https://system.qits.example.eu", "QITS_SYSTEM_RUNNER_ID": "r1",
			"QITS_SYSTEM_RUNNER_STATE_DIR": t.TempDir()}
		if value != nil {
			m[name] = *value
		}
		s, err := settings.Parse(settings.MapEnv(m))
		if err != nil {
			t.Fatal(err)
		}
		r, err := settings.ParseRunner(s, settings.MapEnv(m), nil)
		return r.ClaudeHandover, err
	}
	str := func(s string) *string { return &s }
	for _, c := range []struct {
		value *string
		want  bool
	}{{nil, true}, {str(" "), true}, {str("TRUE"), true}, {str("false"), false}} {
		if got, err := parse(c.value); err != nil || got != c.want {
			t.Fatalf("%v: %v %v", c.value, got, err)
		}
	}
	if _, err := parse(str("no")); err == nil || !strings.Contains(err.Error(), name) {
		t.Fatalf("refused, naming the variable: %v", err)
	}
}

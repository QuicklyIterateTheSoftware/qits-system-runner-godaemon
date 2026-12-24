package signin

import (
	"strings"
	"testing"
)

// SignInTranscriptTest: the measured transcripts fed in chunks that cut lines,
// urls and escape sequences, with the ANSI noise a CLI writes around them.

const (
	transcriptClaudeURL = "https://claude.com/cai/oauth/authorize?code=true" +
		"&client_id=9d1c250a-e61b-44d9-88ed-5944d1962f5e&response_type=code" +
		"&redirect_uri=https%3A%2F%2Fplatform.claude.com%2Foauth%2Fcode%2Fcallback" +
		"&scope=org%3Acreate_api_key+user%3Aprofile&code_challenge=x-Y_z&state=AbC123"
	transcriptKimiURL = "https://www.kimi.com/code/authorize_device?user_code=ABCD-1234"
	transcriptAgyURL  = "https://accounts.google.com/o/oauth2/auth?access_type=offline&client_id=884354&redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback&response_type=code&state=AbC123"
)

func wantFound(t *testing.T, what, want string, got string, ok bool) {
	t.Helper()
	if want == "" {
		if ok {
			t.Fatalf("%s: want none, got %q", what, got)
		}
		return
	}
	if !ok || got != want {
		t.Fatalf("%s: want %q, got %q (%v)", what, want, got, ok)
	}
}

func TestClaudesURLIsTheOneOnTheVisitLineOnceItIsWholeAndThePromptNeedsNoNewline(t *testing.T) {
	var tr Transcript
	tr.Append("\x1b[?25l\x1b[2mOpening browser to sign in…\x1b[22m\n")
	u, ok := tr.ClaudeURL()
	wantFound(t, "nothing yet", "", u, ok)
	tr.Append("If the browser didn't open, visit: " + transcriptClaudeURL[:60])
	u, ok = tr.ClaudeURL()
	wantFound(t, "half a url is never relayed", "", u, ok)
	tr.Append(transcriptClaudeURL[60:] + "\n")
	tr.Append("\x1b[1mPaste code here if prompted > \x1b[0m")
	u, ok = tr.ClaudeURL()
	wantFound(t, "the url", transcriptClaudeURL, u, ok)
	if got := tr.LastLine(); got != "Paste code here if prompted >" {
		t.Fatalf("last line %q", got)
	}
}

func TestAHyperlinkEscapeAroundTheURLAndACarriageReturnAreCleanedAway(t *testing.T) {
	var tr Transcript
	tr.Append("If the browser didn't open, visit: \x1b]8;;" + transcriptClaudeURL + "\x1b\\" +
		transcriptClaudeURL + "\x1b]8;;\x1b\\\r\nPaste code here if prompted > ")
	u, ok := tr.ClaudeURL()
	wantFound(t, "the url", transcriptClaudeURL, u, ok)
}

func TestAnEscapeSequenceCutBetweenTwoChunksIsCleanedOnceTheRestArrives(t *testing.T) {
	var tr Transcript
	tr.Append("visit: " + transcriptClaudeURL + "\x1b[")
	tr.Append("0m\nPaste code here if prompted > ")
	u, ok := tr.ClaudeURL()
	wantFound(t, "the url", transcriptClaudeURL, u, ok)
}

func TestKimisURLAndUserCodeAreReadFromItsDeviceLogin(t *testing.T) {
	var tr Transcript
	tr.Append("Opening browser for Kimi device login: " + transcriptKimiURL)
	u, ok := tr.KimiURL()
	wantFound(t, "not whole until whitespace follows", "", u, ok)
	tr.Append("\n")
	u, ok = tr.KimiURL()
	wantFound(t, "the url", transcriptKimiURL, u, ok)
	c, ok := tr.KimiUserCode()
	wantFound(t, "from the url's user_code", "ABCD-1234", c, ok)
	tr.Append("If the browser did not open, paste the URL above and enter code: " +
		"\x1b[1mWXYZ-9876\x1b[0m\n" +
		"Code expires in 1800s.\nWaiting for authorization to complete...\n")
	c, ok = tr.KimiUserCode()
	wantFound(t, "the printed code wins", "WXYZ-9876", c, ok)
	if got := tr.LastLine(); got != "Waiting for authorization to complete..." {
		t.Fatalf("last line %q", got)
	}
}

func TestAgysURLIsReadFromItsGoogleOAuthLogin(t *testing.T) {
	var tr Transcript
	tr.Append("Open this URL in a browser to sign in with Google:\n\n  " + transcriptAgyURL[:50])
	u, ok := tr.AgyURL()
	wantFound(t, "half a url is never relayed", "", u, ok)
	tr.Append(transcriptAgyURL[50:] + "\n\nPaste the authorization code (or full callback URL) and press Enter:\n")
	u, ok = tr.AgyURL()
	wantFound(t, "the url", transcriptAgyURL, u, ok)
	tr.Append("Error: token exchange failed: oauth2: \"invalid_grant\"\n")
	if got := tr.LastLine(); got != "Error: token exchange failed: oauth2: \"invalid_grant\"" {
		t.Fatalf("last line %q", got)
	}
}

func TestTheLastLineIsTheLastNonBlankOneCutAtThreeHundredCharacters(t *testing.T) {
	var tr Transcript
	if got := tr.LastLine(); got != "" {
		t.Fatalf("none yet: %q", got)
	}
	tr.Append("Paste code here if prompted > " +
		"\x1b[31mLogin failed: Request failed with status code 400\x1b[0m\n\n  \n")
	if got := tr.LastLine(); got != "Login failed: Request failed with status code 400" {
		t.Fatalf("the code is not echoed, so the failure lands on the prompt's line: %q", got)
	}
	tr.Append(strings.Repeat("x", 500) + "\n")
	if got := tr.LastLine(); got != strings.Repeat("x", 300) {
		t.Fatalf("cut at 300: %d", len(got))
	}
}

func TestDockerHelpFooterIsSkippedForTheRealErrorLine(t *testing.T) {
	var tr Transcript
	tr.Append("docker: Error response from daemon: failed to create task for container: exec: \"agy\": executable file not found in $PATH: unknown.\n" +
		"Run 'docker run --help' for more information.\n")
	want := `docker: Error response from daemon: failed to create task for container: exec: "agy": executable file not found in $PATH: unknown.`
	if got := tr.LastLine(); got != want {
		t.Fatalf("want %q, got %q", want, got)
	}
	if got := tr.LastCompleteLine(); got != want {
		t.Fatalf("LastCompleteLine: want %q, got %q", want, got)
	}
}

func TestOnlyTheTailIsKept(t *testing.T) {
	var tr Transcript
	tr.Append("visit: " + transcriptClaudeURL + "\n")
	tr.Append(strings.Repeat("y", TranscriptKeep))
	u, ok := tr.ClaudeURL()
	wantFound(t, "dropped", "", u, ok)
	if got := len(tr.Text()); got != TranscriptKeep {
		t.Fatalf("kept %d", got)
	}
}

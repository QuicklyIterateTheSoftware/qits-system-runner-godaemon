package signin

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// Transcript is what a login CLI printed so far, read for the three things a
// sign-in relays: the browser url, Kimi's user code, and the last line a
// failure ends on. Output arrives in chunks that may cut a line, an escape
// sequence or a url anywhere, so every reading is made over the whole
// transcript, cleaned of ANSI escapes, and a url or a code counts only once
// whitespace follows it: a half-read url is never relayed. Java: SignInTranscript.
//
// The measured transcripts (Claude Code 2.1.283, kimi, in the workspace image):
//
//	Opening browser to sign in…
//	If the browser didn't open, visit: https://claude.com/cai/oauth/authorize?code=true&…
//	Paste code here if prompted > ␣         ← no newline
//
//	Opening browser for Kimi device login: https://www.kimi.com/code/authorize_device?user_code=ABCD-1234
//	If the browser did not open, paste the URL above and enter code: ABCD-1234
//	Code expires in 1800s.
//	Waiting for authorization to complete...
//
//	Open this URL in a browser to sign in with Google:
//
//	  https://accounts.google.com/o/oauth2/auth?access_type=offline&…
//
//	Paste the authorization code (or full callback URL) and press Enter:
//
// Not safe for concurrent use: the sign-in that owns it reads and appends under its own lock.
type Transcript struct {
	raw []byte
}

// TranscriptKeep is what is kept: the tail, so a CLI that never stops printing cannot grow the runner.
const TranscriptKeep = 64 * 1024

// DetailMax is the longest a failure's detail is.
const DetailMax = 300

// ClaudePrompt is Claude Code's prompt. Stdin is a pipe, so nothing echoes the
// code and the CLI's next words land on the prompt's own line; a failure's
// detail is those words, without the prompt.
const ClaudePrompt = "Paste code here if prompted >"

// AgyPrompt is Antigravity CLI's prompt for the authorization code.
const AgyPrompt = "Paste the authorization code (or full callback URL) and press Enter:"

var (
	oscEscape  = regexp.MustCompile("\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)")
	csiEscape  = regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]")
	feEscape   = regexp.MustCompile("\x1b[@-Z\\\\-_]?")
	controls   = regexp.MustCompile("[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]")
	claudeURL  = regexp.MustCompile(`visit:\s*(https://\S+)\s`)
	anyURL     = regexp.MustCompile(`(https://\S+)\s`)
	enterCode  = regexp.MustCompile(`enter code:\s*([A-Za-z0-9-]+)\s`)
	userCodeIn = regexp.MustCompile(`[?&]user_code=([A-Za-z0-9-]+)`)
)

// Append adds a chunk, keeping the last TranscriptKeep bytes (whole characters).
func (t *Transcript) Append(chunk string) {
	t.raw = append(t.raw, chunk...)
	if len(t.raw) > TranscriptKeep {
		cut := len(t.raw) - TranscriptKeep
		for cut < len(t.raw) && !utf8.RuneStart(t.raw[cut]) {
			cut++
		}
		t.raw = append([]byte(nil), t.raw[cut:]...)
	}
}

// Text is the transcript as a person would read it: no escapes, a carriage return a line break.
func (t *Transcript) Text() string { return CleanTranscript(string(t.raw)) }

// ClaudeURL is Claude Code's url: the https one on the visit: line, once whole.
func (t *Transcript) ClaudeURL() (string, bool) { return group(claudeURL, t.Text()) }

// KimiURL is Kimi Code's device url: the first https url, once whole.
func (t *Transcript) KimiURL() (string, bool) { return group(anyURL, t.Text()) }

// AgyURL is Antigravity CLI's Google OAuth url: the first https url, once whole.
func (t *Transcript) AgyURL() (string, bool) { return group(anyURL, t.Text()) }

// KimiUserCode is Kimi Code's user code: after "enter code:", else the url's user_code.
func (t *Transcript) KimiUserCode() (string, bool) {
	if code, ok := group(enterCode, t.Text()); ok {
		return code, true
	}
	url, ok := t.KimiURL()
	if !ok {
		return "", false
	}
	return group(userCodeIn, url)
}

// LastLine is the last meaningful non-blank line, stripped, without a
// ClaudePrompt or AgyPrompt in front of other words, skipping trailing
// `Run 'docker ... --help'` boilerplate, and at most DetailMax characters;
// "" when none.
func (t *Transcript) LastLine() string {
	lines := strings.Split(t.Text(), "\n")
	fallback := ""
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		for _, prompt := range []string{ClaudePrompt, AgyPrompt} {
			if strings.HasPrefix(line, prompt) && len(line) > len(prompt) {
				line = strings.TrimSpace(line[len(prompt):])
			}
		}
		if line == "" {
			continue
		}
		if r := []rune(line); len(r) > DetailMax {
			line = string(r[:DetailMax])
		}
		if fallback == "" {
			fallback = line
		}
		if isDockerHelpLine(line) {
			continue
		}
		return line
	}
	return fallback
}

// LastCompleteLine is the last complete (newline-terminated) non-blank line
// suitable for live STARTING progress: never a half-read line, never a line
// carrying a URL (which is relayed once whole through URL), and never docker
// help boilerplate.
func (t *Transcript) LastCompleteLine() string {
	text := t.Text()
	nl := strings.LastIndexByte(text, '\n')
	if nl < 0 {
		return ""
	}
	lines := strings.Split(text[:nl], "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" || isDockerHelpLine(line) ||
			strings.Contains(line, "https://") || strings.Contains(line, "http://") ||
			strings.HasPrefix(line, ClaudePrompt) || strings.HasPrefix(line, AgyPrompt) {
			continue
		}
		if r := []rune(line); len(r) > DetailMax {
			return string(r[:DetailMax])
		}
		return line
	}
	return ""
}

func isDockerHelpLine(line string) bool {
	return (strings.HasPrefix(line, "Run 'docker ") && strings.HasSuffix(line, "--help' for more information.")) ||
		(strings.HasPrefix(line, "See 'docker ") && strings.HasSuffix(line, "--help'."))
}

// CleanTranscript is text without ANSI escapes or control characters but newlines and tabs.
func CleanTranscript(text string) string {
	s := strings.ReplaceAll(text, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = oscEscape.ReplaceAllString(s, "")
	s = csiEscape.ReplaceAllString(s, "")
	s = feEscape.ReplaceAllString(s, "")
	return controls.ReplaceAllString(s, "")
}

func group(re *regexp.Regexp, text string) (string, bool) {
	m := re.FindStringSubmatch(text)
	if m == nil {
		return "", false
	}
	return m[1], true
}

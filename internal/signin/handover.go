package signin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// HandOver moves the node's Claude login into qits-egress (qits-2665). Once it
// has, the credential volume holds only the placeholder: every agent
// container's Claude Code talks to Anthropic through qits-egress, which
// injects the real login and answers its refreshes, and no real token sits on
// a volume every lease mounts read-write. Java: ClaudeHandOver.
//
// The hand-over (HandOver.HandOver), on every claude login-probe tick:
//
//  1. .credentials.json is read off the credential volume by a throwaway
//     container (mode read): the probe image, user 1000, the probe's mounts.
//     Missing, or already the placeholder: nothing to hand over;
//  2. a login still valid but due to expire within MinRemaining waits (as does
//     one stating no expiry): Claude Code refreshes (and rotates the refresh
//     token) near expiry, and a hand-over racing that would hand qits-egress a
//     refresh token already spent. One already expired proceeds;
//  3. the guard: every container on this docker host that mounts the
//     credential volume, running or stopped, must run an image labelled
//     HookLabel=1 and, running, hold a platform trust anchor (Anchors, asked by
//     docker exec). A stopped one blocks whatever its image. A failure, or a
//     listing docker would not give, holds the hand-over back;
//  4. PUT …?mode=adopt with the login. 204 and 409 both mean qits-egress holds
//     a login; anything else is a WARN and the file stays. After a 409 the
//     status door is asked too: only held:true with usable not false goes on;
//  5. the file is read again right before the rename. When its tokens are no
//     longer the ones sent (by a SHA-256 of them), the new ones go to PUT
//     …?mode=replace and the file is read again, at most Rounds rounds;
//  6. the file is rewritten to the placeholder through a temp file, chmod 600
//     and a rename, only while its SHA-256 is still the one the last read saw.
//
// The sign-in (Replace): what claude auth login wrote into a throwaway volume
// goes to PUT …?mode=replace, and only once that answered 204 does the
// credential volume get the placeholder.
//
// The login state (EgressPresence): with the placeholder on the volume, GET
// …/claude-credential answers: PRESENT when held and no lastRefreshError,
// ABSENT otherwise, UNKNOWN when qits-egress could not be asked.
//
// Nothing of a real login is ever logged: not the file, not a token, not a
// request body, and of a failed read only the exit code.
//
// The helper container is `docker run --rm` under a name of its own per call
// (<qits-system-runner-claude-credential-<id8>>-<6 hex>, qits-4386) carrying the
// owner label, under the probe's deadline; the housekeeping's stray sweep
// spares it for StrayAfter, far beyond the deadline.
type HandOver struct {
	docker  *runner.Docker
	helpers *volumes.Helpers
	volumes *volumes.Volumes
	names   names.Names
	door    Door
	now     func() time.Time
	log     *slog.Logger
	mu      sync.Mutex
}

// Kind is what a .credentials.json on a volume is.
type Kind string

const (
	// KindMissing is no file at all.
	KindMissing Kind = "MISSING"
	// KindEmpty is a file that names no usable login: no claudeAiOauth, or no access token.
	KindEmpty Kind = "EMPTY"
	// KindReal is a login of Anthropic's: what the hand-over moves.
	KindReal Kind = "REAL"
	// KindPlaceholder is the placeholder: qits-egress holds the login.
	KindPlaceholder Kind = "PLACEHOLDER"
	// KindUnreadable is a file docker could not read, or not JSON: nothing is decided on it.
	KindUnreadable Kind = "UNREADABLE"
)

const (
	// Placeholder is what the placeholder's two tokens say; qits-egress answers a 400 to a login carrying it.
	Placeholder = "qits-egress-placeholder"
	// PlaceholderExpiresAt is 2100-01-01: Claude Code never refreshes on its own.
	PlaceholderExpiresAt int64 = 4102444800000
	// MinRemaining is how far ahead a login's expiresAt must be for the hand-over to take it.
	MinRemaining = 2 * time.Hour
	// Rounds is how many re-reads a hand-over makes before it leaves a file that keeps changing.
	Rounds = 3
	// HookLabel is the image label that says its entrypoint routes Claude Code through qits-egress.
	HookLabel = "eu.wohlben.qits.egress-hook"
	// Anchors is the platform trust anchor a hooked container needs before its hook turns on.
	Anchors = "/etc/ssl/qits/anchors.pem"
	// AnchorCheck is docker exec <c> sh -c <AnchorCheck>: exit 0 exactly when the anchor is there.
	AnchorCheck = "test -s " + Anchors + " && grep -q -F -e '-----BEGIN CERTIFICATE-----' " + Anchors
	// PsFormat is the guard's listing: id, state and names of every container, running or not.
	PsFormat = "{{.ID}} {{.State}} {{.Names}}"
	// stateRunning is {{.State}} of a container whose anchor can be asked.
	stateRunning = "running"

	ModeRead  = "read"
	ModeWrite = "write"
	// CredentialScriptName is the script's $0, for its own error lines.
	CredentialScriptName = "qits-claude-credential"
	// ContentEnv is the variable the write mode takes the placeholder from: never a real login.
	ContentEnv = "QITS_CLAUDE_CREDENTIAL"
	// ExpectEnv is the SHA-256 the write mode requires the file to still have before it renames.
	ExpectEnv = "QITS_CLAUDE_CREDENTIAL_SHA256"
	// MissingExit is the read mode's exit when there is no file.
	MissingExit = 3
	// ChangedExit is the write mode's exit when the file is no longer the one ExpectEnv names.
	ChangedExit = 4
)

// CredentialScript: read prints the file's SHA-256 on a line of its own, then
// the file; exit MissingExit when there is none. write puts
// $QITS_CLAUDE_CREDENTIAL there through a temp file, chmod 600 and a rename;
// when $QITS_CLAUDE_CREDENTIAL_SHA256 is set, only while the file still has
// that SHA-256 (checked right before the rename), else exit ChangedExit.
var CredentialScript = strings.Join([]string{
	`set -u`,
	`dir="${CLAUDE_CONFIG_DIR:?CLAUDE_CONFIG_DIR is not set}"`,
	`f="$dir/.credentials.json"`,
	`case "${1:-}" in`,
	`  ` + ModeRead + `)`,
	`    [ -e "$f" ] || exit ` + strconv.Itoa(MissingExit),
	`    h=$(sha256sum < "$f") || exit 1`,
	`    printf '%s\n' "${h%% *}"`,
	`    exec cat -- "$f"`,
	`    ;;`,
	`  ` + ModeWrite + `)`,
	`    mkdir -p "$dir" || exit 1`,
	`    t="$f.qits-egress.$$"`,
	`    umask 077`,
	`    printf '%s\n' "$` + ContentEnv + `" > "$t" && chmod 600 "$t" \`,
	`      || { rm -f "$t"; echo "$0: could not write $t" >&2; exit 1; }`,
	`    if [ -n "${` + ExpectEnv + `:-}" ]; then`,
	`      h=$( [ -e "$f" ] && sha256sum < "$f" )`,
	`      if [ "${h%% *}" != "$` + ExpectEnv + `" ]; then`,
	`        rm -f "$t"; echo "$0: $f changed since it was read" >&2; exit ` + strconv.Itoa(ChangedExit),
	`      fi`,
	`    fi`,
	`    if mv -f "$t" "$f"; then exit 0; fi`,
	`    rm -f "$t"`,
	`    echo "$0: could not write $f" >&2`,
	`    exit 1`,
	`    ;;`,
	`esac`,
	`echo "$0: no mode" >&2`,
	`exit 2`,
	``,
}, "\n")

// Fields are the fields of claudeAiOauth a PUT carries.
var Fields = []string{"accessToken", "refreshToken", "expiresAt", "refreshTokenExpiresAt", "scopes",
	"subscriptionType", "rateLimitTier"}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Credential is a file as read. It holds a real login's tokens: its String
// prints only the kind, and nothing outside this file looks inside.
type Credential struct {
	Kind  Kind
	oauth map[string]json.RawMessage
	// fileSHA is the file's SHA-256 as the read container saw it; "" when not read off a volume.
	fileSHA string
}

func (c Credential) String() string { return "Credential[" + string(c.Kind) + "]" }

// GoString keeps %#v from printing the tokens too.
func (c Credential) GoString() string { return c.String() }

// tokens is a SHA-256 of both tokens: what "the same login" is compared by, never the tokens.
func (c Credential) tokens() string {
	value := func(key string) string {
		if s, ok := jsonString(c.oauth, key); ok {
			return s
		}
		return "null"
	}
	return sha256Of(value("accessToken") + "\x00" + value("refreshToken"))
}

// NewHandOver is the hand-over over d (every run under ProbeDeadline), with door.
func NewHandOver(d *runner.Docker, helpers *volumes.Helpers, v *volumes.Volumes, n names.Names, door Door,
	now func() time.Time, log *slog.Logger) *HandOver {
	if now == nil {
		now = time.Now
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &HandOver{docker: d, helpers: helpers, volumes: v, names: n, door: door, now: now, log: log}
}

// --- the hand-over ---------------------------------------------------------------------------

// HandOver is one tick: read, guard, adopt, rewrite. It answers what the
// credential volume holds afterwards. Never panics.
func (h *HandOver) HandOver(ctx context.Context, image string) Kind {
	h.mu.Lock()
	defer h.mu.Unlock()
	volume := h.volumes.Credential()
	file := h.read(ctx, image, volume)
	switch file.Kind {
	case KindPlaceholder:
		h.heal(ctx, image, file)
		return KindPlaceholder
	case KindReal:
	default:
		return file.Kind
	}
	expiresAt, stated := jsonInt(file.oauth, "expiresAt")
	now := h.now()
	nowMillis := now.UnixMilli()
	expiringSoon := stated && expiresAt > nowMillis && expiresAt <= now.Add(MinRemaining).UnixMilli()
	if !stated || expiringSoon {
		why := "states no expiry"
		if stated {
			why = fmt.Sprintf("expires within %d h", int(MinRemaining.Hours()))
		}
		h.log.Info(fmt.Sprintf("system-runner does not hand the claude login on %s to qits-egress yet: it %s, and"+
			" Claude Code may refresh it meanwhile; the next login probe asks again", volume, why))
		return KindReal
	}
	if blocked := h.Guard(ctx); blocked != "" {
		h.log.Info(fmt.Sprintf("system-runner keeps the claude login on %s and does not hand it to qits-egress yet: %s;"+
			" the next login probe asks again", volume, blocked))
		return KindReal
	}
	adopted, ok := h.put(ctx, ModeAdopt, file, volume)
	if !ok {
		return KindReal
	}
	if adopted == 409 && !h.egressHoldsAUsableLogin(ctx, volume) {
		return KindReal
	}
	how := "it held one already"
	if adopted == 204 {
		how = "adopted"
	}
	sent := file
	for round := 1; round <= Rounds; round++ {
		now := h.read(ctx, image, volume)
		if now.Kind == KindPlaceholder {
			// A sign-in finished meanwhile: what qits-egress holds is its, and the volume is done.
			return KindPlaceholder
		}
		if now.Kind != KindReal {
			h.log.Warn(fmt.Sprintf("system-runner handed the claude login on %s to qits-egress (%s), but read the file"+
				" again as %s; it is left as it is", volume, how, now.Kind))
			if now.Kind == KindUnreadable {
				return KindReal
			}
			return now.Kind
		}
		if now.tokens() != sent.tokens() {
			// Claude Code refreshed meanwhile: the tokens sent may already be spent.
			h.log.Info(fmt.Sprintf("system-runner found the claude login on %s refreshed since it was sent to"+
				" qits-egress; it sends the new one (round %d of %d)", volume, round, Rounds))
			if status, ok := h.put(ctx, ModeReplace, now, volume); !ok || status != 204 {
				return KindReal
			}
			sent = now
			how = "replaced after a refresh"
			continue
		}
		written := h.write(ctx, image, volume, placeholderFor(now), now.fileSHA)
		if written.OK() {
			h.log.Info(fmt.Sprintf("system-runner handed the claude login on %s to qits-egress (%s); the volume holds"+
				" the placeholder", volume, how))
			return KindPlaceholder
		}
		if !written.TimedOut && written.ExitCode == ChangedExit {
			continue
		}
		timedOut := ""
		if written.TimedOut {
			timedOut = ", timed out"
		}
		h.log.Warn(fmt.Sprintf("system-runner handed the claude login on %s to qits-egress (%s) but could not write the"+
			" placeholder (exit %d%s): %s", volume, how, written.ExitCode, timedOut, names.Brief(written.Stderr)))
		return KindReal
	}
	h.log.Warn(fmt.Sprintf("system-runner leaves the real claude login on %s this tick: it changed in each of %d"+
		" rounds between the PUT and the rename", volume, Rounds))
	return KindReal
}

// egressHoldsAUsableLogin: after a 409 to the adoption, whether the login
// qits-egress already holds is one it can use (held:true, usable not false; a
// status without usable counts as usable). Never logs a body.
func (h *HandOver) egressHoldsAUsableLogin(ctx context.Context, volume string) bool {
	var why string
	answer, err := h.door.Get(ctx)
	switch {
	case err != nil:
		why = "its status door could not be asked (" + errorKind(err) + ")"
	case answer.Status != 200:
		why = fmt.Sprintf("its status door answered %d", answer.Status)
	default:
		status, ok := jsonObject(answer.Body)
		switch {
		case !ok:
			why = "its status door could not be asked (not a JSON object)"
		case status["held"] != true:
			why = "its status door says it holds none"
		case status["usable"] == false:
			why = "its status door says usable:false"
		default:
			return true
		}
	}
	h.log.Warn(fmt.Sprintf("qits-egress holds a login it cannot use; the live login on %s stays (%s); the next login"+
		" probe asks again", volume, why))
	return false
}

// put is PUT …?mode=<mode> with login: the status when the hand-over goes on
// with it (adopt: 204 or 409; replace: 204), else ok false after a WARN.
func (h *HandOver) put(ctx context.Context, mode string, login Credential, volume string) (int, bool) {
	answer, err := h.door.Put(ctx, mode, Body(login))
	if err != nil {
		h.log.Warn(fmt.Sprintf("system-runner could not hand the claude login on %s to qits-egress (%s): %s",
			volume, mode, err.Error()))
		return 0, false
	}
	status := answer.Status
	if status != 204 && !(status == 409 && mode == ModeAdopt) {
		h.log.Warn(fmt.Sprintf("system-runner could not hand the claude login on %s to qits-egress (%s): it answered"+
			" %d; the file stays as it is", volume, mode, status))
		return 0, false
	}
	return status, true
}

// heal puts back whole a placeholder Claude Code has since written over (its
// blanked access token after a refresh that failed, say). Nothing real is on
// the volume, so no guard applies.
func (h *HandOver) heal(ctx context.Context, image string, file Credential) {
	if canonical(file.oauth) {
		return
	}
	volume := h.volumes.Credential()
	written := h.write(ctx, image, volume, placeholderFor(file), file.fileSHA)
	if written.OK() {
		h.log.Info("system-runner put the claude placeholder on " + volume + " back whole")
		return
	}
	h.log.Warn(fmt.Sprintf("system-runner could not put the claude placeholder on %s back whole (exit %d): %s",
		volume, written.ExitCode, names.Brief(written.Stderr)))
}

// Guard is why the hand-over may not happen now, "" when every container
// mounting the credential volume (running or stopped) runs a hooked image
// and, running, holds a trust anchor. A docker call that fails is a reason too.
func (h *HandOver) Guard(ctx context.Context) string {
	volume := h.volumes.Credential()
	argv, err := h.docker.Argv.PsFiltered(true, []string{"volume=" + volume}, PsFormat)
	if err != nil {
		return "docker would not list the containers mounting " + volume + ": " + err.Error()
	}
	listed := h.docker.Run(ctx, argv)
	if !listed.OK() || listed.StdoutTruncated {
		return fmt.Sprintf("docker would not list the containers mounting %s (exit %d): %s",
			volume, listed.ExitCode, names.Brief(listed.Stderr))
	}
	var unhooked, stopped, unanchored []string
	for _, line := range strings.Split(listed.Stdout, "\n") {
		row := strings.TrimSpace(line)
		if row == "" {
			continue
		}
		parts := strings.SplitN(row, " ", 3)
		id := parts[0]
		state := ""
		if len(parts) > 1 {
			state = parts[1]
		}
		name := id
		if len(parts) > 2 && strings.TrimSpace(parts[2]) != "" {
			name = strings.TrimSpace(parts[2])
		}
		if h.names.IsSessionFiles(name) {
			// the runner's own helper (qits-4739): it only makes empty mount
			// points and is gone in a moment, so it needs no hook and no anchor
			continue
		}
		switch {
		case !h.hooked(ctx, id):
			if state == stateRunning {
				unhooked = append(unhooked, name)
			} else {
				unhooked = append(unhooked, name+" ("+state+")")
			}
		case state != stateRunning:
			if state == "" {
				state = "not running"
			}
			stopped = append(stopped, name+" ("+state+")")
		case !h.anchored(ctx, id):
			unanchored = append(unanchored, name)
		}
	}
	var reasons []string
	if len(unhooked) > 0 {
		reasons = append(reasons, "without an image labelled "+HookLabel+"=1: "+strings.Join(unhooked, ", "))
	}
	if len(stopped) > 0 {
		reasons = append(reasons, "not running, so their trust anchor cannot be checked (start or remove them): "+
			strings.Join(stopped, ", "))
	}
	if len(unanchored) > 0 {
		reasons = append(reasons, "running without a platform trust anchor in "+Anchors+": "+strings.Join(unanchored, ", "))
	}
	return strings.Join(reasons, "; ")
}

// hooked: whether the container's own image, by the id it was created from
// (never a tag that may have moved since), carries HookLabel=1.
func (h *HandOver) hooked(ctx context.Context, id string) bool {
	argv, err := h.docker.Argv.InspectTypeContainerFormat(id, "{{.Image}}")
	if err != nil {
		return false
	}
	image := h.docker.Run(ctx, argv)
	imageID := ""
	if image.OK() {
		imageID = strings.TrimSpace(image.Stdout)
	}
	if imageID == "" {
		return false
	}
	argv, err = h.docker.Argv.ImageInspectFormat(imageID, `{{index .Config.Labels "`+HookLabel+`"}}`)
	if err != nil {
		return false
	}
	label := h.docker.Run(ctx, argv)
	return label.OK() && strings.TrimSpace(label.Stdout) == "1"
}

// anchored: whether Anchors in the running container is non-empty and holds a certificate.
func (h *HandOver) anchored(ctx context.Context, id string) bool {
	argv, err := h.docker.Argv.Exec(id, []string{"sh", "-c", AnchorCheck})
	if err != nil {
		return false
	}
	return h.docker.Run(ctx, argv).OK()
}

// --- the sign-in -----------------------------------------------------------------------------

// Replace takes a fresh sign-in's login off home (the throwaway volume its auth
// login wrote into), stores it with PUT …?mode=replace, and only then writes
// the placeholder to the credential volume. "" on success, else why the
// sign-in failed. ended is asked right before the PUT: a sign-in cancelled or
// expired while its login was read stores nothing.
func (h *HandOver) Replace(ctx context.Context, image, home string, ended func() bool) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	login := h.read(ctx, image, home)
	if login.Kind != KindReal {
		return "the claude login left no credential to hand to qits-egress (" + strings.ToLower(string(login.Kind)) + ")"
	}
	if ended() {
		return "the sign-in ended before its login was handed to qits-egress"
	}
	answer, err := h.door.Put(ctx, ModeReplace, Body(login))
	if err != nil {
		return "could not hand the new claude login to qits-egress: " + err.Error()
	}
	if answer.Status != 204 {
		return fmt.Sprintf("qits-egress refused the new claude login: it answered %d", answer.Status)
	}
	volume := h.volumes.Credential()
	written := h.write(ctx, image, volume, placeholderFor(login), "")
	if !written.OK() {
		return fmt.Sprintf("qits-egress holds the new claude login, but the placeholder could not be written to %s (exit %d): %s",
			volume, written.ExitCode, names.Brief(written.Stderr))
	}
	h.log.Info("system-runner handed a new claude login to qits-egress; " + volume + " holds the placeholder")
	return ""
}

// --- the login state -------------------------------------------------------------------------

// OnVolume is what the credential volume holds now; the sign-in's first question.
func (h *HandOver) OnVolume(ctx context.Context, image string) Kind {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.read(ctx, image, h.volumes.Credential()).Kind
}

// EgressPresence is Claude's login while the volume holds the placeholder:
// qits-egress's held and lastRefreshError.
func (h *HandOver) EgressPresence(ctx context.Context) protocol.LoginPresence {
	answer, err := h.door.Get(ctx)
	if err != nil {
		h.log.Warn("system-runner could not ask qits-egress for the claude login: " + err.Error())
		return protocol.LoginUnknown
	}
	return Presence(answer, h.log)
}

// Presence is GET …/claude-credential's answer, read as Claude's login.
func Presence(answer Answer, log *slog.Logger) protocol.LoginPresence {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if answer.Status != 200 {
		log.Warn(fmt.Sprintf("system-runner asked qits-egress for the claude login and got %d", answer.Status))
		return protocol.LoginUnknown
	}
	status, ok := jsonObject(answer.Body)
	if !ok {
		log.Warn("system-runner could not read qits-egress's claude login state")
		return protocol.LoginUnknown
	}
	if status["held"] != true {
		log.Info("qits-egress holds no claude login: claude reads ABSENT")
		return protocol.LoginAbsent
	}
	if text, ok := status["lastRefreshError"].(string); ok && strings.TrimSpace(text) != "" {
		log.Warn("qits-egress holds the claude login but its last refresh failed, so claude reads ABSENT: " +
			names.Brief(text))
		return protocol.LoginAbsent
	}
	return protocol.LoginPresent
}

// --- the file --------------------------------------------------------------------------------

// read is the file on volume. Never logs what it read.
func (h *HandOver) read(ctx context.Context, image, volume string) Credential {
	r := h.run(ctx, image, volume, ModeRead, "", "")
	if !r.TimedOut && r.ExitCode == MissingExit {
		return Credential{Kind: KindMissing}
	}
	if !r.OK() || r.StdoutTruncated {
		// Only the exit code: what the run printed may be part of the file.
		timedOut := ""
		if r.TimedOut {
			timedOut = ", timed out"
		}
		h.log.Warn(fmt.Sprintf("system-runner could not read the claude login on %s (exit %d%s)", volume, r.ExitCode, timedOut))
		return Credential{Kind: KindUnreadable}
	}
	out := r.Stdout
	newline := strings.IndexByte(out, '\n')
	sha := ""
	if newline >= 0 {
		sha = strings.TrimSpace(out[:newline])
	}
	if !sha256Hex.MatchString(sha) {
		h.log.Warn("system-runner could not read the claude login on " + volume + " (no digest)")
		return Credential{Kind: KindUnreadable}
	}
	file := ParseCredential(out[newline+1:], h.log)
	file.fileSHA = sha
	return file
}

// ParseCredential classifies .credentials.json's text. Never logs it.
func ParseCredential(text string, log *slog.Logger) Credential {
	file, ok := rawObject([]byte(strings.TrimSpace(text)))
	if !ok {
		// Never the parser's message: it may quote the input.
		if log != nil {
			log.Warn("system-runner found a claude credential file that is not a JSON object")
		}
		return Credential{Kind: KindUnreadable}
	}
	oauth, ok := rawObject(file["claudeAiOauth"])
	if !ok {
		return Credential{Kind: KindEmpty}
	}
	access, _ := jsonString(oauth, "accessToken")
	refresh, _ := jsonString(oauth, "refreshToken")
	if access == Placeholder || refresh == Placeholder {
		return Credential{Kind: KindPlaceholder, oauth: oauth}
	}
	if strings.TrimSpace(access) == "" {
		return Credential{Kind: KindEmpty, oauth: oauth}
	}
	return Credential{Kind: KindReal, oauth: oauth}
}

// Body is the PUT's body: Fields of the login, those it has, in that order.
// It carries tokens: never logged.
func Body(login Credential) string {
	var b bytes.Buffer
	b.WriteByte('{')
	first := true
	for _, field := range Fields {
		raw, ok := login.oauth[field]
		if !ok {
			continue
		}
		if !first {
			b.WriteByte(',')
		}
		first = false
		key, _ := json.Marshal(field)
		b.Write(key)
		b.WriteByte(':')
		if err := json.Compact(&b, raw); err != nil {
			b.WriteString("null")
		}
	}
	b.WriteByte('}')
	return b.String()
}

// placeholderFor is the placeholder file for from: both tokens Placeholder,
// both expiries 2100-01-01, the scopes (strings only), subscription type and
// tier copied: Remote Control checks the scopes locally. Holds no secret.
func placeholderFor(from Credential) string {
	var b bytes.Buffer
	b.WriteString(`{"claudeAiOauth":{"accessToken":"` + Placeholder + `","refreshToken":"` + Placeholder +
		`","expiresAt":` + strconv.FormatInt(PlaceholderExpiresAt, 10) +
		`,"refreshTokenExpiresAt":` + strconv.FormatInt(PlaceholderExpiresAt, 10) + `,"scopes":[`)
	var scopes []json.RawMessage
	if raw, ok := from.oauth["scopes"]; ok {
		_ = json.Unmarshal(raw, &scopes)
	}
	n := 0
	for _, scope := range scopes {
		var s string
		if len(scope) > 0 && scope[0] == '"' && json.Unmarshal(scope, &s) == nil {
			if n > 0 {
				b.WriteByte(',')
			}
			b.WriteString(quote(s))
			n++
		}
	}
	b.WriteByte(']')
	for _, copied := range []string{"subscriptionType", "rateLimitTier"} {
		if value, ok := jsonString(from.oauth, copied); ok {
			b.WriteString(`,"` + copied + `":` + quote(value))
		}
	}
	b.WriteString("}}")
	return b.String()
}

// canonical reports whether oauth is the placeholder exactly as placeholderFor writes it.
func canonical(oauth map[string]json.RawMessage) bool {
	access, _ := jsonString(oauth, "accessToken")
	refresh, _ := jsonString(oauth, "refreshToken")
	expires, ok1 := jsonInt(oauth, "expiresAt")
	refreshExpires, ok2 := jsonInt(oauth, "refreshTokenExpiresAt")
	return access == Placeholder && refresh == Placeholder && ok1 && expires == PlaceholderExpiresAt &&
		ok2 && refreshExpires == PlaceholderExpiresAt
}

func (h *HandOver) write(ctx context.Context, image, volume, content, expectSHA string) runner.DockerResult {
	return h.run(ctx, image, volume, ModeWrite, content, expectSHA)
}

func (h *HandOver) run(ctx context.Context, image, volume, mode, content, expectSHA string) runner.DockerResult {
	spec, err := h.Spec(image, volume, mode, content, expectSHA)
	if err != nil {
		return runner.DockerResult{ExitCode: -1, Stderr: err.Error()}
	}
	return h.helpers.Run(ctx, spec, h.docker.Deadline)
}

// Spec is docker run --rm --name <claude-credential>-<suffix> --label
// <owner> --user 1000 --entrypoint bash -v <volume>:/claude-home -e
// HOME=/claude-home -e CLAUDE_CONFIG_DIR=/claude-home/.claude [-e
// QITS_CLAUDE_CREDENTIAL=<placeholder> [-e QITS_CLAUDE_CREDENTIAL_SHA256=<sha>]]
// <image> -c <CredentialScript> qits-claude-credential <mode>. Only the
// placeholder is ever passed in: a real login is read out, never written in.
func (h *HandOver) Spec(image, volume, mode, content, expectSHA string) (docker.HostRunSpec, error) {
	if strings.TrimSpace(image) == "" {
		return docker.HostRunSpec{}, fmt.Errorf("%s", NoImage)
	}
	run := h.helpers.Removed(image, h.helpers.Name(h.names.ClaudeCredential())).
		User(ProbeUser).
		Entrypoint("bash").
		Volume(volume+":"+ClaudeHome).
		Env("HOME", ClaudeHome).
		Env("CLAUDE_CONFIG_DIR", ClaudeConfigDir)
	if content != "" {
		run.Env(ContentEnv, content)
	}
	if expectSHA != "" {
		run.Env(ExpectEnv, expectSHA)
	}
	return run.Args("-c", CredentialScript, CredentialScriptName, mode).Build(), nil
}

// --- JSON, without ever quoting the input --------------------------------------------------

func rawObject(raw []byte) (map[string]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(trimmed, &m) != nil {
		return nil, false
	}
	return m, true
}

func jsonObject(text string) (map[string]any, bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "{") {
		return nil, false
	}
	var m map[string]any
	if json.Unmarshal([]byte(trimmed), &m) != nil {
		return nil, false
	}
	return m, true
}

func jsonString(o map[string]json.RawMessage, key string) (string, bool) {
	raw := bytes.TrimSpace(o[key])
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// jsonInt is a number's long value (truncated, as Java's Number.longValue).
func jsonInt(o map[string]json.RawMessage, key string) (int64, bool) {
	raw := bytes.TrimSpace(o[key])
	if len(raw) == 0 || !(raw[0] == '-' || (raw[0] >= '0' && raw[0] <= '9')) {
		return 0, false
	}
	var n json.Number
	if json.Unmarshal(raw, &n) != nil {
		return 0, false
	}
	if i, err := n.Int64(); err == nil {
		return i, true
	}
	f, err := n.Float64()
	if err != nil || math.IsNaN(f) {
		return 0, false
	}
	return int64(f), true
}

func quote(s string) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	_ = e.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}

func sha256Of(s string) string {
	d := sha256.Sum256([]byte(s))
	return hex.EncodeToString(d[:])
}

// errorKind is what an error is, never what it says: Java's getClass().getSimpleName().
func errorKind(err error) string {
	return strings.TrimPrefix(fmt.Sprintf("%T", err), "*")
}

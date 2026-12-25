package signin

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// AgyHandOver moves the node's Antigravity (AGY) OAuth login into qits-egress
// (qits-5265), mirroring HandOver for Claude. Once handed over, the shared
// credential volume holds only a placeholder JSON (`qits-egress-placeholder`),
// and qits-egress injects the real access token and answers synthetic OAuth
// refreshes for every agent container.
type AgyHandOver struct {
	docker   *runner.Docker
	helpers  *volumes.Helpers
	volumes  *volumes.Volumes
	names    names.Names
	door     Door
	guard    func(ctx context.Context) string
	now      func() time.Time
	log      *slog.Logger
	mu       sync.Mutex
}

const (
	AgyCredentialScriptName = "qits-agy-credential"
	AgyContentEnv           = "QITS_AGY_CREDENTIAL"
	AgyFileEnv              = "QITS_AGY_CREDENTIAL_FILE"
	AgyExpectEnv            = "QITS_AGY_CREDENTIAL_SHA256"
	AgyTokenUnified         = "antigravity-oauth-token-unified"
	AgyTokenLegacy          = "antigravity-oauth-token"
	AgyPlaceholderExpiry    = "2100-01-01T00:00:00Z"
)

// AgyCredentialScript reads or atomically rewrites the Antigravity OAuth token
// file under $HOME/.gemini/antigravity-cli (checking unified first, then legacy).
var AgyCredentialScript = strings.Join([]string{
	`set -u`,
	`dir="${HOME:?HOME is not set}/.gemini/antigravity-cli"`,
	`case "${1:-}" in`,
	`  ` + ModeRead + `)`,
	`    name="` + AgyTokenLegacy + `"`,
	`    f="$dir/$name"`,
	`    [ -f "$f" ] || exit ` + strconv.Itoa(MissingExit),
	`    h=$(sha256sum < "$f") || exit 1`,
	`    printf '%s\n%s\n' "$name" "${h%% *}"`,
	`    exec cat -- "$f"`,
	`    ;;`,
	`  ` + ModeWrite + `)`,
	`    mkdir -p "$dir" || exit 1`,
	`    name="` + AgyTokenLegacy + `"`,
	`    f="$dir/$name"`,
	`    t="$f.qits-egress.$$"`,
	`    umask 077`,
	`    printf '%s\n' "$` + AgyContentEnv + `" > "$t" && chmod 600 "$t" \`,
	`      || { rm -f "$t"; echo "$0: could not write $t" >&2; exit 1; }`,
	`    if [ -n "${` + AgyExpectEnv + `:-}" ]; then`,
	`      h=$( [ -e "$f" ] && sha256sum < "$f" )`,
	`      if [ "${h%% *}" != "$` + AgyExpectEnv + `" ]; then`,
	`        rm -f "$t"; echo "$0: $f changed since it was read" >&2; exit ` + strconv.Itoa(ChangedExit),
	`      fi`,
	`    fi`,
	`    if mv -f "$t" "$f"; then`,
	`      rm -f "$dir/` + AgyTokenUnified + `" 2>/dev/null || true`,
	`      exit 0`,
	`    fi`,
	`    rm -f "$t"`,
	`    echo "$0: could not write $f" >&2`,
	`    exit 1`,
	`    ;;`,
	`esac`,
	`echo "$0: no mode" >&2`,
	`exit 2`,
	``,
}, "\n")

// AgyCredential is a parsed Antigravity OAuth file. Its String never prints tokens.
type AgyCredential struct {
	Kind         Kind
	fileName     string
	fileSHA      string
	accessToken  string
	refreshToken string
	expiresAt    *int64 // epoch millis
	authMethod   string
	idTokenEmail string
}

func (c AgyCredential) String() string { return "AgyCredential[" + string(c.Kind) + "]" }
func (c AgyCredential) GoString() string { return c.String() }

func (c AgyCredential) tokens() string {
	return sha256Of(c.accessToken + "\x00" + c.refreshToken)
}

// NewAgyHandOver builds an AgyHandOver sharing guard (from HandOver.Guard).
func NewAgyHandOver(d *runner.Docker, helpers *volumes.Helpers, v *volumes.Volumes, n names.Names, door Door,
	guard func(context.Context) string, now func() time.Time, log *slog.Logger) *AgyHandOver {
	if now == nil {
		now = time.Now
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &AgyHandOver{docker: d, helpers: helpers, volumes: v, names: n, door: door, guard: guard, now: now, log: log}
}

// HandOver moves a real AGY login off the shared credential volume into qits-egress
// and rewrites the volume file to the placeholder.
func (h *AgyHandOver) HandOver(ctx context.Context, image string) Kind {
	h.mu.Lock()
	defer h.mu.Unlock()
	volume := h.volumes.Credential()
	file := h.read(ctx, image, volume)
	switch file.Kind {
	case KindPlaceholder:
		return KindPlaceholder
	case KindMissing:
		return h.join(ctx, image, volume)
	case KindReal:
	default:
		return file.Kind
	}
	if h.guard != nil {
		if blocked := h.guard(ctx); blocked != "" {
			h.log.Info(fmt.Sprintf("system-runner keeps the agy login on %s and does not hand it to qits-egress yet: %s;"+
				" the next login probe asks again", volume, blocked))
			return KindReal
		}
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
			return KindPlaceholder
		}
		if now.Kind != KindReal {
			h.log.Warn(fmt.Sprintf("system-runner handed the agy login on %s to qits-egress (%s), but read the file"+
				" again as %s; it is left as it is", volume, how, now.Kind))
			if now.Kind == KindUnreadable {
				return KindReal
			}
			return now.Kind
		}
		if now.tokens() != sent.tokens() {
			if status, ok := h.put(ctx, ModeReplace, now, volume); !ok || status != 204 {
				return KindReal
			}
			sent = now
			how = "replaced after a refresh"
			continue
		}
		written := h.write(ctx, image, volume, now.fileName, agyPlaceholderFor(now), now.fileSHA)
		if written.OK() {
			h.log.Info(fmt.Sprintf("system-runner handed the agy login on %s to qits-egress (%s); the volume holds"+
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
		h.log.Warn(fmt.Sprintf("system-runner handed the agy login on %s to qits-egress (%s) but could not write the"+
			" placeholder (exit %d%s): %s", volume, how, written.ExitCode, timedOut, names.Brief(written.Stderr)))
		return KindReal
	}
	return KindReal
}

// join writes the placeholder on a volume without a login once qits-egress holds
// one: a sign-in on one target is for all of them.
func (h *AgyHandOver) join(ctx context.Context, image, volume string) Kind {
	if h.EgressPresence(ctx) != protocol.LoginPresent {
		return KindMissing
	}
	written := h.write(ctx, image, volume, AgyTokenLegacy, agyPlaceholderFor(AgyCredential{}), "")
	if !written.OK() {
		h.log.Warn(fmt.Sprintf("qits-egress holds an agy login, but the placeholder could not be written to %s (exit %d): %s",
			volume, written.ExitCode, names.Brief(written.Stderr)))
		return KindMissing
	}
	h.log.Info("system-runner wrote the agy placeholder on " + volume + ": qits-egress holds the login")
	return KindPlaceholder
}

// Replace reads a fresh sign-in's AGY login off the throwaway volume home, hands it to
// qits-egress with PUT ?mode=replace, and writes the placeholder onto the shared volume.
func (h *AgyHandOver) Replace(ctx context.Context, image, home string, ended func() bool) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	login := h.read(ctx, image, home)
	if login.Kind != KindReal {
		return "the agy login left no credential to hand to qits-egress (" + strings.ToLower(string(login.Kind)) + ")"
	}
	if ended() {
		return "the sign-in ended before its login was handed to qits-egress"
	}
	answer, err := h.door.Put(ctx, ModeReplace, AgyBody(login))
	if err != nil {
		return "could not hand the new agy login to qits-egress: " + err.Error()
	}
	if answer.Status != 204 {
		return fmt.Sprintf("qits-egress refused the new agy login: it answered %d", answer.Status)
	}
	volume := h.volumes.Credential()
	fileName := AgyTokenLegacy
	written := h.write(ctx, image, volume, fileName, agyPlaceholderFor(login), "")
	if !written.OK() {
		return fmt.Sprintf("qits-egress holds the new agy login, but the placeholder could not be written to %s (exit %d): %s",
			volume, written.ExitCode, names.Brief(written.Stderr))
	}
	h.log.Info("system-runner handed a new agy login to qits-egress; " + volume + " holds the placeholder")
	return ""
}

// OnVolume classifies the AGY token currently on the shared credential volume.
func (h *AgyHandOver) OnVolume(ctx context.Context, image string) Kind {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.read(ctx, image, h.volumes.Credential()).Kind
}

// EgressPresence asks GET /egress/api/agy-credential for the AGY login state.
func (h *AgyHandOver) EgressPresence(ctx context.Context) protocol.LoginPresence {
	answer, err := h.door.Get(ctx)
	if err != nil {
		h.log.Warn("system-runner could not ask qits-egress for the agy login: " + err.Error())
		return protocol.LoginUnknown
	}
	return AgyPresence(answer, h.log)
}

// AgyPresence interprets GET /egress/api/agy-credential's response.
func AgyPresence(answer Answer, log *slog.Logger) protocol.LoginPresence {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if answer.Status != 200 {
		log.Warn(fmt.Sprintf("system-runner asked qits-egress for the agy login and got %d", answer.Status))
		return protocol.LoginUnknown
	}
	status, ok := jsonObject(answer.Body)
	if !ok {
		log.Warn("system-runner could not read qits-egress's agy login state")
		return protocol.LoginUnknown
	}
	if status["held"] != true {
		log.Info("qits-egress holds no agy login: agy reads ABSENT")
		return protocol.LoginAbsent
	}
	if text, ok := status["lastRefreshError"].(string); ok && strings.TrimSpace(text) != "" {
		log.Warn("qits-egress holds the agy login but its last refresh failed, so agy reads ABSENT: " +
			names.Brief(text))
		return protocol.LoginAbsent
	}
	return protocol.LoginPresent
}

func (h *AgyHandOver) egressHoldsAUsableLogin(ctx context.Context, volume string) bool {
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
	h.log.Warn(fmt.Sprintf("qits-egress holds an agy login it cannot use; the live login on %s stays (%s); the next login"+
		" probe asks again", volume, why))
	return false
}

func (h *AgyHandOver) put(ctx context.Context, mode string, login AgyCredential, volume string) (int, bool) {
	answer, err := h.door.Put(ctx, mode, AgyBody(login))
	if err != nil {
		h.log.Warn(fmt.Sprintf("system-runner could not hand the agy login on %s to qits-egress (%s): %s",
			volume, mode, err.Error()))
		return 0, false
	}
	status := answer.Status
	if status != 204 && !(status == 409 && mode == ModeAdopt) {
		h.log.Warn(fmt.Sprintf("system-runner could not hand the agy login on %s to qits-egress (%s): it answered"+
			" %d; the file stays as it is", volume, mode, status))
		return 0, false
	}
	return status, true
}

func (h *AgyHandOver) read(ctx context.Context, image, volume string) AgyCredential {
	r := h.run(ctx, image, volume, ModeRead, "", "", "")
	if !r.TimedOut && r.ExitCode == MissingExit {
		return AgyCredential{Kind: KindMissing}
	}
	if !r.OK() || r.StdoutTruncated {
		timedOut := ""
		if r.TimedOut {
			timedOut = ", timed out"
		}
		h.log.Warn(fmt.Sprintf("system-runner could not read the agy login on %s (exit %d%s)", volume, r.ExitCode, timedOut))
		return AgyCredential{Kind: KindUnreadable}
	}
	parts := strings.SplitN(r.Stdout, "\n", 3)
	if len(parts) < 3 {
		h.log.Warn("system-runner could not read the agy login on " + volume + " (truncated header)")
		return AgyCredential{Kind: KindUnreadable}
	}
	fileName := strings.TrimSpace(parts[0])
	sha := strings.TrimSpace(parts[1])
	if !sha256Hex.MatchString(sha) {
		h.log.Warn("system-runner could not read the agy login on " + volume + " (no digest)")
		return AgyCredential{Kind: KindUnreadable}
	}
	file := ParseAgyCredential(parts[2], h.log)
	file.fileName = fileName
	file.fileSHA = sha
	return file
}

// ParseAgyCredential classifies an Antigravity OAuth token file (nested or flat JSON).
// Never logs tokens.
func ParseAgyCredential(text string, log *slog.Logger) AgyCredential {
	top, ok := rawObject([]byte(strings.TrimSpace(text)))
	if !ok {
		if log != nil {
			log.Warn("system-runner found an agy credential file that is not a JSON object")
		}
		return AgyCredential{Kind: KindUnreadable}
	}
	authMethod, _ := jsonString(top, "auth_method")
	email, _ := jsonString(top, "id_token_email")

	tokObj := top
	if nested, ok := rawObject(top["token"]); ok {
		tokObj = nested
	}
	access, _ := jsonString(tokObj, "access_token")
	refresh, _ := jsonString(tokObj, "refresh_token")
	if access == Placeholder || refresh == Placeholder {
		return AgyCredential{
			Kind:         KindPlaceholder,
			accessToken:  access,
			refreshToken: refresh,
			authMethod:   authMethod,
			idTokenEmail: email,
		}
	}
	if strings.TrimSpace(access) == "" || strings.TrimSpace(refresh) == "" {
		return AgyCredential{Kind: KindEmpty}
	}
	var expiresAt *int64
	if rawExp, ok := jsonString(tokObj, "expiry"); ok && rawExp != "" {
		if t, err := time.Parse(time.RFC3339Nano, rawExp); err == nil {
			ms := t.UTC().UnixMilli()
			expiresAt = &ms
		} else if t, err := time.Parse(time.RFC3339, rawExp); err == nil {
			ms := t.UTC().UnixMilli()
			expiresAt = &ms
		}
	}
	return AgyCredential{
		Kind:         KindReal,
		accessToken:  access,
		refreshToken: refresh,
		expiresAt:    expiresAt,
		authMethod:   authMethod,
		idTokenEmail: email,
	}
}

// AgyBody builds the PUT /egress/api/agy-credential JSON body. Never log it.
func AgyBody(login AgyCredential) string {
	payload := map[string]any{
		"accessToken":  login.accessToken,
		"refreshToken": login.refreshToken,
	}
	if login.expiresAt != nil {
		payload["expiresAt"] = *login.expiresAt
	}
	if login.authMethod != "" {
		payload["authMethod"] = login.authMethod
	}
	if login.idTokenEmail != "" {
		payload["idTokenEmail"] = login.idTokenEmail
	}
	raw, _ := json.Marshal(payload)
	return string(raw)
}

func agyPlaceholderFor(login AgyCredential) string {
	authMethod := login.authMethod
	if authMethod == "" {
		authMethod = "consumer"
	}
	out := map[string]any{
		"auth_method": authMethod,
		"token": map[string]any{
			"access_token":  Placeholder,
			"refresh_token": Placeholder,
			"token_type":    "Bearer",
			"expires_in":    3599,
			"expiry":        AgyPlaceholderExpiry,
		},
	}
	if login.idTokenEmail != "" {
		out["id_token_email"] = login.idTokenEmail
	}
	raw, _ := json.Marshal(out)
	return string(raw)
}

func (h *AgyHandOver) write(ctx context.Context, image, volume, fileName, content, expectSHA string) runner.DockerResult {
	return h.run(ctx, image, volume, ModeWrite, fileName, content, expectSHA)
}

func (h *AgyHandOver) run(ctx context.Context, image, volume, mode, fileName, content, expectSHA string) runner.DockerResult {
	b := h.helpers.Removed(image, h.helpers.Name(h.names.AgyCredential())).
		User(ProbeUser).
		Entrypoint("bash").
		Volume(volume + ":" + ClaudeHome).
		Env("HOME", ClaudeHome)
	if mode == ModeWrite {
		b.Env(AgyContentEnv, content)
		if fileName != "" {
			b.Env(AgyFileEnv, fileName)
		}
		if expectSHA != "" {
			b.Env(AgyExpectEnv, expectSHA)
		}
	}
	spec := b.Args("-c", AgyCredentialScript, AgyCredentialScriptName, mode).Build()
	return h.helpers.Run(ctx, spec, h.docker.Deadline)
}

package signin

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

const (
	// NoImage is why a probe or a sign-in cannot run when Ack.probeImage is not set.
	NoImage = "the host named no probe image"
	// ProbeDeadline is each probe's: a claude auth status that has not answered by then is not answering.
	ProbeDeadline = 30 * time.Second
	// ProbeUser is the user every probe runs as: the workspace image's own.
	ProbeUser = "1000"
	// ClaudeHome is where the credential volume is mounted.
	ClaudeHome = slots.ClaudeHome
	// ClaudeConfigDir is CLAUDE_CONFIG_DIR inside it.
	ClaudeConfigDir = ClaudeHome + "/.claude"
	// KimiHome is Kimi's home inside the agent home (KIMI_CODE_HOME), as every lease image reads it.
	KimiHome = ClaudeHome + "/.kimi-code"
	// KimiCheck is AgentAuthStatus's Kimi check, word for word: either credential layout.
	KimiCheck = `test -f "$KIMI_CODE_HOME/credentials" || test -f "$KIMI_CODE_HOME/credentials/kimi-code.json"`
	// AgyCheck is Antigravity CLI's login check: signed in iff either the
	// unified (agy 1.6+) or legacy OAuth token file exists.
	AgyCheck = `test -f "$HOME/.gemini/antigravity-cli/antigravity-oauth-token-unified" || test -f "$HOME/.gemini/antigravity-cli/antigravity-oauth-token"`
)

// Pull is the runner's pull of an image under its registry login: "" on success, else docker's words.
type Pull func(ctx context.Context, image string) string

// Probe is whether the agent CLIs are logged in on this target's credential
// volume, presence only. Java: LoginProbe. It runs Ack.probeImage and pulls
// it when it is absent, under the runner's own login.
//
//   - Claude Code: claude auth status with HOME=/claude-home and
//     CLAUDE_CONFIG_DIR=/claude-home/.claude, read by loggedIn in the JSON it
//     prints, and PRESENT only once FirstRun's keys are there too (merged in
//     here; ABSENT when that fails, UNKNOWN when docker could not run it). A
//     signed-out CLI has them merged in as well and reads ABSENT whatever the
//     merge did. Before it, the hand-over (HandOver, qits-2665): while the
//     volume holds the placeholder, qits-egress's state is the login's;
//   - Kimi Code: the credential file's presence under /claude-home/.kimi-code;
//   - Antigravity CLI (agy): the OAuth token file's presence under
//     /claude-home/.gemini/antigravity-cli/antigravity-oauth-token.
//
// Nothing a probe prints is logged, kept or sent beyond the one presence each.
// A probe that could not run is UNKNOWN, never ABSENT: an operator told "not
// logged in" would log in again to fix a docker fault.
//
// Each probe container is <qits-system-runner-login-probe-<id8>>-<6 hex>
// (qits-4386: a name of its own per call), --rm, owner-labelled, user 1000.
type Probe struct {
	docker      *runner.Docker
	helpers     *volumes.Helpers
	volumes     *volumes.Volumes
	names       names.Names
	firstRun    *FirstRun
	handOver    *HandOver
	agyHandOver *AgyHandOver
	now         func() time.Time
	log         *slog.Logger
	mu          sync.Mutex
}

// NewProbe is the probe over d (whose deadline is the probe's), handOver nil
// when this runner keeps the login on the volume.
func NewProbe(d *runner.Docker, helpers *volumes.Helpers, v *volumes.Volumes, n names.Names, handOver *HandOver,
	now func() time.Time, log *slog.Logger) *Probe {
	if now == nil {
		now = time.Now
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Probe{docker: d, helpers: helpers, volumes: v, names: n, handOver: handOver, now: now, log: log,
		firstRun: NewFirstRun(d, helpers, v, n.FirstRun())}
}

// HandOver is the hand-over to qits-egress, nil when this runner keeps the login on the volume.
func (p *Probe) HandOver() *HandOver { return p.handOver }

// AgyHandOver is Antigravity's hand-over to qits-egress, nil when kept on the volume.
func (p *Probe) AgyHandOver() *AgyHandOver { return p.agyHandOver }

// SetAgyHandOver attaches an Antigravity hand-over to this probe.
func (p *Probe) SetAgyHandOver(h *AgyHandOver) { p.agyHandOver = h }

// FirstRun is the first-run keys, against the same volume under the same deadline.
func (p *Probe) FirstRun() *FirstRun { return p.firstRun }

// Probe runs both probes against image (Ack.probeImage, "" when the host named
// none), pulled with pull when it is not here.
func (p *Probe) Probe(ctx context.Context, image string, pull Pull) protocol.LoginState {
	p.mu.Lock()
	defer p.mu.Unlock()
	checkedAt := JavaInstant(p.now())
	volume := p.volumes.Credential()
	if cannot := p.Prepare(ctx, image, pull); cannot != "" {
		if cannot == NoImage {
			p.log.Info("system-runner's login probe cannot run: " + cannot)
		} else {
			p.log.Warn("system-runner's login probe cannot run: " + cannot)
		}
		return unknownState(checkedAt, volume)
	}
	claude := p.claudeState(ctx, image, true)
	switch claude {
	case protocol.LoginPresent:
		claude = p.firstRunKeys(ctx, image)
	case protocol.LoginAbsent:
		// The keys are not login state (qits-2088): a volume nobody signed in on
		// yet gets them too, so the lease that starts on it never stops at the
		// onboarding screen. Still ABSENT.
		p.seedFirstRunKeys(ctx, image)
	}
	kimi := Kimi(p.runProbe(ctx, p.kimiSpec, image))
	agy := p.agyState(ctx, image, true)
	p.log.Info(fmt.Sprintf("system-runner's login probe on %s: claude %s, kimi %s, agy %s", volume, claude, kimi, agy))
	return protocol.LoginState{Claude: claude, Kimi: kimi, Agy: agy, CheckedAt: &checkedAt, Volume: &volume}
}

// Prepare is why nothing can run against the credential volume with image: no
// image named, a pull that failed, a missing external volume, an own volume
// docker would not make. "" when the image is here and the volume is there.
func (p *Probe) Prepare(ctx context.Context, image string, pull Pull) string {
	return p.PrepareProgress(ctx, image, pull, nil)
}

// PrepareProgress is Prepare, calling onProgress (when non-nil) before slow steps such as pulling an image.
func (p *Probe) PrepareProgress(ctx context.Context, image string, pull Pull, onProgress func(string)) string {
	if strings.TrimSpace(image) == "" {
		return NoImage
	}
	if !p.imagePresent(ctx, image) {
		if onProgress != nil {
			onProgress("Pulling image " + image + "...")
		}
		why := "no registry login to pull with"
		if pull != nil {
			why = pull(ctx, image)
		}
		if why != "" {
			return "could not pull " + image + ": " + names.Brief(why)
		}
	}
	if p.volumes.CredentialExternal() {
		// The operator's credential volume: asked after, never made, so a
		// missing one stays missing rather than reading ABSENT out of an empty
		// volume docker would create.
		return p.volumes.CredentialMissing(ctx, p.docker)
	}
	home := p.volumes.EnsureNode(ctx, p.docker.Driver, p.volumes.Credential(), p.docker.Deadline)
	if !home.OK {
		return "no credential volume: " + home.Detail
	}
	return ""
}

// imagePresent is whether image is on this node; a reference the belt refuses is not. Java: NodeImages.present.
func (p *Probe) imagePresent(ctx context.Context, image string) bool {
	argv, err := p.docker.Argv.ImageInspectFormat(image, "{{.Id}}")
	if err != nil {
		return false
	}
	return p.docker.Run(ctx, argv).OK()
}

// ClaudeState is Claude's login: with the placeholder on the volume,
// qits-egress's state, else claude auth status. handOver runs the hand-over
// first; a sign-in only asks.
func (p *Probe) ClaudeState(ctx context.Context, image string, handOver bool) protocol.LoginPresence {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.claudeState(ctx, image, handOver)
}

// AgyState is Antigravity CLI's login on the credential volume (or qits-egress when handed over).
func (p *Probe) AgyState(ctx context.Context, image string) protocol.LoginPresence {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.agyState(ctx, image, false)
}

func (p *Probe) agyState(ctx context.Context, image string, handOver bool) protocol.LoginPresence {
	if p.agyHandOver != nil {
		var kind Kind
		if handOver {
			kind = p.agyHandOver.HandOver(ctx, image)
		} else {
			kind = p.agyHandOver.OnVolume(ctx, image)
		}
		if kind == KindPlaceholder {
			return p.agyHandOver.EgressPresence(ctx)
		}
	}
	return Agy(p.runProbe(ctx, p.agySpec, image))
}

func (p *Probe) claudeState(ctx context.Context, image string, handOver bool) protocol.LoginPresence {
	if p.handOver != nil {
		var kind Kind
		if handOver {
			kind = p.handOver.HandOver(ctx, image)
		} else {
			kind = p.handOver.OnVolume(ctx, image)
		}
		if kind == KindPlaceholder {
			return p.handOver.EgressPresence(ctx)
		}
	}
	return Claude(p.runProbe(ctx, p.claudeSpec, image))
}

// firstRunKeys: a logged-in Claude Code's first-run keys, PRESENT when they
// are there or merged in now, ABSENT when the merge ran and they are still
// missing, UNKNOWN when docker could not run it.
func (p *Probe) firstRunKeys(ctx context.Context, image string) protocol.LoginPresence {
	keys := p.firstRun.Ensure(ctx, image)
	if keys.OK() {
		return protocol.LoginPresent
	}
	presence := byExit(keys)
	p.log.Warn(fmt.Sprintf("system-runner's login probe: claude is logged in but its first-run keys are missing and"+
		" could not be written (exit %d), so it reads %s: %s", keys.ExitCode, presence, names.Brief(keys.Detail())))
	return presence
}

// seedFirstRunKeys merges a signed-out Claude Code's first-run keys in; a failure is logged, never read.
func (p *Probe) seedFirstRunKeys(ctx context.Context, image string) {
	if keys := p.firstRun.Ensure(ctx, image); !keys.OK() {
		p.log.Warn(fmt.Sprintf("system-runner's login probe could not write claude's first-run keys (exit %d): %s",
			keys.ExitCode, names.Brief(keys.Detail())))
	}
}

func (p *Probe) runProbe(ctx context.Context, spec func(image string) (docker.HostRunSpec, error), image string) runner.DockerResult {
	s, err := spec(image)
	if err != nil {
		return runner.DockerResult{ExitCode: -1, Stderr: err.Error()}
	}
	return p.helpers.Run(ctx, s, p.docker.Deadline)
}

// claudeSpec is docker run --rm --name <login-probe>-<suffix> --label <owner>
// --user 1000 --entrypoint claude -v <credential>:/claude-home -e
// HOME=/claude-home -e CLAUDE_CONFIG_DIR=/claude-home/.claude <image> auth status.
func (p *Probe) claudeSpec(image string) (docker.HostRunSpec, error) {
	return p.helpers.Removed(image, p.helpers.Name(p.names.LoginProbe())).
		User(ProbeUser).
		Entrypoint("claude").
		Volume(p.volumes.Credential()+":"+ClaudeHome).
		Env("HOME", ClaudeHome).
		Env("CLAUDE_CONFIG_DIR", ClaudeConfigDir).
		Args("auth", "status").
		Build(), nil
}

// kimiSpec is docker run --rm --name <login-probe>-<suffix> --label <owner>
// --user 1000 --entrypoint bash -v <credential>:/claude-home -e
// KIMI_CODE_HOME=/claude-home/.kimi-code <image> -c <KimiCheck>.
func (p *Probe) kimiSpec(image string) (docker.HostRunSpec, error) {
	return p.helpers.Removed(image, p.helpers.Name(p.names.LoginProbe())).
		User(ProbeUser).
		Entrypoint("bash").
		Volume(p.volumes.Credential()+":"+ClaudeHome).
		Env("KIMI_CODE_HOME", KimiHome).
		Args("-c", KimiCheck).
		Build(), nil
}

// agySpec is docker run --rm --name <login-probe>-<suffix> --label <owner>
// --user 1000 --entrypoint bash -v <credential>:/claude-home -e
// HOME=/claude-home <image> -c <AgyCheck>.
func (p *Probe) agySpec(image string) (docker.HostRunSpec, error) {
	return p.helpers.Removed(image, p.helpers.Name(p.names.LoginProbe())).
		User(ProbeUser).
		Entrypoint("bash").
		Volume(p.volumes.Credential()+":"+ClaudeHome).
		Env("HOME", ClaudeHome).
		Args("-c", AgyCheck).
		Build(), nil
}

// Claude is the workspaces runner's reading: the JSON's loggedIn wins whatever
// the exit code (a signed-out CLI exits non-zero and still prints it);
// without it, exit 0 is a login, a run docker could not make (125), whose
// command could not start (126, 127) or that timed out is UNKNOWN, and any
// other non-zero exit is the CLI saying no.
func Claude(r runner.DockerResult) protocol.LoginPresence {
	if !r.TimedOut && strings.Contains(r.Stdout, `"loggedIn"`) {
		if strings.Contains(strings.ReplaceAll(r.Stdout, " ", ""), `"loggedIn":true`) {
			return protocol.LoginPresent
		}
		return protocol.LoginAbsent
	}
	return byExit(r)
}

// Kimi is the Kimi check: exit 0 present, 1 absent, anything that was not the check running UNKNOWN.
func Kimi(r runner.DockerResult) protocol.LoginPresence { return byExit(r) }

// Agy is the Antigravity CLI check: exit 0 present, 1 absent, anything that was not the check running UNKNOWN.
func Agy(r runner.DockerResult) protocol.LoginPresence { return byExit(r) }

func byExit(r runner.DockerResult) protocol.LoginPresence {
	if r.TimedOut {
		return protocol.LoginUnknown
	}
	switch r.ExitCode {
	case 0:
		return protocol.LoginPresent
	case -1, 125, 126, 127:
		return protocol.LoginUnknown
	}
	return protocol.LoginAbsent
}

func unknownState(checkedAt, volume string) protocol.LoginState {
	return protocol.LoginState{Claude: protocol.LoginUnknown, Kimi: protocol.LoginUnknown, Agy: protocol.LoginUnknown, CheckedAt: &checkedAt, Volume: &volume}
}

// JavaInstant is t as java.time.Instant.toString spells it: UTC, seconds, and
// a fraction of 3, 6 or 9 digits only when there is one.
func JavaInstant(t time.Time) string {
	t = t.UTC()
	s := t.Format("2006-01-02T15:04:05")
	nanos := t.Nanosecond()
	switch {
	case nanos == 0:
	case nanos%1_000_000 == 0:
		s += fmt.Sprintf(".%03d", nanos/1_000_000)
	case nanos%1_000 == 0:
		s += fmt.Sprintf(".%06d", nanos/1_000)
	default:
		s += fmt.Sprintf(".%09d", nanos)
	}
	return s + "Z"
}

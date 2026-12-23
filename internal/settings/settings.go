// Package settings reads every QITS_SYSTEM_RUNNER_* variable the Java runner
// reads, with the same names, defaults and refusals. A refusal is an *Invalid,
// which the launcher answers with exit 2 (exits.Misconfigured) and the line
// "targets-runner cannot start: <message>. Exiting.".
//
// Toolkit settings (Java: RunnerSettings) are Settings; the target runner's own
// (Java: Main's ExternalVolumes/NodeVolumeRecord, BuildkitSettings,
// CgroupSettings, KernelLogSettings, PullRoom.Reserve, HostCleanupSettings,
// ClaudeHandOver.enabled) are Runner. Only parsing lives here; what each area
// does with its settings is that area's.
//
// The toolkit has no QITS_RUNNER_* variables of its own: every toolkit setting
// is read under the runner's own prefix.
package settings

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
)

// The toolkit's variable names, below identity.EnvPrefix.
const (
	URL               = "URL"
	ID                = "ID"
	RegistrationToken = "REGISTRATION_TOKEN"
	StateDir          = "STATE_DIR"
	Slots             = "SLOTS"
	DockerBinary      = "DOCKER_BINARY"
	DockerTimeout     = "DOCKER_TIMEOUT"
	PullTimeout       = "PULL_TIMEOUT"
	RolloverTimeout   = "ROLLOVER_TIMEOUT"
	SelfUpdate        = "SELF_UPDATE"
	TelemetryURL      = "TELEMETRY_URL"
	PrintVersion      = "PRINT_VERSION"
	// Decommission selects the decommission helper's mode: its value is the runner id.
	Decommission = "DECOMMISSION"
	// DecommissionVolume and DecommissionTeardown are the helper's inputs (selfupdate area).
	DecommissionVolume   = "DECOMMISSION_VOLUME"
	DecommissionTeardown = "DECOMMISSION_TEARDOWN"
)

// The toolkit's defaults.
const (
	DefaultSlots                  = 1
	DefaultDockerTimeoutSeconds   = 120
	DefaultPullTimeoutSeconds     = 1800
	DefaultRolloverTimeoutSeconds = 180
	TelemetryPath                 = "/observability/api/otel"
)

var (
	httpURL  = regexp.MustCompile(`(?i)^https?://[^/\s]+(/\S*)?$`)
	runnerID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	address  = regexp.MustCompile(`^[0-9.]+$`)
)

// Invalid is a setting that refuses the start (exit 2).
type Invalid struct{ Message string }

func (e *Invalid) Error() string { return e.Message }

func invalid(format string, args ...any) *Invalid {
	return &Invalid{Message: fmt.Sprintf(format, args...)}
}

// Env reads one variable: its value and whether it is set at all. A set-but-
// empty variable differs from an unset one only for TELEMETRY_URL and KMSG.
type Env func(name string) (string, bool)

// MapEnv is an Env over a map, for tests.
func MapEnv(m map[string]string) Env {
	return func(name string) (string, bool) {
		v, ok := m[name]
		return v, ok
	}
}

func (e Env) get(name string) string {
	v, _ := e(identity.Env(name))
	return v
}

// Timing is the session's clocks. Java: RunnerSettings.Timing.
type Timing struct {
	Heartbeat      time.Duration
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	HTTPTimeout    time.Duration
	// DialTimeout bounds one socket handshake. It is shorter than HTTPTimeout
	// because a dial sent into a qits-system task that is going away hangs
	// rather than fails, and the next dial is the one that reaches the new task.
	// Java (vert.x) has no such bound past its 60 s TCP connect.
	DialTimeout     time.Duration
	RefusalConfirm  time.Duration
	RefusalAttempts int
}

// DefaultTiming is Java's Timing.defaults().
func DefaultTiming() Timing {
	return Timing{
		Heartbeat:       10 * time.Second,
		InitialBackoff:  500 * time.Millisecond,
		MaxBackoff:      30 * time.Second,
		HTTPTimeout:     30 * time.Second,
		DialTimeout:     10 * time.Second,
		RefusalConfirm:  300 * time.Second,
		RefusalAttempts: 5,
	}
}

// Settings is the toolkit's settings. Java: RunnerSettings.
type Settings struct {
	// URL is qits-system's base url, trailing slashes trimmed.
	URL string
	// RunnerID is the target id; every derived name carries its first eight characters.
	RunnerID string
	// RegistrationToken is "" when unset. Never logged.
	RegistrationToken string
	StateDir          string
	Slots             int
	DockerBinary      string
	DockerTimeout     time.Duration
	PullTimeout       time.Duration
	RolloverTimeout   time.Duration
	// SelfUpdate false is a deployer-managed runner: Upgrade is ignored.
	SelfUpdate bool
	// TelemetryURL is "" when telemetry is off.
	TelemetryURL string
	Timing       Timing
}

// PrintsVersion reports whether PRINT_VERSION's value asks for the version: "1" or "true".
func PrintsVersion(value string) bool {
	v := strings.TrimSpace(value)
	return v == "1" || strings.EqualFold(v, "true")
}

func blank(v string) bool { return strings.TrimSpace(v) == "" }

// Parse reads the toolkit settings from env.
func Parse(env Env) (Settings, error) {
	urlVar := identity.Env(URL)
	raw := env.get(URL)
	if blank(raw) {
		return Settings{}, invalid("%s is not set", urlVar)
	}
	if !httpURL.MatchString(strings.TrimSpace(raw)) {
		return Settings{}, invalid("%s is not an http(s) url: '%s'", urlVar, strings.TrimSpace(raw))
	}
	idVar := identity.Env(ID)
	id := env.get(ID)
	if blank(id) {
		return Settings{}, invalid("%s is not set", idVar)
	}
	if !runnerID.MatchString(strings.TrimSpace(id)) {
		return Settings{}, invalid("%s is not a runner id: '%s'", idVar, strings.TrimSpace(id))
	}
	trimmedURL := strings.TrimRight(strings.TrimSpace(raw), "/")
	s := Settings{
		URL:          trimmedURL,
		RunnerID:     strings.TrimSpace(id),
		StateDir:     identity.StateDir,
		DockerBinary: "docker",
		Timing:       DefaultTiming(),
	}
	if t := env.get(RegistrationToken); !blank(t) {
		s.RegistrationToken = strings.TrimSpace(t)
	}
	if d := env.get(StateDir); !blank(d) {
		s.StateDir = strings.TrimSpace(d)
	}
	if b := env.get(DockerBinary); !blank(b) {
		s.DockerBinary = strings.TrimSpace(b)
	}
	var err error
	if s.Slots, err = positive(Slots, env.get(Slots), DefaultSlots); err != nil {
		return Settings{}, err
	}
	seconds := func(name string, fallback int) (time.Duration, error) {
		n, err := positive(name, stripSeconds(env.get(name)), fallback)
		return time.Duration(n) * time.Second, err
	}
	if s.DockerTimeout, err = seconds(DockerTimeout, DefaultDockerTimeoutSeconds); err != nil {
		return Settings{}, err
	}
	if s.PullTimeout, err = seconds(PullTimeout, DefaultPullTimeoutSeconds); err != nil {
		return Settings{}, err
	}
	if s.RolloverTimeout, err = seconds(RolloverTimeout, DefaultRolloverTimeoutSeconds); err != nil {
		return Settings{}, err
	}
	if s.SelfUpdate, err = boolean(SelfUpdate, env.get(SelfUpdate), true); err != nil {
		return Settings{}, err
	}
	tv, set := env(identity.Env(TelemetryURL))
	var rawTelemetry *string
	if set {
		rawTelemetry = &tv
	}
	if s.TelemetryURL, err = DeriveTelemetryURL(rawTelemetry, trimmedURL); err != nil {
		return Settings{}, err
	}
	return s, nil
}

// DeriveTelemetryURL is TELEMETRY_URL's value: raw when set (empty is off), or
// derived from the host url, <scheme>://observability<host minus its first
// label>[:port]/observability/api/otel; none for a one-label host or an address.
func DeriveTelemetryURL(raw *string, hostURL string) (string, error) {
	if raw != nil {
		if blank(*raw) {
			return "", nil
		}
		u := strings.TrimRight(strings.TrimSpace(*raw), "/")
		if !httpURL.MatchString(u) {
			return "", invalid("%s is not an http(s) url: '%s'", identity.Env(TelemetryURL), u)
		}
		return u, nil
	}
	if hostURL == "" {
		return "", nil
	}
	parsed, err := url.Parse(strings.TrimSpace(hostURL))
	if err != nil || parsed.Scheme == "" {
		return "", nil
	}
	host := parsed.Hostname()
	if host == "" || strings.HasPrefix(parsed.Host, "[") || address.MatchString(host) {
		return "", nil
	}
	dot := strings.IndexByte(host, '.')
	if dot <= 0 || dot == len(host)-1 {
		return "", nil
	}
	port := ""
	if p := parsed.Port(); p != "" {
		port = ":" + p
	}
	return strings.ToLower(parsed.Scheme) + "://observability" + strings.ToLower(host[dot:]) + port + TelemetryPath, nil
}

func stripSeconds(v string) string {
	v = strings.TrimSpace(v)
	if strings.HasSuffix(v, "s") || strings.HasSuffix(v, "S") {
		return v[:len(v)-1]
	}
	return v
}

func positive(name, value string, fallback int) (int, error) {
	if blank(value) {
		return fallback, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 32)
	if err == nil && n > 0 {
		return int(n), nil
	}
	return 0, invalid("%s is not a positive whole number: '%s'", identity.Env(name), strings.TrimSpace(value))
}

func boolean(name, value string, fallback bool) (bool, error) {
	if blank(value) {
		return fallback, nil
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true", "1":
		return true, nil
	case "false", "0":
		return false, nil
	}
	return false, invalid("%s is not true or false: '%s'", identity.Env(name), strings.TrimSpace(value))
}

package otlp

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/logging"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// LastWords bounds Stop's flush, as the Java runtime's TELEMETRY_LAST_WORDS_MILLIS does.
const LastWords = 3 * time.Second

// Options is what New needs beyond the environment; every field is optional.
type Options struct {
	// Settings replaces DefaultSettings (tests).
	Settings *Settings
	// HTTP is the client batches are posted with; nil is one under the
	// settings' HTTP timeout.
	HTTP *http.Client
	// Arch and OS are the host's platform; "" is this process's.
	Arch, OS string
	// NowNanos is the clock of the dropped-count records; nil is the wall clock.
	NowNanos func() int64
	// Self is the container the runner runs in, the resource's
	// service.instance.id; "" is the runner id, as the Java launcher passes.
	Self string
}

// Area ships the runner's own log and the node's records to
// settings.TelemetryURL + LogsPath with the runner's bearer.
// Java: Telemetry (the log), NodeShippers/NodeShipper (the node records),
// OtlpShipper (the core under both), RunnerLauncher.telemetryResource.
type Area struct {
	log   *core
	nodes *nodeShippers
	say   *slog.Logger
	once  sync.Once
}

var _ Shipper = (*Area)(nil)

// New is the area over env. A TelemetryURL of "" is off: nothing is queued or shipped.
func New(env runner.Env, o Options) *Area {
	s := DefaultSettings()
	if o.Settings != nil {
		s = *o.Settings
	}
	client := o.HTTP
	timeout := env.Settings.Timing.HTTPTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	now := o.NowNanos
	if now == nil {
		now = func() int64 { return time.Now().UnixNano() }
	}
	arch, osName := o.Arch, o.OS
	if arch == "" {
		arch = runtime.GOARCH
	}
	if osName == "" {
		osName = strings.ToLower(runtime.GOOS)
	}
	url := ""
	if env.Settings.TelemetryURL != "" {
		url = strings.TrimRight(env.Settings.TelemetryURL, "/") + LogsPath
	}
	say := env.Logger(area)
	who := identity.LogName
	a := &Area{say: say}
	a.log = newCore(client, url, Resource(env.Settings.RunnerID, env.Version, o.Self, arch, osName),
		env.Version, s, now, timeout, logVoice{log: say, who: who})
	a.nodes = &nodeShippers{own: identity.ServiceName, enabled: url != "",
		make: func(serviceName string, theirs []Attr) *core {
			whole := append([]Attr{{"service.name", serviceName}, {"service.version", env.Version},
				{"host.arch", arch}, {"os.type", osName}}, theirs...)
			return newCore(client, url, whole, env.Version, s, now, timeout,
				nodeVoice{log: say, who: who, serviceName: serviceName})
		}}
	return a
}

// Resource is the runner log's resource: one bucket, service.name, for every
// runner of the kind, told apart by qits.system.runner.id and by the container
// it runs in. Java: RunnerLauncher.telemetryResource.
func Resource(runnerID, version, self, arch, osName string) []Attr {
	instance := self
	if instance == "" {
		instance = runnerID
	}
	return []Attr{
		{"service.name", identity.ServiceName},
		{"service.version", version},
		{"service.instance.id", instance},
		{identity.LabelRoot + ".id", runnerID},
		{"host.arch", arch},
		{"os.type", osName},
	}
}

// Enabled reports whether anything is shipped.
func (a *Area) Enabled() bool { return a.log.enabled() }

// URL is where batches are posted, "" when off.
func (a *Area) URL() string { return a.log.url }

// Start begins shipping the log and every node-record shipper with bearer.
// Idempotent; nothing when off. Its goroutines end at Stop, not with ctx, so
// Stop still has the last words to send.
func (a *Area) Start(_ context.Context, bearer func(context.Context) (string, error)) {
	if !a.Enabled() || bearer == nil {
		return
	}
	a.log.start(bearer)
	a.nodes.start(bearer)
}

// Stop ends the timers and sends what is queued, within ctx and at most LastWords.
func (a *Area) Stop(ctx context.Context) {
	a.once.Do(func() {
		ctx, cancel := context.WithTimeout(ctx, LastWords)
		defer cancel()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); a.nodes.stop(ctx) }()
		go func() { defer wg.Done(); a.log.stop(ctx) }()
		wait(ctx, &wg)
	})
}

// NodeRecords is the shipper of node records under serviceName, with resource
// beside the keys the area writes (OwnKeys); Off when telemetry is off.
// Records shipped before Start wait for the bearer. An error for a service name
// outside ServiceNamePattern, the runner's own, a resource setting an OwnKeys
// key, or a service name already asked for under another resource.
// Java: RunnerSession.nodeRecords.
func (a *Area) NodeRecords(serviceName string, resource []Attr) (Records, error) {
	return a.nodes.get(serviceName, resource)
}

// Handler is the slog handler that queues the runner's lines (INFO and up) for
// shipping, behind the redaction; nil when telemetry is off.
func (a *Area) Handler() slog.Handler {
	if !a.Enabled() {
		return nil
	}
	return logging.NewHandler(&handler{c: a.log})
}

// Flush sends one batch now (tests and the pact).
func (a *Area) Flush(ctx context.Context) { a.log.send(ctx) }

type logVoice struct {
	log *slog.Logger
	who string
}

func (v logVoice) started(url string) { v.log.Info(fmt.Sprintf("%s ships its log to %s", v.who, url)) }

func (v logVoice) failing(count int, url, problem string) {
	v.log.Warn(fmt.Sprintf("%s could not ship %d log line(s) to %s: %s; dropping them until it can",
		v.who, count, url, problem))
}

func (v logVoice) recovered(url string) {
	v.log.Info(fmt.Sprintf("%s ships its log to %s again", v.who, url))
}

func (v logVoice) dropped(count, nowNanos int64) entry {
	return entry{nanos: nowNanos, severity: 13, severityText: "WARN", logger: area,
		body: fmt.Sprintf("%s telemetry dropped %d log line(s): the queue was full", v.who, count)}
}

// handler turns a record into an entry: the message with its attributes as
// key=value after it, the "area" attribute as the logger. Java: Telemetry.publish.
type handler struct {
	c      *core
	attrs  []slog.Attr
	groups []string
	logger string
}

func (h *handler) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelInfo }

func (h *handler) Handle(_ context.Context, r slog.Record) error {
	if r.Level < slog.LevelInfo {
		return nil
	}
	var b strings.Builder
	b.WriteString(r.Message)
	logger := h.logger
	for _, a := range h.attrs {
		appendAttr(&b, "", a)
	}
	prefix := strings.Join(h.groups, ".")
	if prefix != "" {
		prefix += "."
	}
	r.Attrs(func(a slog.Attr) bool {
		if prefix == "" && a.Key == "area" && logger == "" {
			logger = a.Value.String()
			return true
		}
		appendAttr(&b, prefix, a)
		return true
	})
	nanos := r.Time.UnixNano()
	if r.Time.IsZero() {
		nanos = time.Now().UnixNano()
	}
	sev, text := Severity(r.Level)
	h.c.offer(entry{nanos: nanos, severity: sev, severityText: text, body: Cut(b.String()), logger: logger})
	return nil
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := *h
	prefix := strings.Join(h.groups, ".")
	out.attrs = append([]slog.Attr(nil), h.attrs...)
	for _, a := range attrs {
		if prefix == "" && a.Key == "area" {
			out.logger = a.Value.String()
			continue
		}
		if prefix != "" {
			a.Key = prefix + "." + a.Key
		}
		out.attrs = append(out.attrs, a)
	}
	return &out
}

func (h *handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	out := *h
	out.groups = append(append([]string(nil), h.groups...), name)
	return &out
}

func appendAttr(b *strings.Builder, prefix string, a slog.Attr) {
	v := a.Value.Resolve()
	if a.Key == "" && v.Kind() != slog.KindGroup {
		return
	}
	if v.Kind() == slog.KindGroup {
		p := prefix
		if a.Key != "" {
			p += a.Key + "."
		}
		for _, g := range v.Group() {
			appendAttr(b, p, g)
		}
		return
	}
	s := v.String()
	if s == "" || strings.ContainsAny(s, " =\"\n\t") {
		s = strconv.Quote(s)
	}
	b.WriteString(" " + prefix + a.Key + "=" + s)
}

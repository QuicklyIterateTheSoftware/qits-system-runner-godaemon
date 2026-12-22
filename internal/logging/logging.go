// Package logging is the runner's one logger and the one rule about what never
// reaches it.
//
// THE RULE: a lease token, a client secret, a registration token, a bearer, an
// env value of a lease spec or exec, a sign-in code, a node-mirror client
// secret: none of these is ever logged. The protocol types already print
// redacted (LeaseSpec, Exec, SignInCode, NodeMirror have String methods that
// print keys only); everything else that may carry one goes through Redact or
// Secret before it reaches an attribute. The handler below is a second belt: any
// attribute whose key names a secret is replaced by "<redacted>" whatever the
// caller passed.
package logging

import (
	"context"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
)

// Redacted is what a secret is printed as.
const Redacted = "<redacted>"

// secretKeys are attribute keys (lowercased, '-' and '_' removed) whose value
// is always replaced.
var secretKeys = map[string]bool{
	"token": true, "leasetoken": true, "registrationtoken": true, "secret": true,
	"clientsecret": true, "bearer": true, "authorization": true, "password": true,
	"code": true, "accesstoken": true, "env": true, "secretenv": true,
}

// SecretKey reports whether an attribute named key is always redacted.
func SecretKey(key string) bool {
	k := strings.NewReplacer("-", "", "_", "").Replace(strings.ToLower(key))
	return secretKeys[k]
}

// Secret is an slog value that always prints Redacted: slog.Any("x", logging.Secret(v)).
type Secret string

// LogValue never yields the secret.
func (Secret) LogValue() slog.Value { return slog.StringValue(Redacted) }

// String never yields the secret either, for fmt.
func (Secret) String() string { return Redacted }

// bearerLike matches the shapes a secret takes inside free text: an
// Authorization header, a k=v of a secret-named key, a JWT.
var bearerLike = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/=-]+`),
	regexp.MustCompile(`(?i)((?:client_secret|secret|token|password|registration_token|lease_token)=)[^&\s"']+`),
	regexp.MustCompile(`(?i)("(?:client_secret|secret|token|password|access_token|leaseToken|registrationToken)"\s*:\s*")[^"]*`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\b`),
}

// Redact removes secret-shaped spans from free text, such as a docker stderr or
// an HTTP answer body, before it is logged.
func Redact(text string) string {
	for i, re := range bearerLike {
		if i == len(bearerLike)-1 {
			text = re.ReplaceAllString(text, Redacted)
			continue
		}
		text = re.ReplaceAllString(text, "${1}"+Redacted)
	}
	return text
}

// RedactValues replaces every occurrence of each non-empty secret in text.
// Used where the secrets are known, such as the registration token or a lease's
// env values, which have no recognisable shape.
func RedactValues(text string, secrets ...string) string {
	for _, s := range secrets {
		if len(s) >= 4 {
			text = strings.ReplaceAll(text, s, Redacted)
		}
	}
	return text
}

// handler wraps another handler and redacts secret-named attributes and
// secret-shaped message text.
type handler struct{ next slog.Handler }

// NewHandler is the redacting handler over next.
func NewHandler(next slog.Handler) slog.Handler { return handler{next: next} }

func (h handler) Enabled(ctx context.Context, l slog.Level) bool { return h.next.Enabled(ctx, l) }

func (h handler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, Redact(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(redactAttr(a))
		return true
	})
	return h.next.Handle(ctx, out)
}

func (h handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clean := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		clean[i] = redactAttr(a)
	}
	return handler{next: h.next.WithAttrs(clean)}
}

func (h handler) WithGroup(name string) slog.Handler { return handler{next: h.next.WithGroup(name)} }

func redactAttr(a slog.Attr) slog.Attr {
	if SecretKey(a.Key) {
		return slog.String(a.Key, Redacted)
	}
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, Redact(v.String()))
	case slog.KindGroup:
		group := v.Group()
		clean := make([]any, len(group))
		for i, g := range group {
			clean[i] = redactAttr(g)
		}
		return slog.Group(a.Key, clean...)
	}
	return slog.Attr{Key: a.Key, Value: v}
}

// New is the runner's logger: text lines on w (stdout in the container, which
// docker logs keep), redacting, at level.
func New(w io.Writer, level slog.Leveler) *slog.Logger {
	l, _ := NewSwitched(w, level)
	return l
}

// NewSwitched is New and the Switch under it, to Add the OTLP shipper's
// handler to later; every sink sits behind the redaction.
func NewSwitched(w io.Writer, level slog.Leveler) (*slog.Logger, *Switch) {
	if w == nil {
		w = os.Stdout
	}
	sw := NewSwitch(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level}))
	return slog.New(NewHandler(sw)), sw
}

// Tee is a handler that writes to every handler in hs (for the OTLP shipper's
// handler beside the console one). Nil entries are skipped.
func Tee(hs ...slog.Handler) slog.Handler {
	var live []slog.Handler
	for _, h := range hs {
		if h != nil {
			live = append(live, h)
		}
	}
	if len(live) == 1 {
		return live[0]
	}
	return tee(live)
}

type tee []slog.Handler

func (t tee) Enabled(ctx context.Context, l slog.Level) bool {
	for _, h := range t {
		if h.Enabled(ctx, l) {
			return true
		}
	}
	return false
}

func (t tee) Handle(ctx context.Context, r slog.Record) error {
	var first error
	for _, h := range t {
		if h.Enabled(ctx, r.Level) {
			if err := h.Handle(ctx, r.Clone()); err != nil && first == nil {
				first = err
			}
		}
	}
	return first
}

func (t tee) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make(tee, len(t))
	for i, h := range t {
		out[i] = h.WithAttrs(attrs)
	}
	return out
}

func (t tee) WithGroup(name string) slog.Handler {
	out := make(tee, len(t))
	for i, h := range t {
		out[i] = h.WithGroup(name)
	}
	return out
}

// Discard is a logger that writes nothing, for tests.
func Discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

// Switch is a handler whose sinks can be added after loggers were handed out:
// the OTLP shipper's handler joins the console's once the areas exist.
type Switch struct {
	state *switchState
	attrs []slog.Attr
	group string
}

type switchState struct {
	mu    sync.RWMutex
	sinks []slog.Handler
}

// NewSwitch is a switch over first.
func NewSwitch(first slog.Handler) *Switch {
	return &Switch{state: &switchState{sinks: []slog.Handler{first}}}
}

// Add joins h to every logger built on the switch.
func (s *Switch) Add(h slog.Handler) {
	if h == nil {
		return
	}
	s.state.mu.Lock()
	s.state.sinks = append(s.state.sinks, h)
	s.state.mu.Unlock()
}

func (s *Switch) sinks() []slog.Handler {
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()
	out := make([]slog.Handler, len(s.state.sinks))
	for i, h := range s.state.sinks {
		if s.group != "" {
			h = h.WithGroup(s.group)
		}
		if len(s.attrs) > 0 {
			h = h.WithAttrs(s.attrs)
		}
		out[i] = h
	}
	return out
}

func (s *Switch) Enabled(ctx context.Context, l slog.Level) bool {
	for _, h := range s.sinks() {
		if h.Enabled(ctx, l) {
			return true
		}
	}
	return false
}

func (s *Switch) Handle(ctx context.Context, r slog.Record) error {
	return tee(s.sinks()).Handle(ctx, r)
}

func (s *Switch) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &Switch{state: s.state, attrs: append(append([]slog.Attr{}, s.attrs...), attrs...), group: s.group}
}

func (s *Switch) WithGroup(name string) slog.Handler {
	return &Switch{state: s.state, attrs: s.attrs, group: name}
}

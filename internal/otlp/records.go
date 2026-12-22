package otlp

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sync"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/logging"
)

// Level is how loud a node record is: INFO or WARN, never ERROR, since
// qits-observability files every ERROR record as an error issue, and what the
// node did is the node's news, not a fault of the runner's.
type Level int

const (
	Info Level = iota
	Warn
)

func (l Level) String() string {
	if l == Warn {
		return "WARN"
	}
	return "INFO"
}

// NodeRecord is one record about the node the runner sits on (a docker
// container event, a kernel OOM line), shipped under a bucket of its own, not
// in the runner's log. Java: NodeRecord.
type NodeRecord struct {
	// EpochNanos is when it happened, not when it was shipped.
	EpochNanos int64
	Level      Level
	// Body is cut at MaxBody, as a log line is.
	Body string
	// Attributes are written in this order.
	Attributes []Attr
}

// Attribute is the value of key, "" when the record has none.
func (r NodeRecord) Attribute(key string) (string, bool) {
	for _, a := range r.Attributes {
		if a.Key == key {
			return a.Value, true
		}
	}
	return "", false
}

// entry is the record as the encoder writes it: the OTel severity and no
// logger, its body and every attribute value through the redaction, so no
// secret-shaped text a container or the kernel printed is shipped.
func (r NodeRecord) entry() entry {
	sev, text := 9, "INFO"
	if r.Level == Warn {
		sev, text = 13, "WARN"
	}
	attrs := make([]Attr, len(r.Attributes))
	for i, a := range r.Attributes {
		attrs[i] = Attr{Key: a.Key, Value: logging.Redact(a.Value)}
	}
	return entry{nanos: r.EpochNanos, severity: sev, severityText: text, body: Cut(logging.Redact(r.Body)), attrs: attrs}
}

// Records is where node records are shipped. Ship never blocks, never fails
// and does no I/O on the caller's goroutine: a reader of docker events or
// /dev/kmsg must not be slowed by a collector that is down. Java: NodeRecords.
type Records interface {
	Ship(r NodeRecord)
}

// Off ships nothing: the runner's telemetry is off. Java: NodeShipper.OFF.
var Off Records = off{}

type off struct{}

func (off) Ship(NodeRecord) {}

// nodeShipper is Records over the shared core, with words of its own that
// name the service name it ships under. Java: NodeShipper.
type nodeShipper struct{ c *core }

func (s *nodeShipper) Ship(r NodeRecord) { s.c.offer(r.entry()) }

type nodeVoice struct {
	log              *slog.Logger
	who, serviceName string
}

func (v nodeVoice) started(url string) {
	v.log.Info(fmt.Sprintf("%s ships node records of %s to %s", v.who, v.serviceName, url))
}

func (v nodeVoice) failing(count int, url, problem string) {
	v.log.Warn(fmt.Sprintf("%s could not ship %d node record(s) of %s to %s: %s; dropping them until it can",
		v.who, count, v.serviceName, url, problem))
}

func (v nodeVoice) recovered(url string) {
	v.log.Info(fmt.Sprintf("%s ships node records of %s to %s again", v.who, v.serviceName, url))
}

func (v nodeVoice) dropped(count, nowNanos int64) entry {
	return NodeRecord{EpochNanos: nowNanos, Level: Warn,
		Body: fmt.Sprintf("%s dropped %d node record(s) of %s: the queue was full", v.who, count, v.serviceName)}.entry()
}

// ServiceNamePattern is what a node-record service name may be:
// qits-observability's _service/<name>. Java: NodeShippers.SERVICE_NAME.
var ServiceNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,99}$`)

// OwnKeys are the resource keys the shipper writes; a caller's resource may
// not set one. Java: NodeShippers.OWN_KEYS.
var OwnKeys = []string{"service.name", "service.version", "host.arch", "os.type"}

// nodeShippers is one node-record shipper per service name, started with the
// runner's bearer and flushed at the stop. Java: NodeShippers.
type nodeShippers struct {
	own     string // the runner's own service name, refused
	make    func(serviceName string, resource []Attr) *core
	enabled bool

	mu       sync.Mutex
	shippers map[string]*known
	bearer   Bearer
	stopped  bool
}

type known struct {
	theirs  []Attr
	records Records
	core    *core
}

// get is the shipper of serviceName under resource (the caller's keys only).
func (n *nodeShippers) get(serviceName string, resource []Attr) (Records, error) {
	if !ServiceNamePattern.MatchString(serviceName) {
		return nil, fmt.Errorf("a node-record service name must match %s, not '%s'", ServiceNamePattern, serviceName)
	}
	if serviceName == n.own {
		return nil, fmt.Errorf("node records cannot be shipped under %s: that is the runner's own log bucket", serviceName)
	}
	theirs := make([]Attr, 0, len(resource))
	for _, a := range resource {
		if a.Key == "" {
			return nil, fmt.Errorf("a node-record resource entry needs a key and a value: %s", a.Key)
		}
		if slices.Contains(OwnKeys, a.Key) {
			return nil, fmt.Errorf("a node-record resource cannot set %s; the runner writes it", a.Key)
		}
		theirs = append(theirs, a)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if k, ok := n.shippers[serviceName]; ok {
		if !sameAttrs(k.theirs, theirs) {
			return nil, fmt.Errorf("node records of %s are already shipped under the resource %v, not %v", serviceName, k.theirs, theirs)
		}
		return k.records, nil
	}
	if n.stopped || !n.enabled {
		if n.shippers == nil {
			n.shippers = map[string]*known{}
		}
		n.shippers[serviceName] = &known{theirs: theirs, records: Off}
		return Off, nil
	}
	c := n.make(serviceName, theirs)
	k := &known{theirs: theirs, records: &nodeShipper{c: c}, core: c}
	if n.shippers == nil {
		n.shippers = map[string]*known{}
	}
	n.shippers[serviceName] = k
	if n.bearer != nil {
		c.start(n.bearer)
	}
	return k.records, nil
}

// start hands every shipper so far the bearer, and every later one at once.
func (n *nodeShippers) start(bearer Bearer) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.stopped || n.bearer != nil || bearer == nil {
		return
	}
	n.bearer = bearer
	for _, k := range n.shippers {
		if k.core != nil {
			k.core.start(bearer)
		}
	}
}

// stop flushes every shipper at once, within ctx; a later one ships nothing.
func (n *nodeShippers) stop(ctx context.Context) {
	n.mu.Lock()
	n.stopped = true
	var cores []*core
	for _, k := range n.shippers {
		if k.core != nil {
			cores = append(cores, k.core)
		}
	}
	n.mu.Unlock()
	var wg sync.WaitGroup
	for _, c := range cores {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.stop(ctx)
		}()
	}
	wait(ctx, &wg)
}

func wait(ctx context.Context, wg *sync.WaitGroup) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func sameAttrs(a, b []Attr) bool {
	if len(a) != len(b) {
		return false
	}
	m := map[string]string{}
	for _, x := range a {
		m[x.Key] = x.Value
	}
	for _, x := range b {
		if v, ok := m[x.Key]; !ok || v != x.Value {
			return false
		}
	}
	return true
}

package otlp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/logging"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// The log export and the node records against a real HTTP collector, what
// arrives decoded by the schema's field numbers. Java: TelemetryTest,
// NodeRecordsTest, RunnerLauncherTest's resource case.

type collector struct {
	srv *httptest.Server

	mu      sync.Mutex
	status  int
	hold    chan struct{} // while non-nil, every request waits for it to close
	bodies  [][]byte
	auths   []string
	headers []http.Header
	methods []string
	paths   []string
}

func newCollector(t *testing.T) *collector {
	c := &collector{status: 200}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		hold := c.hold
		c.mu.Unlock()
		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
		}
		c.mu.Lock()
		c.bodies = append(c.bodies, body)
		c.auths = append(c.auths, r.Header.Get("Authorization"))
		c.headers = append(c.headers, r.Header.Clone())
		c.methods = append(c.methods, r.Method)
		c.paths = append(c.paths, r.URL.Path)
		status := c.status
		c.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *collector) setStatus(s int) {
	c.mu.Lock()
	c.status = s
	c.mu.Unlock()
}

func (c *collector) got() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.bodies)
}

// endpoint is the telemetry url as the settings derive it: the observability host and TelemetryPath.
func (c *collector) endpoint() string { return c.srv.URL + settings.TelemetryPath }

type lines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func newArea(t *testing.T, c *collector, s Settings, out io.Writer) *Area {
	t.Helper()
	if out == nil {
		out = io.Discard
	}
	url := ""
	if c != nil {
		url = c.endpoint()
	}
	env := runner.Env{Settings: settings.Settings{RunnerID: "7c1d2f0e-0000-4000-8000-000000000001", TelemetryURL: url,
		Timing: settings.DefaultTiming()}, Version: "1.2.3", Log: logging.New(out, slog.LevelInfo)}
	return New(env, Options{Settings: &s, Arch: "amd64", OS: "linux", NowNanos: func() int64 { return now }})
}

func token(tok string) Bearer {
	return func(context.Context) (string, error) { return tok, nil }
}

func record(l *slog.Logger, level slog.Level, msg string, args ...any) {
	l.Log(context.Background(), level, msg, args...)
}

func TestLinesLoggedBeforeTheBearerAreShippedOnceItArrivesWithItAsAuthorization(t *testing.T) {
	c := newCollector(t)
	a := newArea(t, c, Settings{100, 50, time.Hour}, nil)
	log := slog.New(a.Handler()).With(slog.String("area", "session"))
	record(log, slog.LevelInfo, "targets-runner registered as r1")
	record(log, slog.LevelWarn, "targets-runner could not remove x", slog.String("container", "a b"))
	a.Flush(context.Background())
	if len(c.got()) != 0 {
		t.Fatal("nothing is sent without a bearer")
	}
	a.Start(context.Background(), token("runner-access-token"))
	a.Flush(context.Background())
	a.Stop(context.Background())

	if !reflect.DeepEqual(c.auths, []string{"Bearer runner-access-token"}) {
		t.Fatalf("auths %v", c.auths)
	}
	req := decode(t, c.got()[0])
	if !reflect.DeepEqual(req.resource, Resource("7c1d2f0e-0000-4000-8000-000000000001", "1.2.3", "", "amd64", "linux")) {
		t.Fatalf("resource %v", req.resource)
	}
	if req.scopeName != Scope || req.scopeVersion != "1.2.3" || len(req.lines) != 2 {
		t.Fatalf("%+v", req)
	}
	first, second := req.lines[0], req.lines[1]
	if first.body != "targets-runner registered as r1" || first.severityText != "INFO" || first.severityNumber != 9 ||
		first.timeUnixNano == 0 || first.timeUnixNano != first.observedTimeUnixNano {
		t.Fatalf("first %+v", first)
	}
	if !reflect.DeepEqual(first.attributes, []Attr{{LoggerAttribute, "session"}}) {
		t.Fatalf("the area is the logger: %v", first.attributes)
	}
	if second.severityText != "WARN" || second.severityNumber != 13 ||
		second.body != `targets-runner could not remove x container="a b"` {
		t.Fatalf("second %+v", second)
	}
}

func TestTheResourceIsTheRunnersBucketToldApartByItsIdAndContainer(t *testing.T) {
	got := map[string]string{}
	for _, a := range Resource("r1", "1.2.3", "", "amd64", "linux") {
		got[a.Key] = a.Value
	}
	want := map[string]string{"service.name": "qits-system-runner", "service.version": "1.2.3",
		"service.instance.id": "r1", "qits.system.runner.id": "r1", "host.arch": "amd64", "os.type": "linux"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%v", got)
	}
	if Resource("r1", "v", "0123456789ab", "a", "o")[2] != (Attr{"service.instance.id", "0123456789ab"}) {
		t.Fatal("the container, when known, is the instance")
	}
}

func TestNoSecretReachesAShippedLine(t *testing.T) {
	c := newCollector(t)
	a := newArea(t, c, Settings{100, 50, time.Hour}, nil)
	// through the launcher's way, a Switch behind the redaction, and through Handler() alone
	sw := logging.NewSwitch(slog.NewTextHandler(io.Discard, nil))
	sw.Add(a.Handler())
	viaSwitch := slog.New(logging.NewHandler(sw))
	direct := slog.New(a.Handler())
	for _, l := range []*slog.Logger{viaSwitch, direct} {
		l.Info("minted with Authorization: Bearer eyJhbGciOi.eyJzdWIiOiJ4.c2lnbmF0dXJl", slog.String("token", "s3cr3t-lease-token"))
		l.With(slog.String("client_secret", "s3cr3t-client")).Warn("token=s3cr3t-in-text failed")
	}
	a.Start(context.Background(), token("t"))
	a.Flush(context.Background())
	req := decode(t, c.got()[0])
	if len(req.lines) != 4 {
		t.Fatalf("%v", req.bodies())
	}
	for _, b := range req.bodies() {
		if strings.Contains(b, "s3cr3t") || strings.Contains(b, "eyJ") {
			t.Fatalf("a secret was shipped: %q", b)
		}
	}
}

func TestDebugLinesAreNotShipped(t *testing.T) {
	c := newCollector(t)
	a := newArea(t, c, Settings{100, 50, time.Hour}, nil)
	log := slog.New(a.Handler())
	log.Debug("chatter")
	log.Info("kept")
	a.Start(context.Background(), token("t"))
	a.Flush(context.Background())
	if got := decode(t, c.got()[0]).bodies(); !reflect.DeepEqual(got, []string{"kept"}) {
		t.Fatalf("%v", got)
	}
}

func TestAFullQueueDropsItsOldestLinesAndSaysHowMany(t *testing.T) {
	c := newCollector(t)
	a := newArea(t, c, Settings{3, 50, time.Hour}, nil)
	log := slog.New(a.Handler())
	for i := range 5 {
		log.Info(fmt.Sprintf("line %d", i))
	}
	a.Start(context.Background(), token("t"))
	a.Flush(context.Background())
	want := []string{"targets-runner telemetry dropped 2 log line(s): the queue was full", "line 2", "line 3", "line 4"}
	req := decode(t, c.got()[0])
	if !reflect.DeepEqual(req.bodies(), want) {
		t.Fatalf("the newest lines survive; the loss is itself a line: %v", req.bodies())
	}
	if req.lines[0].severityText != "WARN" {
		t.Fatalf("%+v", req.lines[0])
	}
}

func TestFullBatchesFollowWithoutWaitingForTheTimerAndStopShipsTheRest(t *testing.T) {
	c := newCollector(t)
	a := newArea(t, c, Settings{100, 2, time.Hour}, nil)
	log := slog.New(a.Handler())
	for i := range 5 {
		log.Info(fmt.Sprintf("line %d", i))
	}
	a.Start(context.Background(), token("t"))
	a.Flush(context.Background())
	if n := len(c.got()); n != 2 {
		t.Fatalf("a part batch waits for the timer: %d", n)
	}
	a.Stop(context.Background())
	var sizes []int
	for _, b := range c.got() {
		sizes = append(sizes, len(decode(t, b).lines))
	}
	if !reflect.DeepEqual(sizes, []int{2, 2, 1}) {
		t.Fatalf("%v", sizes)
	}
}

func TestTheTimerShipsOnItsOwn(t *testing.T) {
	c := newCollector(t)
	a := newArea(t, c, Settings{100, 50, 20 * time.Millisecond}, nil)
	a.Start(context.Background(), token("t"))
	slog.New(a.Handler()).Info("by the timer")
	deadline := time.Now().Add(10 * time.Second)
	for len(c.got()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	a.Stop(context.Background())
	if got := decode(t, c.got()[0]).bodies(); got[0] != "by the timer" {
		t.Fatalf("%v", got)
	}
}

func TestARefusingCollectorOrAFailedMintDropsTheBatchAndSaysSoOnce(t *testing.T) {
	c := newCollector(t)
	c.setStatus(401)
	out := &lines{}
	a := newArea(t, c, Settings{100, 50, time.Hour}, out)
	log := slog.New(a.Handler())
	mints := 0
	a.Start(context.Background(), func(context.Context) (string, error) {
		mints++
		if mints == 1 {
			return "t", nil
		}
		return "", errors.New("the token endpoint answered 503")
	})
	log.Info("refused")
	a.Flush(context.Background())
	if len(c.got()) != 1 {
		t.Fatal("the refused batch reached the collector")
	}
	log.Info("no bearer")
	a.Flush(context.Background())
	if len(c.got()) != 1 {
		t.Fatal("a failed mint sends nothing")
	}
	c.setStatus(200)
	a.Start(context.Background(), token("other")) // already started: a no-op
	mints = 0
	log.Info("after")
	a.Flush(context.Background())
	last := decode(t, c.got()[len(c.got())-1]).bodies()
	if slices.Contains(last, "refused") || slices.Contains(last, "no bearer") || !slices.Contains(last, "after") {
		t.Fatalf("a failed batch is dropped, not retried: %v", last)
	}
	url := c.endpoint() + LogsPath
	text := out.String()
	for _, want := range []string{
		"targets-runner ships its log to " + url,
		"targets-runner could not ship 1 log line(s) to " + url + ": the collector answered 401; dropping them until it can",
		"targets-runner ships its log to " + url + " again",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in\n%s", want, text)
		}
	}
	if strings.Count(text, "could not ship") != 1 {
		t.Fatalf("one WARN while failing, not one per batch:\n%s", text)
	}
}

func TestOffShipsNothingAndQueuesNothing(t *testing.T) {
	a := newArea(t, nil, DefaultSettings(), nil)
	if a.Enabled() || a.URL() != "" || a.Handler() != nil {
		t.Fatal("off is off")
	}
	a.Start(context.Background(), token("t"))
	a.Stop(context.Background())
	r, err := a.NodeRecords("qits-target-x", nil)
	if err != nil || r != Off {
		t.Fatalf("%v %v", r, err)
	}
	if _, err := a.NodeRecords(ServiceNameOwn(), nil); err == nil {
		t.Fatal("the refusals still hold when off")
	}
}

// ServiceNameOwn is the runner's own bucket, refused for node records.
func ServiceNameOwn() string { return "qits-system-runner" }

func TestASlowOrDownCollectorNeverBlocksLogging(t *testing.T) {
	c := newCollector(t)
	c.mu.Lock()
	c.hold = make(chan struct{})
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		close(c.hold)
		c.hold = nil
		c.mu.Unlock()
	}()
	a := newArea(t, c, Settings{8, 2, 5 * time.Millisecond}, nil)
	a.Start(context.Background(), token("t"))
	log := slog.New(a.Handler())
	records, _ := a.NodeRecords("qits-target-x", nil)
	done := make(chan struct{})
	go func() {
		for i := range 10_000 {
			log.Info(fmt.Sprintf("line %d", i))
			records.Ship(NodeRecord{EpochNanos: now, Body: "r"})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("logging waited for the collector")
	}
	if q := a.log.queued(); q > 8 {
		t.Fatalf("the queue is bounded: %d", q)
	}
	// and the stop gives up within its bound
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	a.Stop(ctx)
	if time.Since(start) > 2*time.Second {
		t.Fatalf("stop waited %v", time.Since(start))
	}
}

// ---- node records (Java: NodeRecordsTest) ------------------------------------------------------

const target = "qits-target-7c1d2f0e"

var targetResource = []Attr{{"qits.target.id", "7c1d2f0e-0000-4000-8000-000000000001"}, {"qits.target.name", "workstation"}}

func TestRecordsArePostedUnderTheirOwnResourceWithTheirAttributesAndTheRunnersBearer(t *testing.T) {
	c := newCollector(t)
	out := &lines{}
	a := newArea(t, c, Settings{100, 50, time.Hour}, out)
	records, err := a.NodeRecords(target, targetResource)
	if err != nil {
		t.Fatal(err)
	}
	attrs := []Attr{{"docker.event.type", "container"}, {"docker.event.action", "oom"},
		{"container.name", "qits-system-runner-lease-1a2b3c4d"}}
	records.Ship(NodeRecord{EpochNanos: now - 5, Level: Warn, Body: "oom-kill", Attributes: attrs})
	records.Ship(NodeRecord{EpochNanos: now - 4, Level: Info, Body: "start"})
	a.Start(context.Background(), token("runner-access-token"))
	records.(*nodeShipper).c.send(context.Background())

	if !reflect.DeepEqual(c.auths, []string{"Bearer runner-access-token"}) {
		t.Fatalf("%v", c.auths)
	}
	req := decode(t, c.got()[0])
	want := map[string]string{"qits.target.id": "7c1d2f0e-0000-4000-8000-000000000001", "qits.target.name": "workstation",
		"service.name": target, "service.version": "1.2.3", "host.arch": "amd64", "os.type": "linux"}
	if !reflect.DeepEqual(req.resourceMap(), want) {
		t.Fatalf("the target's bucket, never the runner's own: %v", req.resource)
	}
	oom, start := req.lines[0], req.lines[1]
	if oom.body != "oom-kill" || oom.severityText != "WARN" || oom.severityNumber != 13 || oom.timeUnixNano != uint64(now-5) {
		t.Fatalf("%+v", oom)
	}
	if !reflect.DeepEqual(oom.attributes, attrs) {
		t.Fatalf("the record's attributes, in order, and no logger: %v", oom.attributes)
	}
	if start.severityText != "INFO" || start.severityNumber != 9 || len(start.attributes) != 0 {
		t.Fatalf("%+v", start)
	}
	if !strings.Contains(out.String(), "targets-runner ships node records of "+target+" to "+c.endpoint()+LogsPath) {
		t.Fatal(out.String())
	}
}

func TestRecordsShippedBeforeTheBearerWaitForItAndALaterShipperStartsAtOnce(t *testing.T) {
	c := newCollector(t)
	a := newArea(t, c, Settings{100, 50, time.Hour}, nil)
	early, _ := a.NodeRecords(target, nil)
	early.Ship(NodeRecord{EpochNanos: now, Body: "before the bearer"})
	early.(*nodeShipper).c.send(context.Background())
	if len(c.got()) != 0 {
		t.Fatal("nothing is sent without a bearer")
	}
	a.Start(context.Background(), token("t"))
	early.(*nodeShipper).c.send(context.Background())
	if got := decode(t, c.got()[0]).bodies(); !reflect.DeepEqual(got, []string{"before the bearer"}) {
		t.Fatalf("%v", got)
	}
	late, _ := a.NodeRecords("qits-target-other", nil)
	late.Ship(NodeRecord{EpochNanos: now, Body: "after the bearer"})
	late.(*nodeShipper).c.send(context.Background())
	if got := decode(t, c.got()[1]).bodies(); !reflect.DeepEqual(got, []string{"after the bearer"}) {
		t.Fatalf("%v", got)
	}
}

func TestAFullNodeQueueDropsItsOldestRecordsAndSaysHowManyInOneWarnRecord(t *testing.T) {
	c := newCollector(t)
	a := newArea(t, c, Settings{3, 50, time.Hour}, nil)
	records, _ := a.NodeRecords(target, nil)
	for i := range 5 {
		records.Ship(NodeRecord{EpochNanos: now, Body: fmt.Sprintf("record %d", i)})
	}
	a.Start(context.Background(), token("t"))
	records.(*nodeShipper).c.send(context.Background())
	req := decode(t, c.got()[0])
	want := []string{"targets-runner dropped 2 node record(s) of " + target + ": the queue was full", "record 2", "record 3", "record 4"}
	if !reflect.DeepEqual(req.bodies(), want) || req.lines[0].severityText != "WARN" || req.resourceMap()["service.name"] != target {
		t.Fatalf("%v", req.bodies())
	}
}

func TestANodeBatchThatCannotBeShippedIsDroppedAndSaidOnce(t *testing.T) {
	c := newCollector(t)
	c.setStatus(503)
	out := &lines{}
	a := newArea(t, c, Settings{100, 50, time.Hour}, out)
	records, _ := a.NodeRecords(target, nil)
	a.Start(context.Background(), token("t"))
	send := records.(*nodeShipper).c.send
	records.Ship(NodeRecord{EpochNanos: now, Body: "refused"})
	send(context.Background())
	records.Ship(NodeRecord{EpochNanos: now, Body: "refused too"})
	send(context.Background())
	c.setStatus(200)
	records.Ship(NodeRecord{EpochNanos: now, Body: "after"})
	send(context.Background())
	if got := decode(t, c.got()[len(c.got())-1]).bodies(); !reflect.DeepEqual(got, []string{"after"}) {
		t.Fatalf("never retried: %v", got)
	}
	url := c.endpoint() + LogsPath
	text := out.String()
	for _, want := range []string{
		"targets-runner could not ship 1 node record(s) of " + target + " to " + url + ": the collector answered 503; dropping them until it can",
		"targets-runner ships node records of " + target + " to " + url + " again",
	} {
		if strings.Count(text, want) != 1 {
			t.Fatalf("want %q once in\n%s", want, text)
		}
	}
}

func TestTheSameServiceNameAnswersTheSameShipperAndTheRefusalsHold(t *testing.T) {
	a := newArea(t, newCollector(t), DefaultSettings(), nil)
	first, _ := a.NodeRecords(target, targetResource)
	again, _ := a.NodeRecords(target, targetResource)
	other, _ := a.NodeRecords("qits-target-other", targetResource)
	if first != again || first == other {
		t.Fatal("one shipper per service name")
	}
	if _, err := a.NodeRecords(target, nil); err == nil || !strings.Contains(err.Error(), "already shipped under") {
		t.Fatalf("%v", err)
	}
	for _, name := range []string{"", "-qits", "Qits-target", "qits_target", "qits.target", strings.Repeat("a", 101), "x y"} {
		if _, err := a.NodeRecords(name, nil); err == nil {
			t.Errorf("%q accepted", name)
		}
	}
	if _, err := a.NodeRecords("qits-system-runner", nil); err == nil || !strings.Contains(err.Error(), "the runner's own log bucket") {
		t.Fatalf("%v", err)
	}
	for _, k := range OwnKeys {
		if _, err := a.NodeRecords(target+"-k", []Attr{{k, "x"}}); err == nil {
			t.Errorf("%s accepted", k)
		}
	}
	for _, name := range []string{"0", "q" + strings.Repeat("-", 99)} {
		if _, err := a.NodeRecords(name, nil); err != nil {
			t.Errorf("the edges of the shape are fine: %v", err)
		}
	}
}

func TestStopShipsWhatIsQueuedAndALaterShipperShipsNothing(t *testing.T) {
	c := newCollector(t)
	a := newArea(t, c, Settings{100, 50, time.Hour}, nil)
	records, _ := a.NodeRecords(target, nil)
	a.Start(context.Background(), token("t"))
	records.Ship(NodeRecord{EpochNanos: now, Body: "last words"})
	a.Stop(context.Background())
	if got := decode(t, c.got()[0]).bodies(); !reflect.DeepEqual(got, []string{"last words"}) {
		t.Fatalf("%v", got)
	}
	if r, _ := a.NodeRecords("qits-target-after", nil); r != Off {
		t.Fatal("a later shipper ships nothing")
	}
}

func TestARecordIsWarnAtMostItsBodyIsCutAndItsTextRedacted(t *testing.T) {
	e := NodeRecord{EpochNanos: now, Level: Info, Body: strings.Repeat("x", MaxBody+10)}.entry()
	if !strings.HasSuffix(e.body, "…") || len(e.body) != MaxBody+len("…") {
		t.Fatalf("%d", len(e.body))
	}
	e = NodeRecord{EpochNanos: now, Level: Warn, Body: "curl -H 'Authorization: Bearer abc.def.ghi'",
		Attributes: []Attr{{"b", ""}, {"a", "password=hunter22"}}}.entry()
	if strings.Contains(e.body, "abc.def") || strings.Contains(e.attrs[1].Value, "hunter22") || e.severity != 13 {
		t.Fatalf("%+v", e)
	}
	if !reflect.DeepEqual([]string{e.attrs[0].Key, e.attrs[1].Key}, []string{"b", "a"}) {
		t.Fatal("the order is kept")
	}
}

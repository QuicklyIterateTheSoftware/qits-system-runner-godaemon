package facts

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/otlp"
)

// The node's docker events as node records (Java: ContainerEventsTest): every
// action's record, exactly its attributes and level; the resume with --since
// and no duplicate on the overlap; the place kept across a restart; a failing
// stream logged once; the backoff; the argv asked, whole.

const (
	target    = "1a2b3c4d-0000-4000-8000-000000000001"
	lease     = "8273c743-e0bb-4d93-90d4-391aa10d9151"
	leaseName = "qits-system-runner-lease-" + lease + "-1a2b3c4d"
	cid       = "4f6c1e0b2a9d4f6c1e0b2a9d4f6c1e0b2a9d4f6c1e0b2a9d4f6c1e0b2a9d0001"
	image     = "registry.qits.example.eu/qits/workspace:2026.1207.1"
)

// nowAt is 2026-12-07T09:00:00Z.
var nowAt = time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)

var nowNanos = nowAt.UnixNano()

func eventLine(t int64, action, id, name, image, exit, signal string) string {
	return strings.Join([]string{EventMark, strconv.FormatInt(t, 10), action, id, name, image, exit, signal}, "|")
}

type shipped struct {
	mu   sync.Mutex
	recs []otlp.NodeRecord
}

func (s *shipped) Ship(r otlp.NodeRecord) {
	s.mu.Lock()
	s.recs = append(s.recs, r)
	s.mu.Unlock()
}

func (s *shipped) all() []otlp.NodeRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.recs)
}

func (s *shipped) clear() {
	s.mu.Lock()
	s.recs = nil
	s.mu.Unlock()
}

func (s *shipped) times() []int64 {
	var out []int64
	for _, r := range s.all() {
		out = append(out, r.EpochNanos)
	}
	return out
}

// movingClock is a clock the sleeper moves.
type movingClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *movingClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *movingClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// captured is the area's log lines, level and message only.
type captured struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *captured) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(c, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}}))
}

func (c *captured) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

// lines is "LEVEL message" per line.
func (c *captured) lines() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(c.buf.String()), "\n") {
		if l == "" {
			continue
		}
		level := strings.TrimPrefix(strings.Fields(l)[0], "level=")
		msg := l[strings.Index(l, "msg=")+4:]
		if uq, err := strconv.Unquote(msg); err == nil {
			msg = uq
		}
		out = append(out, level+" "+msg)
	}
	return out
}

func attrs(pairs ...string) []otlp.Attr {
	var out []otlp.Attr
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, otlp.Attr{Key: pairs[i], Value: pairs[i+1]})
	}
	return out
}

var targetNames = names.New(target)

func recordOf(t *testing.T, line string) otlp.NodeRecord {
	t.Helper()
	ev, ok := ParseEvent(line)
	if !ok {
		t.Fatalf("not an event: %s", line)
	}
	return EventRecord(ev, targetNames)
}

func TestALeaseDyingWithANonZeroExitIsAWarnNamingItsLease(t *testing.T) {
	r := recordOf(t, eventLine(nowNanos, "die", cid, leaseName, image, "137", ""))
	eq(t, r.EpochNanos, nowNanos, "the event's own time")
	eq(t, r.Level, otlp.Warn)
	eq(t, r.Body, "die "+leaseName+" exit 137")
	eq(t, r.Attributes, attrs("qits.node.record", "docker-event", "docker.event", "die", "container.id", cid,
		"container.name", leaseName, "container.image", image, "exit.code", "137", "qits.lease.id", lease))
}

func TestACleanExitAndADieWithoutAnExitCodeAreInfo(t *testing.T) {
	clean := recordOf(t, eventLine(nowNanos, "die", cid, "postgres", "postgres:17", "0", ""))
	eq(t, []any{clean.Level, clean.Body}, []any{otlp.Info, "die postgres exit 0"})
	if v, _ := clean.Attribute("exit.code"); v != "0" {
		t.Fatal(v)
	}
	unsaid := recordOf(t, eventLine(nowNanos, "die", cid, "postgres", "postgres:17", "", ""))
	eq(t, []any{unsaid.Level, unsaid.Body}, []any{otlp.Info, "die postgres"})
	if _, ok := unsaid.Attribute("exit.code"); ok {
		t.Fatal("no exit code said, none written")
	}
}

func TestAKillCarriesItsSignalAndANonLeaseHasNoLeaseId(t *testing.T) {
	r := recordOf(t, eventLine(nowNanos, "kill", cid, "postgres", "postgres:17", "", "15"))
	eq(t, []any{r.Level, r.Body}, []any{otlp.Info, "kill postgres signal 15"})
	eq(t, r.Attributes, attrs("qits.node.record", "docker-event", "docker.event", "kill", "container.id", cid,
		"container.name", "postgres", "container.image", "postgres:17", "signal", "15"))
}

func TestAnOomIsAWarnAndStartAndRestartAreInfoWithNothingElse(t *testing.T) {
	oom := recordOf(t, eventLine(nowNanos, "oom", cid, leaseName, image, "", ""))
	eq(t, []any{oom.Level, oom.Body}, []any{otlp.Warn, "oom " + leaseName})
	if v, _ := oom.Attribute("qits.lease.id"); v != lease {
		t.Fatal(v)
	}
	for _, action := range []string{"start", "restart"} {
		r := recordOf(t, eventLine(nowNanos, action, cid, "postgres", "postgres:17", "", ""))
		eq(t, []any{r.Level, r.Body}, []any{otlp.Info, action + " postgres"})
		eq(t, r.Attributes, attrs("qits.node.record", "docker-event", "docker.event", action, "container.id", cid,
			"container.name", "postgres", "container.image", "postgres:17"))
	}
	unnamed := recordOf(t, eventLine(nowNanos, "start", cid, "", "postgres:17", "", ""))
	eq(t, unnamed.Body, "start "+cid[:12], "the short id when docker gives no name")
}

func TestAnotherTargetsLeaseContainerIsNoLeaseOfThisOne(t *testing.T) {
	r := recordOf(t, eventLine(nowNanos, "die", cid, "qits-system-runner-lease-"+lease+"-99999999", image, "1", ""))
	if _, ok := r.Attribute("qits.lease.id"); ok {
		t.Fatal("another target's lease")
	}
}

func eventsOf(t *testing.T, state string, recs otlp.Records, stream StreamFunc, clock *movingClock, slept *[]time.Duration,
	log *slog.Logger) *ContainerEvents {
	return NewContainerEvents("docker", target, state, recs, stream, clock.Now,
		func(_ context.Context, d time.Duration) {
			*slept = append(*slept, d)
			clock.advance(d)
		}, EventsHold, log)
}

func TestALineThatDoesNotParseIsSkippedAndCountedAndDockersOwnWordsAreNot(t *testing.T) {
	recs := &shipped{}
	var slept []time.Duration
	e := eventsOf(t, t.TempDir(), recs, nil, &movingClock{now: nowAt}, &slept, nil)
	n := strconv.FormatInt(nowNanos, 10)
	e.Line("qits-event|not-a-time|die|" + cid + "|x|y||")
	e.Line("qits-event|" + n + "|exec_start|" + cid + "|x|y||")
	e.Line("qits-event|" + n + "|die|not-hex|x|y||")
	e.Line("qits-event|" + n + "|die|" + cid + "|x|y|")
	e.Line("Error response from daemon: something")
	e.Line(eventLine(nowNanos, "start", cid, "postgres", "postgres:17", "", ""))
	eq(t, e.Unparsed(), int64(4))
	eq(t, len(recs.all()), 1)
}

// script plays streams in order, each its lines and exit code; the reader's
// context is cancelled after the last.
type script struct {
	streams []scripted
	argvs   [][]string
	cancel  context.CancelFunc
}

type scripted struct {
	exit  int
	lines []string
}

func (s *script) stream(exit int, lines ...string) *script {
	s.streams = append(s.streams, scripted{exit, lines})
	return s
}

func (s *script) run(_ context.Context, argv []string, _ time.Duration, line func(string)) docker.Result {
	s.argvs = append(s.argvs, argv)
	exit := 0
	if len(s.streams) > 0 {
		next := s.streams[0]
		s.streams = s.streams[1:]
		for _, l := range next.lines {
			line(l)
		}
		exit = next.exit
	}
	if len(s.streams) == 0 {
		s.cancel()
	}
	return docker.Result{ExitCode: exit}
}

func (s *script) play(e *ContainerEvents) {
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	e.Run(ctx)
}

func sinceOf(argv []string) string {
	at := slices.Index(argv, "--since")
	if at < 0 {
		return ""
	}
	return argv[at+1]
}

func TestEachStreamResumesSinceTheLastEventAndTheOverlapIsNeverShippedTwice(t *testing.T) {
	state := t.TempDir()
	first, second, third := nowNanos+1_000, nowNanos+2_000_000_123, nowNanos+5_000_000_000
	s := (&script{}).
		stream(0, eventLine(first, "start", cid, "a", "i", "", ""), eventLine(second, "die", cid, "a", "i", "0", "")).
		stream(0, eventLine(second, "die", cid, "a", "i", "0", ""), eventLine(third, "start", cid, "b", "i", "", ""))
	recs := &shipped{}
	var slept []time.Duration
	s.play(eventsOf(t, state, recs, s.run, &movingClock{now: nowAt}, &slept, nil))

	eq(t, recs.times(), []int64{first, second, third})
	if slices.Contains(s.argvs[0], "--since") {
		t.Fatal("the first stream is from now on")
	}
	eq(t, sinceOf(s.argvs[1]), Since(second), "the second resumes at the last")
	eq(t, Since(second), strconv.FormatInt(nowNanos/1_000_000_000+2, 10)+".000000123")
	kept, _ := os.ReadFile(filepath.Join(state, EventsCursor))
	eq(t, strings.TrimSpace(string(kept)), strconv.FormatInt(third, 10), "the place is kept")
}

func TestTheStreamIsAskedWithTheDriversArgvWhole(t *testing.T) {
	s := (&script{}).stream(0)
	var slept []time.Duration
	s.play(eventsOf(t, t.TempDir(), &shipped{}, s.run, &movingClock{now: nowAt}, &slept, nil))
	want := []string{"docker", "events", "--filter", "type=container"}
	for _, a := range EventActions {
		want = append(want, "--filter", "event="+a)
	}
	want = append(want, "--format", EventFormat)
	eq(t, s.argvs, [][]string{want})
}

func TestAStreamThatDeliveredNothingResumesFromWhenTheFirstOneStarted(t *testing.T) {
	s := (&script{}).stream(0).stream(0)
	var slept []time.Duration
	s.play(eventsOf(t, t.TempDir(), &shipped{}, s.run, &movingClock{now: nowAt}, &slept, nil))
	eq(t, sinceOf(s.argvs[1]), Since(nowNanos))
}

func TestARestartedRunnerResumesFromTheKeptPlaceAndSkipsWhatItShippedBefore(t *testing.T) {
	state := t.TempDir()
	before := nowNanos - 60_000_000_000
	recs := &shipped{}
	var slept []time.Duration
	s := (&script{}).stream(0, eventLine(before, "die", cid, "a", "i", "1", ""))
	s.play(eventsOf(t, state, recs, s.run, &movingClock{now: nowAt}, &slept, nil))
	recs.clear()

	whileDown := nowNanos - 30_000_000_000
	after := (&script{}).stream(0, eventLine(before, "die", cid, "a", "i", "1", ""), eventLine(whileDown, "oom", cid, "b", "i", "", ""))
	after.play(eventsOf(t, state, recs, after.run, &movingClock{now: nowAt}, &slept, nil))
	eq(t, sinceOf(after.argvs[0]), Since(before))
	eq(t, recs.times(), []int64{whileDown})
}

func TestAKeptPlaceOlderThanAnHourIsIgnored(t *testing.T) {
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, EventsCursor),
		[]byte(strconv.FormatInt(nowNanos-(61*time.Minute).Nanoseconds(), 10)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := (&script{}).stream(0)
	var slept []time.Duration
	s.play(eventsOf(t, state, &shipped{}, s.run, &movingClock{now: nowAt}, &slept, nil))
	if slices.Contains(s.argvs[0], "--since") {
		t.Fatalf("%q", s.argvs[0])
	}
}

func TestAFailingStreamIsOneWarnAndItsReturnOneInfoWithTheBackoffDoublingAndReset(t *testing.T) {
	reason := "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?"
	s := (&script{}).stream(1, reason).stream(1, reason).stream(1, reason).
		stream(0, eventLine(nowNanos, "start", cid, "a", "i", "", "")).stream(1, reason).stream(0)
	log := &captured{}
	var slept []time.Duration
	s.play(eventsOf(t, t.TempDir(), &shipped{}, s.run, &movingClock{now: nowAt}, &slept, log.logger()))
	eq(t, log.lines(), []string{
		"WARN system-runner cannot read docker's container events: " + reason + "; trying again, up to every 30s",
		"INFO system-runner reads docker's container events again",
		"WARN system-runner cannot read docker's container events: " + reason + "; trying again, up to every 30s",
	})
	eq(t, slept, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, time.Second, time.Second}, "backoff")
}

func TestTheBackoffIsCappedAtThirtySeconds(t *testing.T) {
	s := &script{}
	for range 8 {
		s.stream(0)
	}
	var slept []time.Duration
	s.play(eventsOf(t, t.TempDir(), &shipped{}, s.run, &movingClock{now: nowAt}, &slept, nil))
	var secs []int
	for _, d := range slept {
		secs = append(secs, int(d/time.Second))
	}
	eq(t, secs, []int{1, 2, 4, 8, 16, 30, 30})
}

func TestTheFormatPrintsEveryFieldTheParserReads(t *testing.T) {
	eq(t, EventFormat, `qits-event|{{.TimeNano}}|{{.Action}}|{{.Actor.ID}}|{{index .Actor.Attributes "name"}}`+
		`|{{index .Actor.Attributes "image"}}|{{index .Actor.Attributes "exitCode"}}`+
		`|{{index .Actor.Attributes "signal"}}`)
}

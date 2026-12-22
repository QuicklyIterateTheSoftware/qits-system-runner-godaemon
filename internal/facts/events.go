package facts

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/otlp"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/statefile"
)

// The container events' constants. Java: ContainerEvents.
const (
	// EventMark is the first field of every event line, so docker's own words are never read as an event.
	EventMark = "qits-event"
	// EventsCursor is the state directory's file holding the last event's TimeNano.
	EventsCursor = "docker-events.cursor"
	// EventsHold is how long one stream is held before the next is started.
	EventsHold = time.Hour
	// EventsStale: a kept place older than this is not resumed from.
	EventsStale = time.Hour
	// EventsFirstBackoff and EventsMaxBackoff bound the wait between streams.
	EventsFirstBackoff = time.Second
	EventsMaxBackoff   = 30 * time.Second
	// EventsHealthy: a stream that lived this long was a working one, whatever it delivered.
	EventsHealthy = time.Minute
	// RecordKind is the attribute every node record carries, naming its kind.
	RecordKind = "qits.node.record"
	// EventKind is a docker event's kind.
	EventKind = "docker-event"
	wordsMax  = 300
)

// EventActions are the actions shipped; every other one never crosses the pipe.
var EventActions = []string{"start", "die", "oom", "kill", "restart"}

// EventFormat is one line per event: the mark, time, action, id, name, image, exit code and signal.
const EventFormat = EventMark +
	`|{{.TimeNano}}|{{.Action}}|{{.Actor.ID}}` +
	`|{{index .Actor.Attributes "name"}}` +
	`|{{index .Actor.Attributes "image"}}` +
	`|{{index .Actor.Attributes "exitCode"}}` +
	`|{{index .Actor.Attributes "signal"}}`

var (
	hexID  = regexp.MustCompile(`^[0-9a-f]{12,64}$`)
	number = regexp.MustCompile(`^-?[0-9]{1,9}$`)
)

// StreamFunc is the process seam: one stream under a deadline, each line
// handed over as it is read. Production: integrations-golib docker.Stream.
type StreamFunc func(ctx context.Context, argv []string, deadline time.Duration, line func(string)) docker.Result

// ForkedStream is docker.Stream: no stdin, the runner's environment.
func ForkedStream(ctx context.Context, argv []string, deadline time.Duration, line func(string)) docker.Result {
	return docker.Stream(ctx, "", argv, nil, nil, deadline, line)
}

// SleepFunc waits d or until ctx ends.
type SleepFunc func(ctx context.Context, d time.Duration)

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// Event is one event as EventFormat prints it; "" for what docker did not say.
type Event struct {
	TimeNano                                  int64
	Action, ID, Name, Image, ExitCode, Signal string
}

// ContainerEvents ships the node's container events to the target's own
// bucket (qits-3206): start, die, oom, kill and restart of every container on
// the node. One open docker events at a time, held for EventsHold and then
// started again on a goroutine of its own; each new stream asks --since the
// last event seen (or the start of the first stream) and drops every event at
// or before it, so the overlap never ships one twice. The place is kept in the
// state directory, so a restarted runner resumes from it, unless it is older
// than EventsStale. Between streams it backs off from EventsFirstBackoff
// doubling to EventsMaxBackoff, reset by a stream that delivered or lived
// EventsHealthy. A failing stream is one WARN when it starts failing and one
// INFO when it is back. Java: ContainerEvents.
type ContainerEvents struct {
	argv    docker.Argv
	names   names.Names
	cursor  statefile.File
	records otlp.Records
	stream  StreamFunc
	now     func() time.Time
	sleep   SleepFunc
	hold    time.Duration
	log     *slog.Logger

	mu            sync.Mutex
	lastSeen      int64
	delivered     int64
	unparsed      int64
	lastWords     string
	failing       bool
	cursorFailing bool

	runMu  sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
	closed bool
}

// NewContainerEvents is the reader; nil seams are production's.
func NewContainerEvents(binary, targetID, stateDir string, records otlp.Records, stream StreamFunc,
	now func() time.Time, sleep SleepFunc, hold time.Duration, log *slog.Logger) *ContainerEvents {
	if stream == nil {
		stream = ForkedStream
	}
	if now == nil {
		now = time.Now
	}
	if sleep == nil {
		sleep = sleepCtx
	}
	if records == nil {
		records = otlp.Off
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &ContainerEvents{argv: docker.Argv{Binary: binary}, names: names.New(targetID),
		cursor: statefile.In(stateDir, EventsCursor), records: records, stream: stream, now: now,
		sleep: sleep, hold: hold, log: log, lastSeen: -1}
}

// Start runs the reader on a goroutine of its own; a second call does nothing.
func (e *ContainerEvents) Start(ctx context.Context) {
	e.runMu.Lock()
	defer e.runMu.Unlock()
	if e.done != nil || e.closed {
		return
	}
	ctx, e.cancel = context.WithCancel(ctx)
	e.done = make(chan struct{})
	go func() {
		defer close(e.done)
		defer func() {
			if p := recover(); p != nil {
				e.log.Warn(fmt.Sprintf("system-runner stopped reading docker's container events: %v", p))
			}
		}()
		e.Run(ctx)
	}()
}

// Close stops the reader: the stream in flight is killed, no other is started.
// Waits a moment for the goroutine, never longer than 10 s.
func (e *ContainerEvents) Close() {
	e.runMu.Lock()
	e.closed = true
	cancel, done := e.cancel, e.done
	e.runMu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
	}
}

// Run is the loop: resume, stream, back off, until ctx ends.
func (e *ContainerEvents) Run(ctx context.Context) {
	e.resumeFromCursor()
	firstStart := int64(-1)
	backoff := EventsFirstBackoff
	for ctx.Err() == nil {
		e.mu.Lock()
		from := e.lastSeen
		if from < 0 {
			from = firstStart
		}
		e.delivered, e.lastWords = 0, ""
		e.mu.Unlock()
		var since *string
		if from >= 0 {
			s := Since(from)
			since = &s
		}
		if firstStart < 0 {
			firstStart = e.now().UnixNano()
		}
		started := e.now()
		var result docker.Result
		argv, err := e.argv.Events(EventActions, since, EventFormat)
		if err != nil {
			result = docker.Result{ExitCode: -1, Output: err.Error()}
		} else {
			result = e.stream(ctx, argv, e.hold, e.lineSafely)
		}
		if ctx.Err() != nil {
			return
		}
		lived := e.now().Sub(started) >= EventsHealthy
		e.mu.Lock()
		healthy := e.delivered > 0 || result.TimedOut || lived
		reason := e.lastWords
		e.mu.Unlock()
		if healthy {
			backoff = EventsFirstBackoff
			e.recovered()
		} else if result.ExitCode != 0 {
			e.failingNow(result, reason)
		}
		e.sleep(ctx, backoff)
		if !healthy {
			backoff = min(backoff*2, EventsMaxBackoff)
		}
	}
}

func (e *ContainerEvents) failingNow(result docker.Result, reason string) {
	e.mu.Lock()
	if e.failing {
		e.mu.Unlock()
		return
	}
	e.failing = true
	e.mu.Unlock()
	why := reason
	if why == "" {
		why = strings.TrimSpace(result.Output)
	}
	if why == "" {
		why = "exit " + strconv.Itoa(result.ExitCode)
	}
	e.log.Warn(fmt.Sprintf("system-runner cannot read docker's container events: %s; trying again, up to every %ds",
		why, int(EventsMaxBackoff/time.Second)))
}

func (e *ContainerEvents) recovered() {
	e.mu.Lock()
	was := e.failing
	e.failing = false
	e.mu.Unlock()
	if was {
		e.log.Info("system-runner reads docker's container events again")
	}
}

// resumeFromCursor takes the kept place, unless it is absent, unreadable or stale.
func (e *ContainerEvents) resumeFromCursor() {
	kept, ok := e.cursor.Read()
	if !ok || kept == "" {
		return
	}
	at, err := strconv.ParseInt(kept, 10, 64)
	if err != nil {
		e.log.Info(fmt.Sprintf("system-runner ignores %s: not a time", e.cursor.Path))
		return
	}
	if at <= 0 || at < e.now().UnixNano()-EventsStale.Nanoseconds() {
		e.log.Info(fmt.Sprintf("system-runner reads docker's container events from now: the place it kept is older than %d minutes",
			int(EventsStale/time.Minute)))
		return
	}
	e.mu.Lock()
	e.lastSeen = at
	e.mu.Unlock()
}

func (e *ContainerEvents) lineSafely(raw string) {
	defer func() {
		if recover() != nil {
			e.mu.Lock()
			e.unparsed++
			e.mu.Unlock()
		}
	}()
	e.Line(raw)
}

// Line is one line of the stream: an event shipped, docker's words kept, or a line skipped.
func (e *ContainerEvents) Line(raw string) {
	if !strings.HasPrefix(raw, EventMark+"|") {
		if words := strings.TrimSpace(raw); words != "" {
			if len(words) > wordsMax {
				words = words[:wordsMax]
			}
			e.mu.Lock()
			e.lastWords = words
			e.mu.Unlock()
		}
		return
	}
	ev, ok := ParseEvent(raw)
	e.mu.Lock()
	if !ok {
		first := e.unparsed == 0
		e.unparsed++
		e.mu.Unlock()
		if first {
			e.log.Debug("system-runner skipped a docker event line it could not read: " + raw)
		}
		return
	}
	if ev.TimeNano <= e.lastSeen {
		e.mu.Unlock()
		return
	}
	e.records.Ship(EventRecord(ev, e.names))
	e.lastSeen = ev.TimeNano
	e.delivered++
	back := e.failing
	e.failing = false
	keep := e.lastSeen
	e.mu.Unlock()
	if back {
		e.log.Info("system-runner reads docker's container events again")
	}
	err := e.cursor.Write(strconv.FormatInt(keep, 10))
	e.mu.Lock()
	warn := err != nil && !e.cursorFailing
	e.cursorFailing = err != nil
	e.mu.Unlock()
	if warn {
		e.log.Warn(fmt.Sprintf("system-runner could not keep its place in docker's container events in %s: %s", e.cursor.Path, err))
	}
}

// Unparsed is how many event lines were skipped as unreadable.
func (e *ContainerEvents) Unparsed() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.unparsed
}

// ParseEvent reads EventFormat's line; false when it is not one.
func ParseEvent(line string) (Event, bool) {
	f := strings.Split(line, "|")
	if len(f) != 8 || f[0] != EventMark {
		return Event{}, false
	}
	t, err := strconv.ParseInt(strings.TrimSpace(f[1]), 10, 64)
	if err != nil {
		return Event{}, false
	}
	ev := Event{TimeNano: t, Action: strings.TrimSpace(f[2]), ID: strings.TrimSpace(f[3]), Name: strings.TrimSpace(f[4]),
		Image: strings.TrimSpace(f[5]), ExitCode: strings.TrimSpace(f[6]), Signal: strings.TrimSpace(f[7])}
	if t <= 0 || !slices.Contains(EventActions, ev.Action) || !hexID.MatchString(ev.ID) ||
		(ev.ExitCode != "" && !number.MatchString(ev.ExitCode)) || (ev.Signal != "" && !number.MatchString(ev.Signal)) {
		return Event{}, false
	}
	return ev, true
}

// EventRecord is the record an event ships as: its own time, one readable
// line, the attributes below and no other (never another label of the
// container's, which may carry anything). WARN for an oom and a die with a
// non-zero exit code; INFO otherwise.
func EventRecord(ev Event, n names.Names) otlp.NodeRecord {
	shown := ev.Name
	if shown == "" {
		shown = ev.ID[:12]
	}
	body := ev.Action + " " + shown
	attrs := []otlp.Attr{{Key: RecordKind, Value: EventKind}, {Key: "docker.event", Value: ev.Action}, {Key: "container.id", Value: ev.ID},
		{Key: "container.name", Value: ev.Name}, {Key: "container.image", Value: ev.Image}}
	level := otlp.Info
	switch ev.Action {
	case "die":
		if ev.ExitCode != "" {
			body += " exit " + ev.ExitCode
			attrs = append(attrs, otlp.Attr{Key: "exit.code", Value: ev.ExitCode})
			if code, _ := strconv.Atoi(ev.ExitCode); code != 0 {
				level = otlp.Warn
			}
		}
	case "kill":
		if ev.Signal != "" {
			body += " signal " + ev.Signal
			attrs = append(attrs, otlp.Attr{Key: "signal", Value: ev.Signal})
		}
	case "oom":
		level = otlp.Warn
	}
	if lease, ok := n.LeaseOf(ev.Name); ok {
		attrs = append(attrs, otlp.Attr{Key: "qits.lease.id", Value: lease})
	}
	return otlp.NodeRecord{EpochNanos: ev.TimeNano, Level: level, Body: body, Attributes: attrs}
}

// Since is --since for a TimeNano: unix seconds and the nine-digit fraction.
func Since(timeNano int64) string {
	return fmt.Sprintf("%d.%09d", timeNano/1_000_000_000, timeNano%1_000_000_000)
}

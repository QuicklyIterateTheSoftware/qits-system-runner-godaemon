package facts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/otlp"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/statefile"
)

// The kernel log's constants. Java: KernelLog.
const (
	KernelKind   = "kernel"
	KernelCursor = "kernel-log.cursor"
	// KernelRetry is how long an unreadable device waits before the next open.
	KernelRetry = 10 * time.Minute
	// KernelPoll is how often a regular file is asked again past its end.
	KernelPoll = time.Second
	// liveAfter: a record arriving after this long a wait is live, stamped now.
	liveAfter = time.Second
	// kernelBuffer is one read: at least a whole record.
	kernelBuffer = 16 * 1024
	// pendingMax: a partial line longer than this is not a record, and is dropped.
	pendingMax = 64 * 1024
)

// KernelMatches is what a shipped line contains: an OOM kill or a fatal fault.
var KernelMatches = []string{"Out of memory", "oom-kill:", "Killed process", "invoked oom-killer",
	"segfault at", "general protection fault"}

var (
	dockerCgroup = regexp.MustCompile(`(?:docker-([0-9a-f]{64})\.scope|/docker/([0-9a-f]{64}))`)
	buildkitStep = regexp.MustCompile(`/buildkit/([0-9A-Za-z_-]+)`)
)

// KernelLog ships the node kernel's OOM-killer and fatal-fault lines to the
// target's own bucket (qits-3206), only those (KernelMatches). Best effort:
// the device is there only where the node has it and the install line handed
// it over; a device that cannot be opened is one INFO line naming the path and
// the reason, and another open every KernelRetry, logged again only when the
// reason changes or it succeeds. Each read of /dev/kmsg returns one record,
// "<prio>,<seq>,<timestamp_us>,<flags>[,...];<message>\n", then continuation
// lines that start with a space, which are ignored; the same parser reads a
// regular file and polls at its end. EPIPE is the ring overrunning the reader,
// which reads on. A record's time is boot (now minus /proc/uptime at each
// open) plus its timestamp, never in the future; one arriving after a wait of
// a second or more is live, stamped now, and the boot offset follows it. The
// boot id and the last shipped sequence number are kept in the state
// directory, so a restart ships nothing twice and a new boot starts afresh. A
// line whose cgroup is one of this runner's lease containers, or the builder's,
// names the leases (qits-3739). Java: KernelLog.
type KernelLog struct {
	device, uptime, bootIDFile string
	cursor                     statefile.File
	records                    otlp.Records
	now                        func() time.Time
	sleep                      SleepFunc
	retry, poll                time.Duration
	leaseOf                    func(containerID string) []string
	log                        *slog.Logger

	// the reader goroutine's alone
	lastReason    string
	cursorFailing bool
	bootID        string
	lastSeq       int64
	bootNanos     int64

	runMu  sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
	open   io.Closer
	closed bool
}

// NewKernelLog is the reader over k; nil seams are production's.
func NewKernelLog(k settings.KernelLog, stateDir string, records otlp.Records, now func() time.Time,
	sleep SleepFunc, retry, poll time.Duration, leaseOf func(string) []string, log *slog.Logger) *KernelLog {
	if now == nil {
		now = time.Now
	}
	if sleep == nil {
		sleep = sleepCtx
	}
	if records == nil {
		records = otlp.Off
	}
	if leaseOf == nil {
		leaseOf = func(string) []string { return nil }
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &KernelLog{device: k.Device, uptime: k.Uptime, bootIDFile: k.BootID,
		cursor: statefile.In(stateDir, KernelCursor), records: records, now: now, sleep: sleep,
		retry: retry, poll: poll, leaseOf: leaseOf, log: log, lastSeq: -1, bootNanos: -1}
}

// Start runs the reader on a goroutine of its own unless it is off; once only.
func (k *KernelLog) Start(ctx context.Context) {
	k.runMu.Lock()
	defer k.runMu.Unlock()
	if k.done != nil || k.closed {
		return
	}
	if k.device == "" {
		k.log.Info(fmt.Sprintf("system-runner does not read the kernel log: %s is empty", identity.Env(settings.Kmsg)))
		return
	}
	ctx, k.cancel = context.WithCancel(ctx)
	k.done = make(chan struct{})
	go func() {
		defer close(k.done)
		defer func() {
			if p := recover(); p != nil {
				k.log.Warn(fmt.Sprintf("system-runner stopped reading the kernel log: %v", p))
			}
		}()
		k.Run(ctx)
	}()
}

// Close stops the reader: the device is closed under a blocked read, and this
// waits only a moment.
func (k *KernelLog) Close() {
	k.runMu.Lock()
	k.closed = true
	cancel, done, open := k.cancel, k.done, k.open
	k.runMu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	if open != nil {
		_ = open.Close()
	}
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
	}
}

// Run opens, reads until it fails, waits retry, again; until ctx ends.
func (k *KernelLog) Run(ctx context.Context) {
	for ctx.Err() == nil {
		f, err := os.Open(k.device)
		if err == nil {
			k.runMu.Lock()
			k.open = f
			k.runMu.Unlock()
			k.opened()
			err = k.ReadFrom(ctx, f)
			_ = f.Close()
			if err == nil || ctx.Err() != nil {
				return
			}
		}
		if ctx.Err() != nil {
			return
		}
		if reason := Reason(err); reason != k.lastReason {
			k.lastReason = reason
			k.log.Info(fmt.Sprintf("system-runner does not read the kernel log at %s: %s; it tries again every %d minutes",
				k.device, reason, int(k.retry/time.Minute)))
		}
		k.sleep(ctx, k.retry)
	}
}

func (k *KernelLog) opened() {
	if k.lastReason != "" || k.bootID == "" {
		k.log.Info("system-runner reads the kernel log at " + k.device)
	}
	k.lastReason = ""
	k.bootNanos = k.readBootNanos()
	id, _ := readStripped(k.bootIDFile)
	if id != k.bootID {
		k.bootID = id
		k.lastSeq = k.keptSeq(id)
	}
}

func (k *KernelLog) keptSeq(id string) int64 {
	kept, ok := k.cursor.Read()
	if id == "" || !ok {
		return -1
	}
	f := strings.Fields(kept)
	if len(f) != 2 || f[0] != id {
		return -1
	}
	seq, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil {
		return -1
	}
	return seq
}

func (k *KernelLog) readBootNanos() int64 {
	text, ok := readStripped(k.uptime)
	if !ok {
		return -1
	}
	f := strings.Fields(text)
	if len(f) == 0 {
		return -1
	}
	seconds, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return -1
	}
	return k.now().UnixNano() - int64(seconds*1e9)
}

// ReadFrom reads records off an open device or file until ctx ends; a failure
// other than EPIPE is returned.
func (k *KernelLog) ReadFrom(ctx context.Context, in io.Reader) error {
	buf := make([]byte, kernelBuffer)
	var pending []byte
	idleSince := int64(-1)
	for ctx.Err() == nil {
		before := k.now().UnixNano()
		n, err := in.Read(buf)
		if n > 0 {
			waitedFrom := before
			if idleSince >= 0 {
				waitedFrom = idleSince
			}
			idleSince = -1
			live := k.now().UnixNano()-waitedFrom >= liveAfter.Nanoseconds()
			pending = append(pending, buf[:n]...)
			pending = k.lines(pending, live)
			continue
		}
		switch {
		case err == nil || errors.Is(err, io.EOF):
			if idleSince < 0 {
				idleSince = before
			}
			k.sleep(ctx, k.poll)
		case brokenPipe(err):
			continue
		default:
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}
	return nil
}

// lines handles every whole line of pending, the first record of them live if live; the rest is kept.
func (k *KernelLog) lines(pending []byte, live bool) []byte {
	start := 0
	for i, c := range pending {
		if c == '\n' {
			if k.Record(string(pending[start:i]), live) {
				live = false
			}
			start = i + 1
		}
	}
	rest := pending[start:]
	if len(rest) > pendingMax {
		return nil
	}
	return append([]byte(nil), rest...)
}

// Record handles one line: a record (shipped or not) answers true; a continuation or junk, false.
func (k *KernelLog) Record(line string, live bool) bool {
	p, ok := ParseKmsg(line)
	if !ok {
		return false
	}
	now := k.now().UnixNano()
	var at int64
	if live {
		k.bootNanos = now - p.TimestampMicros*1000
		at = now
	} else if k.bootNanos < 0 {
		at = now
	} else {
		at = min(now, k.bootNanos+p.TimestampMicros*1000)
	}
	if p.Seq <= k.lastSeq || !Matches(p.Message) {
		return true
	}
	k.records.Ship(KernelRecord(p, at, k.leaseOf))
	k.lastSeq = p.Seq
	if k.bootID != "" {
		k.keep()
	}
	return true
}

func (k *KernelLog) keep() {
	err := k.cursor.Write(k.bootID + " " + strconv.FormatInt(k.lastSeq, 10))
	if err != nil && !k.cursorFailing {
		k.log.Warn(fmt.Sprintf("system-runner could not keep its place in the kernel log in %s: %s", k.cursor.Path, err))
	}
	k.cursorFailing = err != nil
}

// Kmsg is a record's header and text.
type Kmsg struct {
	Priority        int
	Seq             int64
	TimestampMicros int64
	Message         string
}

// ParseKmsg reads a /dev/kmsg record line; false for a continuation line or anything else.
func ParseKmsg(line string) (Kmsg, bool) {
	if line == "" || strings.HasPrefix(line, " ") {
		return Kmsg{}, false
	}
	semi := strings.IndexByte(line, ';')
	if semi < 0 {
		return Kmsg{}, false
	}
	h := strings.Split(line[:semi], ",")
	if len(h) < 3 {
		return Kmsg{}, false
	}
	prio, e1 := strconv.Atoi(strings.TrimSpace(h[0]))
	seq, e2 := strconv.ParseInt(strings.TrimSpace(h[1]), 10, 64)
	ts, e3 := strconv.ParseInt(strings.TrimSpace(h[2]), 10, 64)
	if e1 != nil || e2 != nil || e3 != nil || prio < 0 || seq < 0 || ts < 0 {
		return Kmsg{}, false
	}
	return Kmsg{Priority: prio, Seq: seq, TimestampMicros: ts, Message: line[semi+1:]}, true
}

// Matches reports whether message is one KernelMatches ships.
func Matches(message string) bool {
	for _, m := range KernelMatches {
		if strings.Contains(message, m) {
			return true
		}
	}
	return false
}

// KernelContainerID is the docker container a message's cgroup names, under either driver's spelling.
func KernelContainerID(message string) (string, bool) {
	m := dockerCgroup.FindStringSubmatch(message)
	if m == nil {
		return "", false
	}
	if m[1] != "" {
		return m[1], true
	}
	return m[2], true
}

// BuildkitExecID is the BuildKit step a message's cgroup names (.../buildkit/<exec id>).
func BuildkitExecID(message string) (string, bool) {
	m := buildkitStep.FindStringSubmatch(message)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// KernelRecord is WARN, the kernel's text, its sequence and priority, the
// container when it names one, the BuildKit step when its cgroup is one, and
// the leases leaseOf names for that container: qits.lease.id for one,
// qits.lease.ids (comma-separated) for several.
func KernelRecord(p Kmsg, epochNanos int64, leaseOf func(string) []string) otlp.NodeRecord {
	attrs := []otlp.Attr{{Key: RecordKind, Value: KernelKind}, {Key: "kernel.seq", Value: strconv.FormatInt(p.Seq, 10)},
		{Key: "kernel.priority", Value: strconv.Itoa(p.Priority)}}
	container, ok := KernelContainerID(p.Message)
	if ok {
		attrs = append(attrs, otlp.Attr{Key: "container.id", Value: container})
		if step, ok := BuildkitExecID(p.Message); ok {
			attrs = append(attrs, otlp.Attr{Key: "buildkit.exec.id", Value: step})
		}
		switch leases := leaseOf(container); {
		case len(leases) == 1:
			attrs = append(attrs, otlp.Attr{Key: "qits.lease.id", Value: leases[0]})
		case len(leases) > 1:
			attrs = append(attrs, otlp.Attr{Key: "qits.lease.ids", Value: strings.Join(leases, ",")})
		}
	}
	return otlp.NodeRecord{EpochNanos: epochNanos, Level: otlp.Warn, Body: p.Message, Attributes: attrs}
}

// Reason is why an open or read failed, in the system's words: "No such file or directory".
func Reason(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		s := errno.Error()
		if s != "" {
			return strings.ToUpper(s[:1]) + s[1:]
		}
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	if err == nil {
		return "unknown"
	}
	return err.Error()
}

func brokenPipe(err error) bool {
	return errors.Is(err, syscall.EPIPE) || strings.Contains(strings.ToLower(err.Error()), "broken pipe")
}

func readStripped(path string) (string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return string(bytes.TrimSpace(b)), true
}

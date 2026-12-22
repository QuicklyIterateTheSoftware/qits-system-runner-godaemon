package runner

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SlowDockerCall is how long a docker call takes before it is logged, and
// SlowDockerEvery how often the runner's child processes are looked at
// (qits-4386). Java: SlowDockerCalls.SLOW, EVERY.
const (
	SlowDockerCall  = 5 * time.Second
	SlowDockerEvery = time.Second
)

// slowGroups is the commands whose second word is part of the verb.
var slowGroups = []string{"image", "volume", "network", "container", "system", "builder", "buildx", "service"}

var lowerWord = regexp.MustCompile(`^[a-z]+$`)

// slowCall is one child process: its verb, "" for one that is not logged, and
// when it was first seen.
type slowCall struct {
	verb  string
	since time.Time
}

// SlowDockerCalls logs every docker call that takes long, once, when it is
// over: its verb and how long it took (qits-4386). The calls are made in many
// places (RunWithin, the integrations driver, the areas' streams), so this does
// not time each call but watches the runner's own child processes, once a
// second; a time is therefore exact to about a second. An event stream, a
// sign-in and the watcher of a lease's command (quiet) are open for as long as
// they are wanted and are never logged. Only the verb is read off a command
// line, as its arguments may hold secrets. Java: SlowDockerCalls.
type SlowDockerCalls struct {
	log    *slog.Logger
	binary string
	quiet  func(pid int) bool
	slow   time.Duration
	every  time.Duration

	// The seams: the runner's child processes, one's command line, the clock.
	children func() ([]int, error)
	cmdline  func(pid int) ([]string, error)
	now      func() time.Time

	mu    sync.Mutex
	calls map[int]slowCall
	stop  chan struct{}
	once  sync.Once
	ended bool
}

// NewSlowDockerCalls watches this process's children for docker calls of
// binary over slow, looking every period. quiet reports a pid that is a lease
// command's watcher (leases: LeaseExecs.watches); nil is none. Start starts it.
func NewSlowDockerCalls(log *slog.Logger, binary string, quiet func(pid int) bool, slow, every time.Duration) *SlowDockerCalls {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if quiet == nil {
		quiet = func(int) bool { return false }
	}
	return &SlowDockerCalls{log: log, binary: binary, quiet: quiet, slow: slow, every: every,
		children: procChildren, cmdline: procCmdline, now: time.Now,
		calls: map[int]slowCall{}, stop: make(chan struct{})}
}

// Start looks every period on a goroutine of its own until Close.
func (s *SlowDockerCalls) Start() {
	go func() {
		t := time.NewTicker(s.every)
		defer t.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-t.C:
				if !s.look() {
					return
				}
			}
		}
	}()
}

// Close ends the watch.
func (s *SlowDockerCalls) Close() { s.once.Do(func() { close(s.stop) }) }

// look is one look; false once the watch has ended.
func (s *SlowDockerCalls) look() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return false
	}
	pids, err := s.children()
	if err != nil {
		// A log line is not worth more than this: the watch ends, the runner goes on.
		s.log.Info("system-runner does not log slow docker calls: " + err.Error())
		s.ended = true
		return false
	}
	now := s.now()
	alive := make(map[int]bool, len(pids))
	for _, pid := range pids {
		alive[pid] = true
		call, known := s.calls[pid]
		if !known {
			call = slowCall{verb: s.verbOf(pid), since: now}
		}
		// asked at every look: a watcher is only known to be one a moment after it was started
		if call.verb != "" && s.quiet(pid) {
			call.verb = ""
		}
		s.calls[pid] = call
	}
	for pid, call := range s.calls {
		if alive[pid] {
			continue
		}
		delete(s.calls, pid)
		took := now.Sub(call.since)
		if call.verb != "" && took >= s.slow {
			s.log.Info(fmt.Sprintf("system-runner's docker %s took %d s", call.verb, int64(took/time.Second)))
		}
	}
	return true
}

func (s *SlowDockerCalls) verbOf(pid int) string {
	argv, err := s.cmdline(pid)
	if err != nil {
		return ""
	}
	return DockerVerb(s.binary, argv)
}

// DockerVerb is "run", "volume create", ...; "" when argv is no docker call to
// log. Never an argument. Java: SlowDockerCalls.verb.
func DockerVerb(binary string, argv []string) string {
	at := 0
	// a script that stands in for docker has its interpreter before it
	for at < len(argv) && at < 2 && argv[at] != binary && !strings.HasSuffix(argv[at], "/docker") {
		at++
	}
	if at >= len(argv) || at == 2 {
		return ""
	}
	at++
	if at < len(argv) && argv[at] == "--config" {
		at += 2
	}
	if at >= len(argv) || !lowerWord.MatchString(argv[at]) || argv[at] == "events" {
		return ""
	}
	if argv[at] == "run" && slices.Contains(argv, "-i") {
		return "" // a sign-in: it waits for a person
	}
	if slices.Contains(slowGroups, argv[at]) && at+1 < len(argv) && lowerWord.MatchString(argv[at+1]) {
		return argv[at] + " " + argv[at+1]
	}
	return argv[at]
}

// procChildren is this process's children: every thread's
// /proc/self/task/<tid>/children, else a scan of /proc/<pid>/stat for its ppid.
func procChildren() ([]int, error) {
	tasks, err := filepath.Glob("/proc/self/task/*/children")
	if err == nil && len(tasks) > 0 {
		var out []int
		read := false
		for _, f := range tasks {
			b, err := os.ReadFile(f)
			if err != nil {
				continue // the thread ended
			}
			read = true
			for _, field := range strings.Fields(string(b)) {
				if pid, err := strconv.Atoi(field); err == nil {
					out = append(out, pid)
				}
			}
		}
		if read {
			return out, nil
		}
	}
	return scanChildren(os.Getpid())
}

func scanChildren(self int) ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var out []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
		if err != nil {
			continue
		}
		if ppid, ok := statParent(string(b)); ok && ppid == self {
			out = append(out, pid)
		}
	}
	if out == nil && len(entries) == 0 {
		return nil, errors.New("/proc lists no process")
	}
	return out, nil
}

// statParent is the ppid of a /proc/<pid>/stat line: the second field after
// the command, which is in parentheses and may hold anything.
func statParent(stat string) (int, bool) {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return 0, false
	}
	f := strings.Fields(stat[end+1:])
	if len(f) < 2 {
		return 0, false
	}
	ppid, err := strconv.Atoi(f[1])
	return ppid, err == nil
}

func procCmdline(pid int) ([]string, error) {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimRight(string(b), "\x00"), "\x00"), nil
}

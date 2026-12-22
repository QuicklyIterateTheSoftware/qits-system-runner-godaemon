package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeProcs is the child processes a SlowDockerCalls sees, and a clock.
type fakeProcs struct {
	mu   sync.Mutex
	argv map[int][]string
	now  time.Time
	err  error
}

func (f *fakeProcs) children() ([]int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []int
	for pid := range f.argv {
		out = append(out, pid)
	}
	return out, f.err
}

func (f *fakeProcs) cmdline(pid int) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a, ok := f.argv[pid]; ok {
		return a, nil
	}
	return nil, errors.New("gone")
}

func (f *fakeProcs) clock() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.now }

func (f *fakeProcs) tick(d time.Duration) { f.mu.Lock(); f.now = f.now.Add(d); f.mu.Unlock() }

func watched(quiet func(int) bool) (*SlowDockerCalls, *fakeProcs, *bytes.Buffer) {
	var buf bytes.Buffer
	s := NewSlowDockerCalls(slog.New(slog.NewJSONHandler(&buf, nil)), "docker", quiet, time.Second, 100*time.Millisecond)
	f := &fakeProcs{argv: map[int][]string{}, now: time.Unix(1000, 0)}
	s.children, s.cmdline, s.now = f.children, f.cmdline, f.clock
	return s, f, &buf
}

func messages(t *testing.T, buf *bytes.Buffer) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(line, err)
		}
		out = append(out, m["level"].(string)+" "+m["msg"].(string))
	}
	return out
}

// Java: SlowDockerCallsTest.aSlowCallIsLoggedOnceWithItsVerbAndTimeAndNoArgument.
func TestASlowCallIsLoggedOnceWithItsVerbAndTimeAndNoArgument(t *testing.T) {
	s, f, buf := watched(nil)
	f.argv[10] = []string{"docker", "run", "--rm", "-e", "TOKEN=s3cr3t", "i"}
	f.argv[11] = []string{"docker", "ps"}
	s.look()
	f.tick(100 * time.Millisecond)
	delete(f.argv, 11) // a quick one
	s.look()
	f.tick(1900 * time.Millisecond)
	s.look()
	delete(f.argv, 10)
	f.tick(100 * time.Millisecond)
	s.look()
	s.look()
	got := messages(t, buf)
	if !slices.Equal(got, []string{"INFO system-runner's docker run took 2 s"}) {
		t.Fatal(got)
	}
	if strings.Contains(buf.String(), "s3cr3t") {
		t.Fatal("an argument reached the log")
	}
}

// Java: SlowDockerCallsTest.theVerbIsOneWordOrTwoAndNeverAnArgument.
func TestTheVerbIsOneWordOrTwoAndNeverAnArgument(t *testing.T) {
	split := func(s string) []string { return strings.Split(s, "\x00") }
	for _, c := range []struct{ argv, want string }{
		{"/usr/bin/docker\x00run\x00-e\x00T=x\x00", "run"},
		{"docker\x00volume\x00create\x00--label\x00a=b", "volume create"},
		{"docker\x00--config\x00/tmp/x\x00pull\x00img", "pull"},
		{"docker\x00exec\x00-i\x00c\x00sh", "exec"},
		{"docker\x00events\x00--filter", ""},
		{"sleep\x00run", ""},
		{"docker\x00run\x00--rm\x00--name\x00s\x00-i\x00img", ""}, // a sign-in waits for a person
		{"/bin/sh\x00/tmp/fake/docker\x00image\x00pull\x00x", "image pull"},
	} {
		if got := DockerVerb("docker", split(c.argv)); got != c.want {
			t.Errorf("%q: %q, want %q", c.argv, got, c.want)
		}
	}
}

// A watcher is registered a moment after its process was started. Java:
// SlowDockerCallsTest.aWatcherSeenBeforeItIsRegisteredIsNotLogged.
func TestAWatcherSeenBeforeItIsRegisteredIsNotLogged(t *testing.T) {
	asked := map[int]bool{}
	s, f, buf := watched(func(pid int) bool { seen := asked[pid]; asked[pid] = true; return seen })
	f.argv[20] = []string{"docker", "exec", "c", "sh"}
	s.look()
	f.tick(2 * time.Second)
	s.look()
	delete(f.argv, 20)
	s.look()
	if got := messages(t, buf); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestAWatchThatCannotListEndsWithOneLine(t *testing.T) {
	s, f, buf := watched(nil)
	f.err = errors.New("no /proc")
	if s.look() || s.look() {
		t.Fatal("the watch went on")
	}
	if got := messages(t, buf); !slices.Equal(got, []string{"INFO system-runner does not log slow docker calls: no /proc"}) {
		t.Fatal(got)
	}
}

func TestTheChildrenAreThisProcesssOwn(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	cmd := exec.Command("sleep", "5")
	if err := cmd.Start(); err != nil {
		t.Skip("no sleep: ", err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	pids, err := procChildren()
	if err != nil || !slices.Contains(pids, cmd.Process.Pid) {
		t.Fatal(pids, err)
	}
	scanned, err := scanChildren(cmd.Process.Pid) // the child has no children
	if err != nil || len(scanned) != 0 {
		t.Fatal(scanned, err)
	}
	argv, err := procCmdline(cmd.Process.Pid)
	if err != nil || DockerVerb("docker", argv) != "" || argv[len(argv)-1] != "5" {
		t.Fatal(argv, err)
	}
	if ppid, ok := statParent("123 (a) b) S 77 1 1"); !ok || ppid != 77 {
		t.Fatal(ppid, ok)
	}
}

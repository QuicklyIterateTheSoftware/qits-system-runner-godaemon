package signin

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// The forked seam: a prompt without a newline arrives before stdin is written,
// what is written reaches the process, and the exit code comes after the output.
func TestTheForkedSeamStreamsAPromptKeepsStdinOpenAndReportsTheExit(t *testing.T) {
	var mu sync.Mutex
	var out strings.Builder
	prompted := make(chan struct{}, 1)
	p, err := Forked.Start([]string{"sh", "-c", `printf 'Paste code > '; read code; echo "got $code" >&2; exit 3`},
		func(chunk string) {
			mu.Lock()
			out.WriteString(chunk)
			has := strings.Contains(out.String(), "Paste code > ")
			mu.Unlock()
			if has {
				select {
				case prompted <- struct{}{}:
				default:
				}
			}
		})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-prompted:
	case <-time.After(10 * time.Second):
		t.Fatal("the prompt never arrived")
	}
	if err := p.Write("abc\n"); err != nil {
		t.Fatal(err)
	}
	exited := make(chan int, 1)
	p.OnExit(func(code int) { exited <- code })
	select {
	case code := <-exited:
		if code != 3 {
			t.Fatalf("exit %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no exit")
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(out.String(), "got abc") {
		t.Fatalf("stderr is merged and read before the exit: %q", out.String())
	}
	late := make(chan int, 1)
	p.OnExit(func(code int) { late <- code })
	if <-late != 3 {
		t.Fatal("a late OnExit is called at once")
	}
}

func TestAKilledProcessExitsWith137(t *testing.T) {
	p, err := Forked.Start([]string{"sh", "-c", "exec sleep 30"}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	exited := make(chan int, 1)
	p.OnExit(func(code int) { exited <- code })
	p.Kill()
	p.Kill()
	select {
	case code := <-exited:
		if code != 137 {
			t.Fatalf("exit %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no exit")
	}
}

func TestAProgramThatCannotStartIsAnError(t *testing.T) {
	if _, err := Forked.Start([]string{"/nonexistent/docker"}, func(string) {}); err == nil {
		t.Fatal("want an error")
	}
}

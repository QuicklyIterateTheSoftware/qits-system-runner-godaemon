package signin

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"unicode/utf8"
)

// Processes is the process seam a sign-in runs its `docker run -i` through:
// stdin open, stdout and stderr merged and streamed as they come. Java:
// SignInProcesses.
//
// The golib docker package's Run/Stream/RunSeparate capture a whole run under
// a deadline and take a fixed stdin up front, which is right for every other
// docker call and wrong for a login that prints a url, then waits minutes for
// a code on its stdin; so this seam is the area's own, and the suite drives a
// fake of it rather than docker. Only the argv is the library's.
type Processes interface {
	// Start starts argv. output is called with each chunk as it is read (not
	// per line: a prompt is printed without a newline after it), from one
	// goroutine of the process's own.
	Start(argv []string, output func(chunk string)) (Running, error)
}

// Running is one started process.
type Running interface {
	// Write writes text to its stdin.
	Write(text string) error
	// OnExit has fn called once with the exit code, once the process ended and
	// every byte of its output was read: at once when it already has.
	OnExit(fn func(code int))
	// Kill kills it; idempotent. The container behind a docker run is the caller's to remove.
	Kill()
}

// Forked is the real thing: a forked process and a goroutine reading its output in chunks.
var Forked Processes = forked{}

type forked struct{}

func (forked) Start(argv []string, output func(string)) (Running, error) {
	if len(argv) == 0 {
		return nil, errors.New("no command")
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	cmd.Stdout = w
	cmd.Stderr = w
	if err := cmd.Start(); err != nil {
		_ = r.Close()
		_ = w.Close()
		_ = stdin.Close()
		return nil, err
	}
	_ = w.Close()
	p := &process{cmd: cmd, stdin: stdin, done: make(chan struct{})}
	go func() {
		readChunks(r, output)
		_ = r.Close()
		p.code = exitCode(cmd.Wait())
		close(p.done)
		p.mu.Lock()
		fns := p.fns
		p.fns = nil
		p.mu.Unlock()
		for _, fn := range fns {
			fn(p.code)
		}
	}()
	return p, nil
}

// readChunks reads r to its end, handing output each chunk as whole characters.
func readChunks(r io.Reader, output func(string)) {
	buffer := make([]byte, 4096)
	var carry []byte
	for {
		n, err := r.Read(buffer)
		if n > 0 {
			chunk := append(carry, buffer[:n]...)
			cut := len(chunk)
			// keep a character cut by the read for the next chunk
			for i := len(chunk) - 1; i >= 0 && i >= len(chunk)-utf8.UTFMax; i-- {
				if utf8.RuneStart(chunk[i]) {
					if !utf8.FullRune(chunk[i:]) {
						cut = i
					}
					break
				}
			}
			carry = append([]byte(nil), chunk[cut:]...)
			if cut > 0 {
				output(string(chunk[:cut]))
			}
		}
		if err != nil {
			// a killed process closes its stream mid-read; its exit code still comes
			if len(carry) > 0 {
				output(string(carry))
			}
			return
		}
	}
}

// exitCode is the process's exit code, 128+signal for one killed by a signal (as the JDK reports it).
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
		return exit.ExitCode()
	}
	return -1
}

type process struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	done  chan struct{}
	code  int
	mu    sync.Mutex
	fns   []func(int)
}

func (p *process) Write(text string) error {
	_, err := io.WriteString(p.stdin, text)
	return err
}

func (p *process) OnExit(fn func(int)) {
	p.mu.Lock()
	select {
	case <-p.done:
		p.mu.Unlock()
		fn(p.code)
		return
	default:
	}
	p.fns = append(p.fns, fn)
	p.mu.Unlock()
}

func (p *process) Kill() {
	select {
	case <-p.done:
		return
	default:
	}
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
}

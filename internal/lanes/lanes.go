// Package lanes runs work on ordered lanes: jobs on one key run one after
// another in submission order, jobs on different keys run concurrently. It is
// how the dispatcher converges each lease independently: one lane per lease id
// (and per lease's execs), node-level work on lanes of its own, so a slow
// docker call on one lease never delays another lease's memory change, exec,
// report or teardown, while two changes to one lease never overtake each other.
//
// A lane's goroutine exists only while it has work, so a lease that ended
// leaves nothing behind.
package lanes

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
)

type job struct {
	slot string
	fn   func(ctx context.Context)
}

type lane struct {
	pending []*job
	running bool
}

// Lanes is a set of ordered lanes keyed by string.
type Lanes struct {
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	lanes  map[string]*lane
	wg     sync.WaitGroup
	closed bool
	busy   int
	log    *slog.Logger
}

// Option configures New.
type Option func(*Lanes)

// WithLogger is the logger a recovered panic is logged to (at ERROR, with the
// lane's key, the panic's value and the stack). Without it, slog.Default().
func WithLogger(log *slog.Logger) Option {
	return func(l *Lanes) {
		if log != nil {
			l.log = log
		}
	}
}

// New is an empty set of lanes; every job's ctx ends when Close is called.
func New(parent context.Context, opts ...Option) *Lanes {
	ctx, cancel := context.WithCancel(parent)
	l := &Lanes{ctx: ctx, cancel: cancel, lanes: map[string]*lane{}, log: slog.Default()}
	for _, o := range opts {
		o(l)
	}
	return l
}

// Submit queues fn at the end of key's lane. It reports false once closed.
func (l *Lanes) Submit(key string, fn func(ctx context.Context)) bool {
	return l.enqueue(key, &job{fn: fn})
}

// Coalesce queues fn on key's lane, replacing a job of the same slot that has
// not started yet (it keeps that job's place). Used for "converge this lease to
// the newest estate": three estates while a slow create runs become one
// convergence after it, to the newest.
func (l *Lanes) Coalesce(key, slot string, fn func(ctx context.Context)) bool {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return false
	}
	if ln := l.lanes[key]; ln != nil {
		for _, j := range ln.pending {
			if j.slot == slot {
				j.fn = fn
				l.mu.Unlock()
				return true
			}
		}
	}
	l.mu.Unlock()
	return l.enqueue(key, &job{slot: slot, fn: fn})
}

func (l *Lanes) enqueue(key string, j *job) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	ln := l.lanes[key]
	if ln == nil {
		ln = &lane{}
		l.lanes[key] = ln
	}
	ln.pending = append(ln.pending, j)
	l.busy++
	if !ln.running {
		ln.running = true
		l.wg.Add(1)
		go l.drain(key, ln)
	}
	return true
}

func (l *Lanes) drain(key string, ln *lane) {
	defer l.wg.Done()
	for {
		l.mu.Lock()
		if len(ln.pending) == 0 {
			ln.running = false
			if l.lanes[key] == ln {
				delete(l.lanes, key)
			}
			l.mu.Unlock()
			return
		}
		j := ln.pending[0]
		ln.pending = ln.pending[1:]
		l.mu.Unlock()
		l.run(key, j)
		l.mu.Lock()
		l.busy--
		l.mu.Unlock()
	}
}

// run is one job; a panic in it never takes its lane down, and is logged: the
// job's work is lost, which nobody would know otherwise.
func (l *Lanes) run(key string, j *job) {
	defer func() {
		if v := recover(); v != nil {
			l.log.Error(fmt.Sprintf("system-runner lost a job on lane %s to a panic: %v", key, v),
				slog.String("lane", key), slog.String("panic", fmt.Sprint(v)),
				slog.String("stack", string(debug.Stack())))
		}
	}()
	if l.ctx.Err() == nil {
		j.fn(l.ctx)
	}
}

// Barrier is a channel closed once every job queued on keys now has run.
// It does not hold the lanes: later jobs on those keys run after the barrier's
// marker, and other keys are untouched. Once the lanes are closed before
// that, it is never closed, and nothing is left waiting on it.
func (l *Lanes) Barrier(keys []string) <-chan struct{} {
	done := make(chan struct{})
	all := make(chan struct{})
	var left atomic.Int64
	left.Store(int64(len(keys)) + 1)
	mark := func() {
		if left.Add(-1) == 0 {
			close(all)
		}
	}
	for _, k := range keys {
		if !l.Submit(k, func(context.Context) { mark() }) {
			mark()
		}
	}
	mark()
	go func() {
		select {
		case <-all:
			close(done)
		case <-l.ctx.Done():
			// a closed lane skips its queued markers: the barrier never falls
			select {
			case <-all:
				close(done)
			default:
			}
		}
	}()
	return done
}

// Busy is the number of queued and running jobs.
func (l *Lanes) Busy() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.busy
}

// Pending reports whether key has queued or running work.
func (l *Lanes) Pending(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.lanes[key]
	return ok
}

// Close refuses new jobs and cancels the running ones' ctx; queued jobs are
// skipped. Wait waits for the goroutines.
func (l *Lanes) Close() {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	l.cancel()
}

// Wait waits until every lane goroutine has returned, or ctx ends.
func (l *Lanes) Wait(ctx context.Context) bool {
	done := make(chan struct{})
	go func() { l.wg.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

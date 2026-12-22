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
	"sort"
	"sync"
	"sync/atomic"
	"time"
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
//
// A job's ctx ends at Close, or when the parent's ends; a job on a lane that
// finishes (WithFinishing) is let finish its work by Finish instead, and its
// ctx ends only at the end of Finish's grace, at Close, or at Finish's.
type Lanes struct {
	ctx    context.Context
	cancel context.CancelFunc
	// soft is the ctx of the jobs that do not finish: it ends at Finish too.
	soft       context.Context
	softCancel context.CancelFunc
	finishes   func(key string) bool
	mu         sync.Mutex
	lanes      map[string]*lane
	wg         sync.WaitGroup
	closed     bool
	busy       int
	log        *slog.Logger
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

// WithFinishing names the lanes whose running job Finish lets finish
// (qits-4383): a convergence cut between a container's stop and its removal
// leaves it stopped, and the next runner would read that as the lease's exit.
// Their jobs' ctx does not end with the parent's either, only at Close or at
// the end of Finish.
func WithFinishing(finishes func(key string) bool) Option {
	return func(l *Lanes) { l.finishes = finishes }
}

// New is an empty set of lanes; every job's ctx ends when Close is called.
func New(parent context.Context, opts ...Option) *Lanes {
	l := &Lanes{lanes: map[string]*lane{}, log: slog.Default()}
	for _, o := range opts {
		o(l)
	}
	if l.finishes == nil {
		l.ctx, l.cancel = context.WithCancel(parent)
	} else {
		// the finishing jobs outlive the parent: the process's signal ends it
		l.ctx, l.cancel = context.WithCancel(context.WithoutCancel(parent))
		stop := context.AfterFunc(parent, l.cancelSoft)
		go func() { <-l.ctx.Done(); stop() }()
	}
	l.soft, l.softCancel = context.WithCancel(l.ctx)
	return l
}

func (l *Lanes) cancelSoft() { l.softCancel() }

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
	l.mu.Lock()
	closed := l.closed
	l.mu.Unlock()
	ctx := l.soft
	if l.finishes != nil && l.finishes(key) {
		ctx = l.ctx
	}
	if !closed && ctx.Err() == nil {
		j.fn(ctx)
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

// Idle reports whether no lane whose key counts has queued or running work:
// the others may be busy all the time (qits-4294 second review, N2).
func (l *Lanes) Idle(counts func(key string) bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k := range l.lanes {
		if counts(k) {
			return false
		}
	}
	return true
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

// Finish refuses new jobs and skips the queued ones, as Close does, but lets
// the running job of each finishing lane (WithFinishing) end its work, for
// grace at most, or until ctx ends; the others' ctx ends at once. Then every
// ctx ends. It reports whether all had ended by then; Wait waits for the
// goroutines that had not. Java: SystemRunnerDomain.finish.
func (l *Lanes) Finish(ctx context.Context, grace time.Duration) bool {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	l.softCancel()
	defer l.cancel()
	wait, cancel := context.WithTimeout(ctx, grace)
	defer cancel()
	return l.Wait(wait)
}

// Running is the keys whose lane has work, sorted.
func (l *Lanes) Running() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.lanes))
	for k := range l.lanes {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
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

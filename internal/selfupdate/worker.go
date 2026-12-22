package selfupdate

import (
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
)

// worker is the self-update's one goroutine: jobs run in order, one at a time,
// and delayed jobs are timers that queue theirs when due. After shutdown
// nothing queued, due or new runs; the job in flight finishes (never an
// interrupt). Java: the ScheduledThreadPoolExecutor of one thread with
// executeExistingDelayedTasksAfterShutdown false.
type worker struct {
	mu     sync.Mutex
	cond   *sync.Cond
	queue  []func()
	timers map[*time.Timer]struct{}
	down   bool
	done   chan struct{}
	log    *slog.Logger
}

func newWorker(log *slog.Logger) *worker {
	w := &worker{timers: map[*time.Timer]struct{}{}, done: make(chan struct{}), log: log}
	w.cond = sync.NewCond(&w.mu)
	go w.loop()
	return w
}

func (w *worker) loop() {
	defer close(w.done)
	for {
		w.mu.Lock()
		for len(w.queue) == 0 && !w.down {
			w.cond.Wait()
		}
		if w.down {
			w.mu.Unlock()
			return
		}
		job := w.queue[0]
		w.queue = w.queue[1:]
		w.mu.Unlock()
		w.run(job)
	}
}

// run is one job; a panic is logged and loses that job only, never the process.
func (w *worker) run(job func()) {
	defer func() {
		if p := recover(); p != nil && w.log != nil {
			w.log.Error(fmt.Sprintf("%s's self-update failed: %v\n%s", identity.LogName, p, debug.Stack()))
		}
	}()
	job()
}

// execute queues job; false when the worker is shut down.
func (w *worker) execute(job func()) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.down {
		return false
	}
	w.queue = append(w.queue, job)
	w.cond.Signal()
	return true
}

// after queues job once d has passed; nil when the worker is shut down.
// Stopping the timer drops the job.
func (w *worker) after(d time.Duration, job func()) *time.Timer {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.down {
		return nil
	}
	var t *time.Timer
	t = time.AfterFunc(d, func() {
		w.mu.Lock()
		delete(w.timers, t)
		w.mu.Unlock()
		w.execute(job)
	})
	w.timers[t] = struct{}{}
	return t
}

// cancel stops a timer after returned, so its job never queues; nil, or one
// already due, is nothing.
func (w *worker) cancel(t *time.Timer) {
	if t == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if t.Stop() && w.timers != nil {
		delete(w.timers, t)
	}
}

func (w *worker) stopped() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.down
}

func (w *worker) shutdown() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.down {
		return
	}
	w.down = true
	w.queue = nil
	for t := range w.timers {
		t.Stop()
	}
	w.timers = nil
	w.cond.Broadcast()
}

// await waits up to d for the goroutine to end after shutdown.
func (w *worker) await(d time.Duration) bool {
	select {
	case <-w.done:
		return true
	case <-time.After(d):
		return false
	}
}

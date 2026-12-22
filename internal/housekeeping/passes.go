package housekeeping

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Context is what this area's own passes are handed: who the runner is, its
// docker and its own resources, the deadline, the state directory, a clock and
// the log. Java: HousekeepingContext. Another area's pass
// (runner.HousekeepingPass) takes what it needs at its own construction.
type Context struct {
	RunnerID string
	Docker   *runner.Docker
	Own      *OwnResources
	Deadline time.Duration
	StateDir string
	Now      func() time.Time
	Log      *slog.Logger
}

// RunnerImagesPass removes images of the runner's own repository that are not
// the running image and that no container uses. Java: RunnerImagesPass.
type RunnerImagesPass struct{ Images *RunnerImages }

func (RunnerImagesPass) Name() string { return "runner-images" }
func (p RunnerImagesPass) Run(ctx context.Context) error {
	p.Images.SweepLeftovers(ctx)
	return nil
}

// DanglingImagesPass is `docker image prune -f`: dangling images only, never
// -a, safe beside a neighbour because a dangling image is nobody's by name.
// Java: DanglingImagesPass.
type DanglingImagesPass struct{ C Context }

func (DanglingImagesPass) Name() string { return "dangling-images" }
func (p DanglingImagesPass) Run(ctx context.Context) error {
	pruned := p.C.Docker.Run(ctx, p.C.Docker.Argv.ImagePruneDangling())
	if !pruned.OK() {
		p.C.Log.Warn(fmt.Sprintf("%s could not prune dangling images: %s", identity.LogName, pruned.Detail()))
	}
	return nil
}

// HostCleanupPass is the host cleanup's scheduled subset (qits-4261): the
// build-cache prune at the default keep-storage on every target, and on NODE
// the anonymous unused volumes older than an hour. It never runs the image
// cleanup: tagged images go only on demand, with the caller's pins.
// Java: HostCleanupPass.
type HostCleanupPass struct {
	Cleanup *HostCleanup
	Log     *slog.Logger
}

func (HostCleanupPass) Name() string { return "host-cleanup" }
func (p HostCleanupPass) Run(ctx context.Context) error {
	p.log("build-cache prune", p.Cleanup.BuildCache(ctx, false, DefaultKeepStorage, DefaultKeepStorage))
	if p.Cleanup.ScopeNow() == ScopeNode {
		p.log("anonymous volume prune", p.Cleanup.Volumes(ctx, false, DefaultVolumeMinAge))
	}
	return nil
}

func (p HostCleanupPass) log(what string, r Report) {
	if !r.OK() {
		p.Log.Warn(fmt.Sprintf("system-runner's scheduled %s failed: %s", what, r.Failure))
		return
	}
	p.Log.Info(fmt.Sprintf("system-runner's scheduled %s: %s", what, r.Summary()))
	p.Log.Debug(fmt.Sprintf("system-runner's scheduled %s report: %s", what, r.Encode()))
}

// --- the schedule (Java: the toolkit's Housekeeping) --------------------------------------------

// DefaultInterval is a pass every 6 h: often enough that a busy node never
// gathers more than a few hours of dangling layers, rarely enough that a quiet
// one is not woken for nothing.
const DefaultInterval = 6 * time.Hour

// Schedule runs the passes once on Start and then every Interval after the
// last one ended, on its own goroutine: never a lane's, so a pass that takes
// minutes delays no lease. Stopping never interrupts a pass: the docker call in
// flight finishes under its deadline, the pass then starts no next step.
type Schedule struct {
	passes   []runner.HousekeepingPass
	interval time.Duration
	log      *slog.Logger

	startOnce, stopOnce sync.Once
	started             atomic.Bool
	stop, done          chan struct{}
}

// NewSchedule runs passes, in order, every interval.
func NewSchedule(passes []runner.HousekeepingPass, interval time.Duration, log *slog.Logger) *Schedule {
	if interval <= 0 {
		interval = DefaultInterval
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Schedule{passes: append([]runner.HousekeepingPass(nil), passes...), interval: interval, log: log,
		stop: make(chan struct{}), done: make(chan struct{})}
}

// Passes is the passes, in the order they run.
func (s *Schedule) Passes() []runner.HousekeepingPass {
	return append([]runner.HousekeepingPass(nil), s.passes...)
}

// Start begins: a pass now, then one every interval. Once per process; a later
// call, or one after Stop, changes nothing. It returns at once.
func (s *Schedule) Start(ctx context.Context) {
	s.startOnce.Do(func() {
		s.started.Store(true)
		if s.stopped() {
			close(s.done)
			return
		}
		go func() {
			defer close(s.done)
			for {
				s.Pass(ctx)
				t := time.NewTimer(s.interval)
				select {
				case <-t.C:
				case <-s.stop:
					t.Stop()
					return
				case <-ctx.Done():
					t.Stop()
					return
				}
			}
		}()
	})
}

// Pass is one pass. A failed or panicking pass is logged and the next one runs.
func (s *Schedule) Pass(ctx context.Context) {
	for _, p := range s.passes {
		if s.stopped() || ctx.Err() != nil {
			return
		}
		s.one(ctx, p)
	}
}

func (s *Schedule) one(ctx context.Context, p runner.HousekeepingPass) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Warn(fmt.Sprintf("%s's %s housekeeping failed: %v", identity.LogName, p.Name(), r))
		}
	}()
	if err := p.Run(ctx); err != nil {
		s.log.Warn(fmt.Sprintf("%s's %s housekeeping failed: %s", identity.LogName, p.Name(), err))
	}
}

func (s *Schedule) stopped() bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

// Stop starts no further pass or step; the docker call in flight finishes under its deadline.
func (s *Schedule) Stop() { s.stopOnce.Do(func() { close(s.stop) }) }

// Wait waits up to d for the schedule's goroutine to end after Stop; true when it is done.
func (s *Schedule) Wait(d time.Duration) bool {
	if !s.started.Load() {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-s.done:
		return true
	case <-t.C:
		return false
	}
}

// Package pulls is the node's image pulls (ImagePulls), whether a speculative
// pull still fits on the disk (PullRoom, qits-4266) and the housekeeping pass
// that removes platform images the node no longer needs (LeaseImagesPass).
//
// The pulls run off every lease's convergence (qits-1543): a convergence only
// asks (Status), the pull runs on a goroutine of its own and, when it
// settles, Settled is called so the domain converges again (env.Kick).
//
//   - One pull per image reference at a time: every lease of one image shares it.
//   - At most Threads (2) lease pulls run at once; more wait for a slot.
//   - Warm pulls (estate.warmImages, qits-1692) run one at a time on their own,
//     the rest queued here, so a lease's pull never waits behind one. A lease
//     needing an image being warmed shares that pull; one whose warm pull is
//     still queued takes it out of the queue and pulls it at once.
//   - A failed pull is kept until a convergence reported it and its pause
//     (qits-3604: 30 s doubling to 5 min) is over (RetryReported).
//   - A pull that succeeded answers READY once.
//
// The Java guards all of this with the object's monitor; here one mutex,
// held only for the bookkeeping and never across a pull or a hook, so one
// lease's pull never holds another lease's convergence.
package pulls

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"
)

// FirstPullRetry is the pause after an image's first failed pull in a row.
const FirstPullRetry = 30 * time.Second

// MaxPullRetry is the longest pause after a failed pull.
const MaxPullRetry = 5 * time.Minute

// Threads is how many lease pulls run at once. Java: SystemRunnerDomain.PULL_THREADS.
const Threads = 2

// ProgressEvery is how often the running pulls are logged. Java: PULL_PROGRESS_EVERY.
const ProgressEvery = time.Minute

// Phase is where one image's pull stands.
type Phase int

const (
	// Ready is pulled: the convergence may go on.
	Ready Phase = iota
	// Pulling is a pull running: the lease is STARTING with Detail.
	Pulling
	// Failed is the last pull failed: Detail is docker's words.
	Failed
)

// Status is one image's pull for a convergence.
type Status struct {
	Phase  Phase
	Detail string
}

// ReadyStatus is Ready with no detail.
var ReadyStatus = Status{Phase: Ready}

// PullingStatus is "pulling <image> since <instant>": no elapsed time, so it never changes.
func PullingStatus(image string, since time.Time) Status {
	return Status{Phase: Pulling, Detail: "pulling " + image + " since " + Instant(since)}
}

// FailedStatus is Failed with detail.
func FailedStatus(detail string) Status { return Status{Phase: Failed, Detail: detail} }

// IsFailed reports Failed.
func (s Status) IsFailed() bool { return s.Phase == Failed }

// IsPulling reports Pulling.
func (s Status) IsPulling() bool { return s.Phase == Pulling }

// Instant is t as Java's Instant.truncatedTo(SECONDS).toString spells it.
func Instant(t time.Time) string { return t.UTC().Truncate(time.Second).Format(time.RFC3339) }

// Pull is one pull of an image: "" on success, else docker's words. It must
// return when ctx ends.
type Pull func(ctx context.Context) (failure string)

type failure struct {
	detail   string
	warm     bool
	session  int64
	retryAt  time.Time
	reported bool
}

func (f *failure) paused(now time.Time) bool { return now.Before(f.retryAt) }

// Config is what New needs.
type Config struct {
	// Settled is called after every pull a lease waits on (never a warm one's),
	// on the pull's goroutine, once its outcome is kept. It must not block.
	Settled func(image string)
	// Now is the clock a pull's start and a failure's pause are read from.
	Now func() time.Time
	// FirstRetry and MaxRetry are the pause after a failed pull; zero values
	// are FirstPullRetry and MaxPullRetry unless NoPause.
	FirstRetry, MaxRetry time.Duration
	// NoPause makes both pauses zero (a suite's).
	NoPause bool
	// Threads bounds the lease pulls; 0 is Threads.
	Threads int
	Log     *slog.Logger
}

// Pulls is the node's image pulls. Safe for concurrent use.
type Pulls struct {
	settled    func(image string)
	now        func() time.Time
	firstRetry time.Duration
	maxRetry   time.Duration
	log        *slog.Logger
	slots      chan struct{}
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup

	hookMu sync.Mutex
	hook   func(image string)

	mu         sync.Mutex
	closed     bool
	running    map[string]bool
	since      map[string]time.Time
	warmOnly   map[string]bool
	pulled     map[string]bool
	failed     map[string]*failure
	attempts   map[string]int
	session    int64
	warmFlight string
	warmQueue  []queued
	warmQueued map[string]bool
}

type queued struct {
	image string
	pull  Pull
}

// New is the node's pulls.
func New(c Config) *Pulls {
	p := &Pulls{settled: c.Settled, now: c.Now, firstRetry: c.FirstRetry, maxRetry: c.MaxRetry, log: c.Log,
		running: map[string]bool{}, since: map[string]time.Time{}, warmOnly: map[string]bool{},
		pulled: map[string]bool{}, failed: map[string]*failure{}, attempts: map[string]int{},
		warmQueued: map[string]bool{}}
	if p.now == nil {
		p.now = time.Now
	}
	if p.log == nil {
		p.log = slog.New(slog.DiscardHandler)
	}
	if c.NoPause {
		p.firstRetry, p.maxRetry = 0, 0
	} else {
		if p.firstRetry <= 0 {
			p.firstRetry = FirstPullRetry
		}
		if p.maxRetry <= 0 {
			p.maxRetry = MaxPullRetry
		}
	}
	threads := c.Threads
	if threads <= 0 {
		threads = Threads
	}
	p.slots = make(chan struct{}, threads)
	p.ctx, p.cancel = context.WithCancel(context.Background())
	return p
}

// AfterEveryPull runs hook with the image after every pull that succeeded, a
// warm one's included, on the pull's goroutine and before Settled (qits-4266).
// A hook that panics is logged and changes nothing.
func (p *Pulls) AfterEveryPull(hook func(image string)) {
	p.hookMu.Lock()
	p.hook = hook
	p.hookMu.Unlock()
}

// Close stops every pull (their ctx ends) and starts no more; it waits for them.
func (p *Pulls) Close() {
	p.mu.Lock()
	p.closed = true
	p.warmQueue = nil
	p.warmQueued = map[string]bool{}
	p.mu.Unlock()
	p.cancel()
	p.wg.Wait()
}

func (p *Pulls) pause(attempt int) time.Duration {
	d := p.firstRetry
	for i := 1; i < attempt && d < p.maxRetry; i++ {
		d *= 2
	}
	if d > p.maxRetry {
		d = p.maxRetry
	}
	return d
}

// Status is where image's pull stands for a convergence that needs it,
// started now when none runs and none failed. Never waits on the pull.
func (p *Pulls) Status(image string, pull Pull) Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.warmOnly, image)
	f := p.failed[image]
	if f != nil && f.warm && !f.paused(p.now()) {
		delete(p.failed, image)
		f = nil
	}
	if f != nil {
		f.reported = true
		return FailedStatus(f.detail)
	}
	if p.pulled[image] {
		delete(p.pulled, image)
		return ReadyStatus
	}
	if !p.start(image, pull) {
		return FailedStatus(stopping)
	}
	since, ok := p.since[image]
	if !ok {
		since = p.now()
	}
	return PullingStatus(image, since)
}

// PullingSince is when the running pull of image started; false when none runs.
func (p *Pulls) PullingSince(image string) (time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.since[image]
	return t, ok
}

// StillPulling is "system-runner still pulls [warm image ]<image> (83.4s)" for
// every running pull, by image.
func (p *Pulls) StillPulling(now time.Time) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	images := make([]string, 0, len(p.since))
	for i := range p.since {
		images = append(images, i)
	}
	sort.Strings(images)
	lines := []string{}
	for _, i := range images {
		warm := ""
		if p.warmOnly[i] {
			warm = "warm image "
		}
		lines = append(lines, "system-runner still pulls "+warm+i+" ("+Took(now.Sub(p.since[i]))+")")
	}
	return lines
}

// LogProgress logs StillPulling now; the domain calls it every ProgressEvery.
func (p *Pulls) LogProgress() {
	for _, l := range p.StillPulling(p.now()) {
		p.log.Info(l)
	}
}

// Prefetch starts pulling image ahead of any lease (the pre-pull at the Ack),
// when no pull of it runs and none failed unreported or within its pause.
func (p *Pulls) Prefetch(image string, pull Pull) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failed[image] != nil || p.pulled[image] {
		return
	}
	p.start(image, pull)
}

// Warm starts pulling image so it is here before any lease needs it, one warm
// pull at a time. Nothing when a pull of it runs or one settled since the last estate.
func (p *Pulls) Warm(image string, pull Pull) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running[image] || p.failed[image] != nil || p.pulled[image] || p.warmQueued[image] {
		return
	}
	if p.warmFlight != "" {
		p.warmQueue = append(p.warmQueue, queued{image, pull})
		p.warmQueued[image] = true
		return
	}
	p.startWarm(image, pull)
}

// startWarm, under mu.
func (p *Pulls) startWarm(image string, pull Pull) {
	if p.closed {
		p.warmQueue = nil
		p.warmQueued = map[string]bool{}
		return
	}
	p.running[image] = true
	p.since[image] = p.now()
	p.warmOnly[image] = true
	p.warmFlight = image
	p.wg.Add(1)
	go p.pull(image, pull, false)
	p.log.Info(fmt.Sprintf("system-runner warms %s off the convergence", image))
}

// NewSession is a new connection, before any of its frames.
func (p *Pulls) NewSession() {
	p.mu.Lock()
	p.session++
	p.mu.Unlock()
}

// RetryWarm is a new connection's Ack: a warm pull that failed on an earlier
// connection is tried again when named again, once its pause is over.
func (p *Pulls) RetryWarm() {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	for i, f := range p.failed {
		if f.warm && f.session < p.session && !f.paused(now) {
			delete(p.failed, i)
		}
	}
}

// RetryReported is a new estate: every failed pull a convergence reported,
// and every failed warm pull, is forgotten once its pause is over; and the
// READY answers are dropped.
func (p *Pulls) RetryReported() {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	for i, f := range p.failed {
		if (f.reported || f.warm) && !f.paused(now) {
			delete(p.failed, i)
		}
	}
	p.pulled = map[string]bool{}
}

// start, under mu: image's lease pull, or the one already running.
func (p *Pulls) start(image string, pull Pull) bool {
	if p.warmQueued[image] {
		delete(p.warmQueued, image)
		for i, q := range p.warmQueue {
			if q.image == image {
				p.warmQueue = append(p.warmQueue[:i:i], p.warmQueue[i+1:]...)
				break
			}
		}
	}
	if p.running[image] {
		return true
	}
	if p.closed {
		return false
	}
	p.running[image] = true
	p.since[image] = p.now()
	p.wg.Add(1)
	go p.pull(image, pull, true)
	p.log.Info(fmt.Sprintf("system-runner pulls %s off the convergence", image))
	return true
}

func (p *Pulls) pull(image string, pull Pull, lease bool) {
	defer p.wg.Done()
	if lease {
		select {
		case p.slots <- struct{}{}:
			defer func() { <-p.slots }()
		case <-p.ctx.Done():
		}
	}
	started := time.Now()
	outcome := ""
	if p.ctx.Err() != nil {
		outcome = stopping
	} else {
		outcome = p.call(pull)
	}
	took := Took(time.Since(started))
	var retryAt time.Time
	p.mu.Lock()
	delete(p.running, image)
	delete(p.since, image)
	warm := p.warmOnly[image]
	delete(p.warmOnly, image)
	if outcome != "" {
		p.attempts[image]++
		retryAt = p.now().Add(p.pause(p.attempts[image]))
		p.failed[image] = &failure{detail: outcome + " (next pull after " + Instant(retryAt) + ")",
			warm: warm, session: p.session, retryAt: retryAt}
	} else {
		delete(p.attempts, image)
		p.pulled[image] = true
	}
	if image == p.warmFlight {
		p.warmFlight = ""
		if len(p.warmQueue) > 0 {
			next := p.warmQueue[0]
			p.warmQueue = p.warmQueue[1:]
			delete(p.warmQueued, next.image)
			p.startWarm(next.image, next.pull)
		}
	}
	p.mu.Unlock()
	warmWords := ""
	if warm {
		warmWords = "warm image "
	}
	if outcome != "" {
		p.log.Warn(fmt.Sprintf("system-runner could not pull %s%s: %s; next pull after %s", warmWords, image, outcome, Instant(retryAt)))
	} else {
		p.log.Info(fmt.Sprintf("system-runner pulled %s%s in %s", warmWords, image, took))
		p.runHook(image)
	}
	if warm || p.settled == nil {
		return
	}
	func() {
		defer func() {
			if r := recover(); r != nil {
				p.log.Warn(fmt.Sprintf("system-runner could not converge again after pulling %s: %v", image, r))
			}
		}()
		p.settled(image)
	}()
}

func (p *Pulls) call(pull Pull) (outcome string) {
	defer func() {
		if r := recover(); r != nil {
			outcome = fmt.Sprint(r)
		}
	}()
	return pull(p.ctx)
}

func (p *Pulls) runHook(image string) {
	p.hookMu.Lock()
	hook := p.hook
	p.hookMu.Unlock()
	if hook == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			p.log.Warn(fmt.Sprintf("system-runner could not act on the pull of %s: %v", image, r))
		}
	}()
	hook(image)
}

// Took is how long a pull took: "83.4s".
func Took(d time.Duration) string {
	tenths := max(int64(0), int64(d)) / int64(100*time.Millisecond)
	return fmt.Sprintf("%d.%ds", tenths/10, tenths%10)
}

const stopping = "the runner is stopping: nothing more is pulled"

// Package housekeeping is the node's periodic cleanup, the host cleanups and
// the server's docker operations on the target.
//
// Java classes this area ports: Housekeeping, HousekeepingPass (the interface
// is runner.HousekeepingPass), HostCleanup, HostCleanupPass,
// HostCleanupSettings (parsing already in internal/settings), HostUsage,
// DockerOperations, RunnerImagesPass, DanglingImagesPass, OwnResources, and the
// estate's purges (SystemRunnerDomain.purge).
package housekeeping

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// Housekeeping is the area's interface. Docker is called concurrently, one
// goroutine per request; Purge on its own lane after the estate's leases are
// converged; the rest on the node lane, quickly.
type Housekeeping interface {
	// Start runs the passes after the first Ack, then on their interval:
	// RunnerImagesPass, DanglingImagesPass, the passes given at construction
	// (LeaseImagesPass), HostCleanupPass.
	Start(ctx context.Context)
	// Stop ends the passes; a pass in flight finishes.
	Stop()
	// Docker answers a docker frame (DockerOperations), exactly one result.
	Docker(ctx context.Context, request protocol.Docker) protocol.DockerResult
	// HostCleanup is the estate's hostCleanup (OWN or NODE; nil is none yet).
	HostCleanup(ctx context.Context, mode *string)
	// Reconcile removes the runner's own labelled objects of leases no longer
	// listed (OwnResources.reconcile).
	Reconcile(ctx context.Context, listed []runner.LeaseID) error
	// Purge removes the estate's purges (work volumes), never one the estate
	// still holds.
	Purge(ctx context.Context, e protocol.Estate) error
	// Usage is the node's live use (HostUsage), sent every 5 s; nil sends nothing.
	Usage(ctx context.Context) *protocol.Usage
}

// Options are the area's seams beyond the environment. Every field may be left
// zero: the area then decides from what it sees itself, never destructively.
type Options struct {
	// WorkVolumes is the leases area's (purges); nil purges nothing.
	WorkVolumes WorkVolumes
	// ProtectedImages adds image references the host image cleanup keeps
	// PROTECTED beyond what this area knows (the estate's images, the builder's,
	// its own): the node mirror's and the probe image, from the Ack.
	ProtectedImages func() []string
	// CleanBuilder deletes from the runner's own builder what no pin and no
	// build needs (qits-5447), and answers the bytes, a summary, or why it
	// failed; nil leaves the builder's store alone.
	CleanBuilder func(ctx context.Context, dryRun bool, pins []string) (reclaimed int64, detail, failure string)
	// BuildRunning is whether an image build lease runs on the node now
	// (qits-4367, BUSY); nil reads the newest estate this area saw (see
	// ImageBuildRunning).
	BuildRunning func() bool
	// Self is this process's container id; nil is DetectSelf.
	Self *string
	// Interval is the passes' period; 0 is DefaultInterval.
	Interval time.Duration
	// Sleep and Mono replace the removal pause's wait and LIST_CONTAINERS' clock (tests).
	Sleep func(ctx context.Context, d time.Duration) error
	Mono  func() time.Time
}

// Area is the housekeeping area.
type Area struct {
	env      runner.Env
	log      *slog.Logger
	scope    atomic.Value // Scope
	estate   atomic.Pointer[protocol.Estate]
	stopped  atomic.Bool
	opts     Options
	cleanup  *HostCleanup
	ops      *DockerOperations
	usage    *HostUsage
	images   *RunnerImages
	own      *OwnResources
	purger   *Purger
	left     *leftovers
	schedule *Schedule
}

var _ Housekeeping = (*Area)(nil)

// New is the area for env; passes are the other areas' housekeeping passes
// (Leases.Passes), run after the runner images and dangling images passes and
// before the host cleanup's.
func New(env runner.Env, passes []runner.HousekeepingPass, o Options) *Area {
	log := env.Logger(area)
	a := &Area{env: env, log: log, opts: o}
	a.scope.Store(ScopeOwn)
	id := env.Settings.RunnerID
	d := env.Docker
	self := ""
	if o.Self != nil {
		self = *o.Self
	} else {
		self = DetectSelf()
	}
	a.images = NewRunnerImages(d, self, log)
	a.cleanup = &HostCleanup{
		TargetID: id, Docker: d,
		Scope:        a.scopeNow,
		Protected:    a.protectedImages,
		OwnBuilder:   a.runningBuilder,
		CleanBuilder: o.CleanBuilder,
		Now:          env.Clock,
		BuildRunning: a.buildRunning,
		Sleep:        o.Sleep,
		settings:     env.Runner.HostCleanup,
	}
	if a.cleanup.settings == (settings.HostCleanup{}) {
		a.cleanup.settings = settings.DefaultHostCleanup
	}
	a.ops = NewDockerOperations(id, d, a.cleanup, log)
	a.ops.now = env.Clock
	if o.Mono != nil {
		a.ops.mono = o.Mono
	}
	stat := ""
	if env.Runner.Cgroup.Vmstat != "" {
		stat = filepath.Join(filepath.Dir(env.Runner.Cgroup.Vmstat), "stat")
	}
	meminfo := ""
	if env.Runner.Cgroup.Vmstat != "" {
		meminfo = env.Runner.Cgroup.Meminfo()
	}
	a.usage = NewHostUsage(stat, meminfo, env.Runner.Cgroup.CPUOnline, env.Settings.StateDir, nil)
	a.own = NewOwnResources(id, d, log)
	a.purger = &Purger{runnerID: id, docker: d, volumes: o.WorkVolumes, log: log}
	a.left = newLeftovers(a.own, d, log, env.Clock, env.Kick, a.stopped.Load)
	c := Context{RunnerID: id, Docker: d, Own: a.own, Deadline: d.Deadline, StateDir: env.Settings.StateDir,
		Now: env.Clock, Log: log}
	all := []runner.HousekeepingPass{RunnerImagesPass{Images: a.images}, DanglingImagesPass{C: c}}
	all = append(all, passes...)
	all = append(all, HostCleanupPass{Cleanup: a.cleanup, Log: log})
	a.schedule = NewSchedule(all, o.Interval, log)
	return a
}

// Images is the runner-images sweep, for the self-update's predecessor image removal.
func (a *Area) Images() *RunnerImages { return a.images }

// Start runs the passes after the first Ack, then every interval, on the area's own goroutine.
func (a *Area) Start(ctx context.Context) {
	if a.stopped.Load() {
		return
	}
	a.schedule.Start(ctx)
}

// Stop ends the passes and the leftover sweeps; a docker call in flight finishes under its deadline.
func (a *Area) Stop() {
	a.stopped.Store(true)
	a.schedule.Stop()
}

// Docker answers a docker frame; called on the frame's own lane.
func (a *Area) Docker(ctx context.Context, request protocol.Docker) protocol.DockerResult {
	return a.ops.Answer(ctx, request)
}

// HostCleanup takes the estate's hostCleanup: NODE or, for anything else, OWN. No docker.
func (a *Area) HostCleanup(_ context.Context, mode *string) { a.scope.Store(ScopeOf(mode)) }

func (a *Area) scopeNow() Scope { return a.scope.Load().(Scope) }

// Reconcile hands the sweep of leftovers to the area's own goroutine and
// returns at once: unlisted leases' containers go through their own lanes
// (Env.Kick), containers of no lease once they were there for StrayAfter.
func (a *Area) Reconcile(ctx context.Context, listed []runner.LeaseID) error {
	if a.stopped.Load() {
		return nil
	}
	a.left.request(ctx, listed)
	return nil
}

// Purge removes the estate's purges; it runs on the purge lane.
func (a *Area) Purge(ctx context.Context, e protocol.Estate) error {
	a.estate.Store(&e)
	return a.purger.Purge(ctx, e)
}

// Usage is one HostUsage sample: files only, never docker.
func (a *Area) Usage(context.Context) *protocol.Usage {
	u := a.usage.Sample()
	return &u
}

// buildRunning is Options.BuildRunning, else the newest estate this area saw.
func (a *Area) buildRunning() bool {
	if a.opts.BuildRunning != nil {
		return a.opts.BuildRunning()
	}
	return ImageBuildRunning(a.estate.Load(), nil)
}

// ImageBuildRunning is whether an image build lease runs on the node (qits-4367):
// an IMAGE_BUILD entry of e desired RUNNING that seen does not report done
// (exited, failed or ended). A lease not yet in an inventory counts as running.
// Java: SystemRunnerDomain.imageBuildRunning.
func ImageBuildRunning(e *protocol.Estate, seen *protocol.Inventory) bool {
	if e == nil {
		return false
	}
	states := map[string]protocol.LeaseState{}
	if seen != nil {
		for _, r := range seen.Leases {
			states[r.LeaseID] = r.State
		}
	}
	for _, entry := range e.Leases {
		if entry.SlotType != protocol.SlotImageBuild || entry.Desired != protocol.DesiredRunning {
			continue
		}
		state, known := states[entry.LeaseID]
		if !known || state == protocol.LeaseStarting || state == protocol.LeaseRunning {
			return true
		}
	}
	return false
}

// protectedImages is what the host image cleanup keeps PROTECTED: the newest
// estate's spec and warm images, the builder's image, this runner's own image
// and whatever Options adds.
func (a *Area) protectedImages(ctx context.Context) []string {
	var out []string
	if e := a.estate.Load(); e != nil {
		for _, entry := range e.Leases {
			if entry.Spec != nil && entry.Spec.Image != "" {
				out = append(out, entry.Spec.Image)
			}
		}
		for _, w := range e.WarmImages {
			if strings.TrimSpace(w) != "" {
				out = append(out, strings.TrimSpace(w))
			}
		}
	}
	if img := a.env.Runner.Buildkit.Image; img != "" {
		out = append(out, img)
	}
	if own, ok := a.images.OwnImageID(ctx); ok {
		out = append(out, own)
	}
	if a.opts.ProtectedImages != nil {
		out = append(out, a.opts.ProtectedImages()...)
	}
	return out
}

// runningBuilder is the runner's own buildkitd while it runs: a listing of
// running containers by the builder's stamp label, the name accepted only when
// it is exactly the one the build plane derives.
func (a *Area) runningBuilder(ctx context.Context) (string, bool) {
	d := a.env.Docker
	argv, err := d.Argv.PsFiltered(false, []string{docker.LabelPresent(identity.DriverNamespace() + "buildkitd")}, "{{.Names}}")
	if err != nil {
		return "", false
	}
	listed := d.Run(ctx, argv)
	if !listed.OK() {
		return "", false
	}
	builder := identity.MustNodeName(a.env.Settings.RunnerID, "buildkitd")
	for _, name := range lines(listed.Stdout) {
		if name == builder {
			return builder, true
		}
	}
	return "", false
}

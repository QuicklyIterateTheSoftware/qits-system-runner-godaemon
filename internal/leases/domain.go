package leases

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/buildplane"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/containers"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/execs"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/pulls"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/statefile"
)

// ShrinkRetryEvery is how often every held shrink is tried again, the Java look's tick.
const ShrinkRetryEvery = 15 * time.Second

// Domain is the leases area: the lease-related half of the Java
// SystemRunnerDomain over LeaseLauncher, LeaseExecs, ImagePulls, PullRoom,
// LeaseImagesPass, ReleaseWork, TargetVolumes and LeaseContainers.
//
// Its shared state (the latest Ack and estate, the image digests, the warned
// sets) is kept under one short mutex, never across a docker call: the
// dispatcher's lanes give each lease its own order, and nothing here orders
// one lease behind another.
type Domain struct {
	env         runner.Env
	log         *slog.Logger
	targetID    string
	names       names.Names
	volumes     *volumes.Volumes
	containers  *containers.Containers
	network     *Network
	releaseWork *volumes.ReleaseWork
	pulls       *pulls.Pulls
	room        *pulls.Room
	images      *pulls.ImagesPass
	execs       *execs.Execs
	launcher    *Launcher
	deps        Deps
	own         *ownImage

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	closed atomic.Bool
	nodeQ  atomic.Bool

	// the background work, single-flight: one running, at most one waiting (the newest)
	bgMu      sync.Mutex
	bgRunning bool
	bgNext    func(ctx context.Context)

	mu           sync.Mutex
	ack          protocol.Ack
	acked        bool
	estate       *protocol.Estate
	unnameable   map[string]bool
	digests      map[string]*string
	undigested   map[string]time.Time
	askedLast    []string
	staleWarned  map[string]bool
	offWarned    map[string]bool
	ciCachesGone bool
	quick        map[string]bool
}

var _ Leases = (*Domain)(nil)

// Seams is a suite's: what production derives itself.
type Seams struct {
	// Room decides whether a speculative pull fits on the disk; nil is the disk under the state directory.
	Room *pulls.Room
	// Pulls configures the pulls (Settled and Log are always the domain's).
	Pulls pulls.Config
	// Execs adjusts the execs' deps before they are made.
	Execs func(*execs.Deps)
	// UserNamespaces is the image builders' profile; nil is the one under the state directory.
	UserNamespaces *slots.UserNamespaceProfile
	// NoTicker leaves the shrink retry ticker off.
	NoTicker bool
}

// New is the leases area over env, with the other areas' ports in deps.
func New(env runner.Env, deps Deps) (*Domain, error) { return NewWith(env, deps, Seams{}) }

// NewWith is New with a suite's seams.
func NewWith(env runner.Env, deps Deps, seams Seams) (*Domain, error) {
	targetID := env.Settings.RunnerID
	log := env.Logger(area)
	network, err := NewNetwork(targetID, env.Docker)
	if err != nil {
		return nil, err
	}
	d := &Domain{env: env, log: log, targetID: targetID, names: names.New(targetID), deps: deps, network: network,
		unnameable: map[string]bool{}, digests: map[string]*string{}, undigested: map[string]time.Time{},
		staleWarned: map[string]bool{}, offWarned: map[string]bool{}, quick: map[string]bool{}}
	d.ctx, d.cancel = context.WithCancel(context.Background())
	d.own = &ownImage{docker: env.Docker, self: selfContainer}
	d.volumes = volumes.New(targetID, env.Runner.Volumes)
	d.containers = containers.New(targetID, env.Docker, log)
	d.releaseWork = volumes.NewReleaseWork(env.Docker, d.volumes, d.knownOwnImage, log)
	cfg := seams.Pulls
	cfg.Settled = func(string) { d.env.Kick() }
	cfg.Log = log
	if cfg.Now == nil {
		cfg.Now = env.Clock
	}
	d.pulls = pulls.New(cfg)
	d.room = seams.Room
	if d.room == nil {
		d.room = pulls.RoomOf(env.Docker, env.Settings.StateDir, env.Runner.PullReserve, log)
	}
	d.images = pulls.NewImagesPass(d.imageScope, env.Docker, log)
	d.pulls.AfterEveryPull(d.afterPull)
	userns := seams.UserNamespaces
	if userns == nil {
		userns = slots.NewUserNamespaceProfile(env.Settings.StateDir)
	}
	ed := execs.Deps{Docker: env.Docker, Names: d.names, Containers: d.containers, Entry: d.entryOf,
		Bound: d.holdsReleaseWork, NodeArtifacts: d.artifacts, Policy: policyOf, MirrorWaits: d.mirrorWaits,
		BuilderRegistries: d.builderRegistries, Exited: d.exited, Log: log, Now: env.Clock}
	if k := d.sharedBuilds(); k != nil {
		k.UseRequests(func(request string) (open, known bool) { return d.holdsWorkKey(request), d.latest() != nil })
		ed.Shared = k
	}
	if seams.Execs != nil {
		seams.Execs(&ed)
	}
	d.execs = execs.New(ed)
	d.launcher = &Launcher{targetID: targetID, docker: env.Docker, names: d.names, volumes: d.volumes,
		containers: d.containers, pulls: d.pulls, network: network, releaseWork: d.releaseWork, userns: userns,
		sessions: newProjectSessions(env.Docker, d.names, d.volumes, volumes.NewHelpers(targetID, env.Docker, log),
			d.containers.Deadline),
		deps: deps, shrink: d.execs, probeImage: d.probeImage, now: env.Clock, log: log, quick: d.quickRetry,
		awaitingMirror: map[string]bool{}, applied: map[string]appliedMemory{}, held: map[string]heldShrink{},
		retry: map[string]bool{}, silentSince: map[string]time.Time{}, unstarted: map[string][]string{},
		found: map[string]foundContainer{}, replacing: map[string]string{}, kept: map[string]keptPreparer{},
		waitsSince: map[string]time.Time{}}
	d.launcher.heldKey = d.holdsWorkKey
	d.launcher.turns = NewTurns(Makings, func(ids ...string) {
		if d.env.Kick != nil && !d.closed.Load() {
			kicks := make([]runner.LeaseID, len(ids))
			for i, id := range ids {
				kicks[i] = runner.LeaseID(id)
			}
			d.env.Kick(kicks...)
		}
	}, env.Clock)
	if env.Settings.StateDir != "" {
		d.launcher.marks = statefile.In(env.Settings.StateDir, ReplacingFile)
		d.launcher.loadReplacing()
	}
	if !seams.NoTicker {
		d.wg.Add(1)
		go d.tick()
	}
	return d, nil
}

// Launcher is the lease launcher, for a suite.
func (d *Domain) Launcher() *Launcher { return d.launcher }

// ReleaseWork is the target's release work, which the estate's purge of a
// request volume goes through (housekeeping: Purge).
func (d *Domain) ReleaseWork() *volumes.ReleaseWork { return d.releaseWork }

// Volumes is the target's volume names (housekeeping: which volumes a purge may remove).
func (d *Domain) Volumes() *volumes.Volumes { return d.volumes }

// Watches reports whether pid is an exec watcher's docker exec, which the
// slow-call log skips (wiring.ExecWatchers).
func (d *Domain) Watches(pid int) bool { return d.execs.Watches(pid) }

func policyOf(entry protocol.LeaseEntry) (names.NodeArtifacts, bool) {
	p := slots.For(entry)
	if p == nil {
		return names.ArtifactsSpec, false
	}
	return p.NodeArtifacts, p.ImageBuilder(entry.Spec)
}

func (d *Domain) artifacts(kind names.NodeArtifacts) map[string]string {
	if d.deps.Mirror == nil {
		return nil
	}
	return d.deps.Mirror.Artifacts(kind)
}

func (d *Domain) mirrorWaits() *string {
	if d.deps.Mirror == nil {
		return nil
	}
	if why := d.deps.Mirror.ReleaseWaits(); why != "" {
		return &why
	}
	return nil
}

// sharedBuilds is the release requests' image builds on the node's builder (qits-5447); nil: none.
func (d *Domain) sharedBuilds() *buildplane.Keeper {
	if p, ok := d.deps.BuildPlane.(interface{ SharedBuilds() *buildplane.Keeper }); ok {
		return p.SharedBuilds()
	}
	return nil
}

// CleanBuilder deletes from the node's builder what no pin and no build needs
// (housekeeping: GC_BUILD_CACHE). pins replace the ones it has, unless empty.
func (d *Domain) CleanBuilder(ctx context.Context, dryRun bool, pins []string) (reclaimed int64, detail, failure string) {
	k := d.sharedBuilds()
	if k == nil {
		return 0, "", "this runner has no builder"
	}
	k.Pin(pins)
	c := k.Clean(ctx, dryRun)
	if c.Err != "" {
		return 0, "", c.Err
	}
	if !dryRun {
		reclaimed = c.Bytes
	}
	return reclaimed, c.String(), ""
}

func (d *Domain) builderRegistries() string {
	if d.deps.BuildPlane == nil {
		return ""
	}
	return d.deps.BuildPlane.RegistryToml()
}

func (d *Domain) probeImage() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return deref(d.ack.ProbeImage)
}

func (d *Domain) ownImage(ctx context.Context) string {
	if d.deps.OwnImage != nil {
		return d.deps.OwnImage(ctx)
	}
	return d.own.get(ctx)
}

// knownOwnImage is the runner's own image as last read: the release work's
// keeper runs it, and it is read again at every Ack and look while unknown.
func (d *Domain) knownOwnImage() string {
	if d.deps.OwnImage != nil {
		return d.deps.OwnImage(d.ctx)
	}
	return d.own.known()
}

func (d *Domain) latest() *protocol.Estate {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.estate
}

// entryOf is the latest estate's entry for leaseID.
func (d *Domain) entryOf(leaseID string) (protocol.LeaseEntry, bool) {
	if e := d.latest(); e != nil {
		for _, entry := range e.Leases {
			if entry.LeaseID == leaseID {
				return entry, true
			}
		}
	}
	return protocol.LeaseEntry{}, false
}

// holdsReleaseWork reports whether the latest estate holds workKey's volume
// on this target, bound into the release work volume, purges none of it, and
// its directory is made (qits-3601): a preparer command works only there.
func (d *Domain) holdsReleaseWork(workKey string) bool {
	e := d.latest()
	if e == nil || !d.releaseWork.Active() || !slices.Contains(e.WorkVolumes, workKey) || !d.releaseWork.Made(workKey) {
		return false
	}
	volume, err := d.volumes.Work(workKey)
	return err == nil && !slices.Contains(e.Purges, volume)
}

// holdsWorkKey reports whether the latest estate holds key's work volume and purges none of it.
func (d *Domain) holdsWorkKey(key string) bool {
	e := d.latest()
	if e == nil || !slices.Contains(e.WorkVolumes, key) {
		return false
	}
	volume, err := d.volumes.Work(key)
	return err == nil && !slices.Contains(e.Purges, volume)
}

// Running is the running lease containers, each to be counted as held. Java: holdRunning.
func (d *Domain) Running(ctx context.Context) ([]runner.LeaseID, error) {
	seen, err := d.containers.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []runner.LeaseID
	for _, s := range seen {
		if s.Running() && !slices.Contains(out, runner.LeaseID(s.LeaseID)) {
			out = append(out, runner.LeaseID(s.LeaseID))
		}
	}
	return out, nil
}

// OnAck keeps the Ack and, off the caller, makes the node volumes (owned and
// the git routing), retires the CI caches, reads the runner's own image and
// pre-pulls what the kept estate runs. Java: onAck, prePull, retireCiCaches.
func (d *Domain) OnAck(_ context.Context, ack protocol.Ack) error {
	d.mu.Lock()
	d.ack = ack
	d.acked = true
	var kept *protocol.Estate
	if d.estate != nil {
		e := *d.estate
		kept = &e
	}
	d.mu.Unlock()
	d.pulls.NewSession()
	d.background(func(ctx context.Context) {
		d.ownImage(ctx)
		driver := d.env.Docker.Driver
		for _, node := range append(d.volumes.Owned(), d.volumes.NodeGit()) {
			if made := d.volumes.EnsureNode(ctx, driver, node, d.env.Docker.Deadline); !made.OK {
				d.log.Warn(fmt.Sprintf("system-runner could not create %s: %s", node, made.Detail))
			}
		}
		d.retireCICaches(ctx)
		d.prePull(ctx, kept)
	})
	return nil
}

// background runs fn on the area's goroutine, coalesced: while one runs, the
// newest fn submitted meanwhile waits for it and the others are dropped, so
// Acks arriving faster than the work ends start no goroutine each.
func (d *Domain) background(fn func(ctx context.Context)) {
	d.bgMu.Lock()
	defer d.bgMu.Unlock()
	if d.closed.Load() {
		return
	}
	if d.bgRunning {
		d.bgNext = fn
		return
	}
	d.bgRunning = true
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		for fn != nil {
			d.runBackground(fn)
			d.bgMu.Lock()
			fn, d.bgNext = d.bgNext, nil
			if fn == nil || d.closed.Load() {
				fn = nil
				d.bgRunning = false
			}
			d.bgMu.Unlock()
		}
	}()
}

func (d *Domain) runBackground(fn func(ctx context.Context)) {
	defer func() {
		if r := recover(); r != nil {
			d.log.Error(fmt.Sprintf("system-runner's leases work failed: %v", r))
		}
	}()
	fn(d.ctx)
}

// retireCICaches removes the removed CI slot type's caches once unused (qits-3463, qits-4010). Never forced.
func (d *Domain) retireCICaches(ctx context.Context) {
	d.mu.Lock()
	gone := d.ciCachesGone
	d.mu.Unlock()
	if gone {
		return
	}
	all := true
	for _, cache := range d.volumes.RetiredCICaches() {
		switch volumes.RemoveUnused(ctx, d.env.Docker, cache) {
		case volumes.Removed:
			d.log.Info(fmt.Sprintf("system-runner removed %s: the CI slot type is removed (qits-4010)", cache))
		case volumes.AbsentVolume:
		default:
			all = false
			d.log.Debug(fmt.Sprintf("system-runner keeps %s while a container still uses it", cache))
		}
	}
	d.mu.Lock()
	d.ciCachesGone = all
	d.mu.Unlock()
}

// prePull pulls, in the background, the spec image of every RUNNING lease of
// the estate kept from the last connection, then its warm images.
func (d *Domain) prePull(ctx context.Context, kept *protocol.Estate) {
	if kept == nil {
		return
	}
	room := func(image string) bool { return d.room.Admits(ctx, image) }
	for _, entry := range kept.Leases {
		if entry.Desired == protocol.DesiredRunning && entry.Spec != nil {
			d.launcher.Prefetch(ctx, entry.Spec.Image, room)
		}
	}
	d.pulls.RetryWarm()
	d.warm(ctx, kept.WarmImages)
}

// Estate is the estate's node-level part, before any lease is converged:
// the release work's preparer, what the execs and the launcher keep, and the
// reported failed pulls tried again. Java: onEstate, convergeEstate's head.
func (d *Domain) Estate(_ context.Context, e protocol.Estate) error {
	running := map[string]bool{}
	var runningIDs []string
	listed := map[string]bool{}
	preparer := false
	for _, entry := range e.Leases {
		listed[entry.LeaseID] = true
		if entry.Desired == protocol.DesiredRunning {
			running[entry.LeaseID] = true
			runningIDs = append(runningIDs, entry.LeaseID)
			preparer = preparer || slots.For(entry) == slots.Preparer
		}
	}
	d.mu.Lock()
	d.estate = &e
	for id := range d.digests {
		if !listed[id] {
			delete(d.digests, id)
		}
	}
	d.mu.Unlock()
	d.releaseWork.SetActive(preparer)
	d.execs.Retain(runningIDs)
	d.launcher.Retain(running)
	// tried again from the server's estate after its pause, never from a re-convergence
	d.pulls.RetryReported()
	// a held shrink is tried again by its lease's convergence, which this estate brings
	for _, id := range d.launcher.HeldShrinks() {
		d.launcher.RetryShrink(id)
	}
	return nil
}

// HoldWorkVolumes makes each work volume the estate holds that is not on the
// node, labelled, before the first step (qits-3371, qits-3372); one the same
// estate purges never. A request's volume is bound into the release work
// volume (qits-3601, qits-4724). Nothing is removed here.
func (d *Domain) HoldWorkVolumes(ctx context.Context, e protocol.Estate) error {
	if len(e.WorkVolumes) == 0 {
		return nil
	}
	here, err := d.ownVolumes(ctx)
	if err != nil {
		return fmt.Errorf("system-runner could not list its volumes to hold the estate's work volumes: %w", err)
	}
	deadline := d.env.Docker.Deadline
	driver := d.env.Docker.Driver
	seen := map[string]bool{}
	for _, key := range e.WorkVolumes {
		if seen[key] {
			continue
		}
		seen[key] = true
		volume, err := d.volumes.Work(key)
		if err != nil {
			d.mu.Lock()
			first := !d.unnameable[key]
			d.unnameable[key] = true
			d.mu.Unlock()
			if first {
				d.log.Warn(fmt.Sprintf("system-runner holds no work volume for %s: %s", key, err.Error()))
			}
			continue
		}
		if slices.Contains(e.Purges, volume) {
			continue
		}
		release := strings.HasPrefix(key, protocol.ReleaseWorkKeyPrefix)
		if release && !here[volume] {
			// docker may have finished a removal late: what is known of it is asked again (qits-4383)
			d.releaseWork.NotListed(key)
		}
		binds, unsure := false, ""
		if release {
			binds, unsure = d.releaseWork.BindsHeldWhy(ctx)
		}
		if binds {
			if why := d.releaseWork.Ensure(ctx, driver, key, deadline); why != "" {
				d.log.Warn(fmt.Sprintf("system-runner could not make the work volume %s: %s", volume, why))
			}
			continue
		}
		if here[volume] {
			continue
		}
		if unsure != "" {
			d.log.Warn(fmt.Sprintf("system-runner makes the work volume %s later: %s", volume, unsure))
			continue
		}
		if made := d.volumes.EnsureWork(ctx, driver, key, deadline); made.OK {
			d.log.Info("system-runner made the work volume " + volume)
		} else {
			d.log.Warn(fmt.Sprintf("system-runner could not make the work volume %s: %s", volume, made.Detail))
		}
	}
	return nil
}

// ownVolumes is every volume carrying this runner's owner label. Java: OwnResources.volumes.
func (d *Domain) ownVolumes(ctx context.Context) (map[string]bool, error) {
	r := d.env.Docker.Run(ctx, d.env.Docker.Argv.VolumeLsByLabels(map[string]string{identity.OwnerLabel(): d.targetID}))
	if !r.OK() {
		return nil, errors.New("docker did not list the volumes: " + r.Detail())
	}
	out := map[string]bool{}
	for _, line := range strings.Split(r.Stdout, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out[line] = true
		}
	}
	return out, nil
}

// Converge brings one lease to its entry, on its own lane.
func (d *Domain) Converge(ctx context.Context, entry protocol.LeaseEntry, images protocol.SlotImages) Outcome {
	return d.launcher.Converge(ctx, entry, images)
}

// Remove stops and removes a lease the estate no longer lists.
func (d *Domain) Remove(ctx context.Context, id runner.LeaseID) Outcome {
	return d.launcher.End(ctx, string(id))
}

// Warm pulls the estate's warm images not on the node, in the background,
// when the disk has room (qits-1692, qits-4266). Never waited on.
func (d *Domain) Warm(ctx context.Context, images []string) {
	d.warm(ctx, images)
}

func (d *Domain) warm(ctx context.Context, images []string) {
	room := func(image string) bool { return d.room.Admits(ctx, image) }
	for _, image := range warmImages(images) {
		d.launcher.Warm(ctx, image, room)
	}
}

// warmImages is the estate's warm images, blanks dropped and each once.
func warmImages(images []string) []string {
	var out []string
	for _, image := range images {
		if image = strings.TrimSpace(image); image != "" && !slices.Contains(out, image) {
			out = append(out, image)
		}
	}
	return out
}

// Exec answers an exec frame on the lease's exec lane.
func (d *Domain) Exec(ctx context.Context, request protocol.Exec) protocol.ExecResult {
	result := d.execs.Exec(ctx, request)
	if request.Op == protocol.ExecCancel {
		// a cancelled command may let a held memory shrink go on; the dispatcher converges the lease
		d.launcher.RetryShrink(request.LeaseID)
	}
	if request.Op == protocol.ExecLogPage && result.Status == protocol.StatusOK && !result.More && d.launcher.Kept(request.LeaseID) {
		// a container that waited for its logs to be read may go (qits-5044)
		time.AfterFunc(execs.LogSettle, func() {
			if !d.closed.Load() && d.env.Kick != nil {
				d.env.Kick(runner.LeaseID(request.LeaseID))
			}
		})
	}
	return result
}

// Busy is why the node mirror may still be read through (qits-5199): a release
// command that starts or runs, or a build of the shared builder; "" when there
// is none. What docker does not say counts as running.
func (d *Domain) Busy(ctx context.Context) string {
	if d.execs.Starting() {
		return "a command starts"
	}
	seen, err := d.containers.List(ctx)
	if err != nil {
		return err.Error()
	}
	for _, s := range seen {
		if !s.Running() {
			continue
		}
		switch d.typeOf(s) {
		case protocol.SlotImageBuild:
			return "image build " + s.LeaseID + " runs"
		case protocol.SlotRelease, "":
			ids, err := d.execs.Running(ctx, s.ID, false)
			if len(ids) > 0 {
				return "exec " + ids[0] + " runs in lease " + s.LeaseID
			}
			if err != nil {
				return "it is not known what runs in lease " + s.LeaseID + ": " + err.Error()
			}
		}
	}
	return ""
}

// Cut marks every release command that runs now: the node mirror is stopped
// under it, so its failure says nothing of it (execs.CutDetail).
func (d *Domain) Cut(ctx context.Context) {
	seen, err := d.containers.List(ctx)
	if err != nil {
		d.log.Warn("system-runner could not mark the commands its node mirror is stopped under: " + err.Error())
		return
	}
	for _, s := range seen {
		if t := d.typeOf(s); !s.Running() || t != protocol.SlotRelease && t != "" {
			continue
		}
		ids, err := d.execs.Running(ctx, s.ID, true)
		if len(ids) > 0 {
			d.log.Warn(fmt.Sprintf("system-runner stops its node mirror under exec %s of lease %s", strings.Join(ids, ", "), s.LeaseID))
		}
		if err != nil {
			d.log.Warn(fmt.Sprintf("system-runner may not have marked the commands of lease %s, under which it stops its node mirror: %s", s.LeaseID, err))
		}
	}
}

// typeOf is seen's slot type: the estate's when docker did not say it, "" when neither does.
func (d *Domain) typeOf(seen containers.Seen) protocol.SlotType {
	if seen.SlotType == "" {
		entry, _ := d.entryOf(seen.LeaseID)
		return entry.SlotType
	}
	return protocol.SlotType(seen.SlotType)
}

// exited pushes an exec-exited frame when a started command finishes; dropped
// while offline. A memory shrink that waited for the command is tried again,
// and a preparer that is to be replaced once nothing runs in it (qits-4734).
func (d *Domain) exited(leaseID string, report protocol.ExecReport) {
	if d.closed.Load() {
		return
	}
	if d.env.Session != nil {
		ctx, cancel := context.WithTimeout(d.ctx, 10*time.Second)
		if err := d.env.Session.Send(ctx, protocol.ExecExited{LeaseID: leaseID, Report: report}); err != nil &&
			!errors.Is(err, runner.ErrNotConnected) {
			d.log.Debug("system-runner could not push exec-exited: " + err.Error())
		}
		cancel()
	}
	// a held shrink, and a preparer to be replaced once nothing runs in it (qits-4734), are tried again
	retry := d.launcher.RetryShrink(leaseID)
	if (retry || d.launcher.Kept(leaseID)) && d.env.Kick != nil {
		d.env.Kick(runner.LeaseID(leaseID))
	}
}

// quickRetry tries a shrink that was just held again within seconds (qits-4348).
func (d *Domain) quickRetry(leaseID string) {
	d.mu.Lock()
	if d.quick[leaseID] || d.closed.Load() {
		d.mu.Unlock()
		return
	}
	d.quick[leaseID] = true
	d.mu.Unlock()
	time.AfterFunc(ShrinkRetryQuick, func() {
		d.mu.Lock()
		delete(d.quick, leaseID)
		d.mu.Unlock()
		if !d.closed.Load() && d.launcher.RetryShrink(leaseID) && d.env.Kick != nil {
			d.env.Kick(runner.LeaseID(leaseID))
		}
	})
}

// tick tries every held shrink, and every container to be replaced, again
// every ShrinkRetryEvery, as the Java look does.
func (d *Domain) tick() {
	defer d.wg.Done()
	t := time.NewTicker(ShrinkRetryEvery)
	defer t.Stop()
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-t.C:
			d.RetryShrinks()
		}
	}
}

// RetryShrinks asks every lease whose smaller memory or new container waits to try it again.
func (d *Domain) RetryShrinks() {
	var ids []runner.LeaseID
	for _, id := range d.launcher.HeldShrinks() {
		if d.launcher.RetryShrink(id) {
			ids = append(ids, runner.LeaseID(id))
		}
	}
	for _, id := range d.launcher.KeptBusy() {
		ids = append(ids, runner.LeaseID(id))
	}
	if len(ids) > 0 && d.env.Kick != nil {
		d.env.Kick(ids...)
	}
}

// StopAll stops every running lease container (decommission). Java: stopOwnWork.
func (d *Domain) StopAll(ctx context.Context) {
	seen, err := d.containers.List(ctx)
	if err != nil {
		d.log.Warn("system-runner could not list its leases to stop them: " + err.Error())
		return
	}
	for _, s := range seen {
		if !s.Running() {
			continue
		}
		if stopped := opResult(d.env.Docker.Driver.Stop(ctx, s.ID, d.env.Docker.Deadline)); !stopped.OK {
			d.log.Warn(fmt.Sprintf("system-runner could not stop lease %s: %s", s.LeaseID, stopped.Detail))
		}
	}
}

// Teardown is the lease network, after every container that may still be on it.
func (d *Domain) Teardown() []runner.TeardownItem { return []runner.TeardownItem{d.network.Teardown()} }

// Passes is the old lease images' pass.
func (d *Domain) Passes() []runner.HousekeepingPass { return []runner.HousekeepingPass{d.images} }

// Close stops the area's goroutines and waits for them.
func (d *Domain) Close() {
	if d.closed.Swap(true) {
		return
	}
	d.bgMu.Lock() // a background call past its closed check has added to wg
	d.bgMu.Unlock()
	d.cancel()
	d.pulls.Close()
	d.execs.Close()
	d.wg.Wait()
}

// --- images -------------------------------------------------------------------------------------

// afterPull: on the platform host (hostCleanup NODE) the superseded platform
// images go now, not at the next housekeeping (qits-4266).
func (d *Domain) afterPull(image string) {
	e := d.latest()
	if d.closed.Load() || e == nil || e.HostCleanup == nil || *e.HostCleanup != protocol.HostCleanupNode {
		return
	}
	d.images.SweepSoon(d.ctx, image)
}

// imageScope is what the old lease images' pass looks at (qits-3545): the
// current images, every slot type's prefix and the node mirror's and the
// runner's own images. Nothing until an estate has been taken (qits-2513).
func (d *Domain) imageScope() pulls.Scope {
	current := d.currentImages()
	if len(current) == 0 {
		return pulls.NoScope
	}
	d.mu.Lock()
	ack := d.ack
	d.mu.Unlock()
	var prefixes []string
	for _, t := range protocol.SlotTypes() {
		prefixes = append(prefixes, deref(ack.SlotImages.Of(t)))
	}
	var platform []string
	if ack.NodeMirror != nil && ack.NodeMirror.Image != nil {
		platform = append(platform, *ack.NodeMirror.Image)
	}
	if own := d.knownOwnImage(); own != "" {
		platform = append(platform, own)
	}
	return pulls.ScopeOf(current, prefixes, platform)
}

// ProtectedImages is what the old lease images' pass keeps — the current
// images (the probe image among them), the node mirror's and the runner's own
// image — for the host image cleanup to keep PROTECTED. Nothing before an
// estate was taken. Java: SystemRunnerDomain.protectedImages, its
// imageScope().keep().
func (d *Domain) ProtectedImages() []string {
	keep := d.imageScope().Keep
	out := make([]string, 0, len(keep))
	for image := range keep {
		out = append(out, image)
	}
	sort.Strings(out)
	return out
}

// currentImages is every spec image of the latest estate, its warm images and
// the probe image; nothing at all before an estate was taken (qits-2513).
func (d *Domain) currentImages() []string {
	e := d.latest()
	if e == nil {
		return nil
	}
	var images []string
	for _, entry := range e.Leases {
		if entry.Spec != nil && !slices.Contains(images, entry.Spec.Image) {
			images = append(images, entry.Spec.Image)
		}
	}
	for _, w := range warmImages(e.WarmImages) {
		if !slices.Contains(images, w) {
			images = append(images, w)
		}
	}
	if probe := strings.TrimSpace(d.probeImage()); probe != "" && !slices.Contains(images, probe) {
		images = append(images, probe)
	}
	return images
}

// --- the look -----------------------------------------------------------------------------------

// Look is what of the leases is on this node, sorted by lease, and the work
// volumes. Java: SystemRunnerDomain.inventory, its per-container part; the
// estate's entries without a container, the failures, the memory facts and
// the node's are the dispatcher's and the facts area's.
func (d *Domain) Look(ctx context.Context) (Look, error) {
	if d.knownOwnImage() == "" {
		d.ownImage(ctx)
	}
	now, err := d.containers.List(ctx)
	if err != nil {
		return Look{}, err
	}
	choice := ""
	if d.deps.Resolvers != nil {
		if rs := d.deps.Resolvers.Resolvers(ctx); len(rs) > 0 {
			choice = rs[0]
		}
	}
	e := d.latest()
	d.mu.Lock()
	present := map[string]bool{}
	for _, s := range now {
		present[s.LeaseID] = true
	}
	for id := range d.undigested {
		if !present[id] {
			delete(d.undigested, id)
		}
	}
	last := slices.DeleteFunc(slices.Clone(d.askedLast), func(id string) bool { return !present[id] })
	d.mu.Unlock()
	inTurn := slices.Clone(now)
	sort.SliceStable(inTurn, func(i, j int) bool {
		return slices.Index(last, inTurn[i].LeaseID) < slices.Index(last, inTurn[j].LeaseID)
	})
	reports := map[string]protocol.LeaseReport{}
	stale := map[string]bool{}
	offNetwork := map[string][]string{}
	logsAnswer := true
	for _, seen := range inTurn {
		off := offLeaseNetwork(seen, d.network.Name())
		if off {
			offNetwork[seen.LeaseID] = seen.Networks
		} else if seen.Reading != containers.Never && Stale(seen.DNS, choice) {
			stale[seen.LeaseID] = true
		}
		state := protocol.LeaseExited
		switch {
		case seen.Running():
			state = protocol.LeaseRunning
		case seen.Starting() || d.launcher.Replacing(seen.LeaseID, seen.ID) || d.replaced(e, seen):
			state = protocol.LeaseStarting
		}
		var digest, detail *string
		if state == protocol.LeaseExited && seen.SlotType == string(protocol.SlotImageBuild) && seen.ExitCode == 0 {
			d.mu.Lock()
			known, has := d.digests[seen.LeaseID]
			d.mu.Unlock()
			if !has && logsAnswer {
				read, answered := d.readImageDigest(ctx, seen.ID)
				logsAnswer = answered
				d.mu.Lock()
				if answered && (read != nil || pushesNothing(e, seen.LeaseID)) {
					d.digests[seen.LeaseID] = read
					delete(d.undigested, seen.LeaseID)
					known, has = read, true
				} else if _, waiting := d.undigested[seen.LeaseID]; !waiting {
					d.undigested[seen.LeaseID] = d.env.Clock()
				}
				d.mu.Unlock()
			}
			if !has {
				// its end is final to qits-system, digest or not: not reported without the digest
				d.mu.Lock()
				since, waiting := d.undigested[seen.LeaseID]
				d.mu.Unlock()
				state = protocol.LeaseRunning
				if waiting && !d.env.Clock().Before(since.Add(SilentMax)) {
					state = protocol.LeaseFailed
					why := fmt.Sprintf("the image build ended, but docker did not give its digest within %d min",
						int(SilentMax/time.Minute))
					detail = &why
				}
			} else {
				digest = known
			}
		}
		r := protocol.LeaseReport{LeaseID: seen.LeaseID, State: state, SpecHash: nonEmpty(seen.SpecHash), Detail: detail,
			Resolvers: seen.DNS, ResolversStale: off || stale[seen.LeaseID], Digest: digest}
		if state == protocol.LeaseExited {
			code := seen.ExitCode
			r.ExitCode = &code
			r.OOMKilled = seen.OOMKilled
		} else {
			r.MemoryLimitBytes = seen.MemoryBytes
			r.MemoryLimitGeneration = d.launcher.MemoryGeneration(seen.LeaseID, seen.MemoryBytes)
		}
		if _, dup := reports[seen.LeaseID]; !dup || state == protocol.LeaseRunning {
			reports[seen.LeaseID] = r
		}
	}
	d.mu.Lock()
	// the ones not given are asked for last in the next look
	d.askedLast = d.askedLast[:0]
	for id := range d.undigested {
		d.askedLast = append(d.askedLast, id)
	}
	sort.Slice(d.askedLast, func(i, j int) bool {
		return d.undigested[d.askedLast[i]].Before(d.undigested[d.askedLast[j]])
	})
	d.mu.Unlock()
	d.warnStale(stale, choice)
	d.warnOffNetwork(offNetwork)
	volumesHere, err := d.workVolumesHere(ctx, e)
	if err != nil {
		return Look{}, err
	}
	out := make([]protocol.LeaseReport, 0, len(reports))
	for _, r := range reports {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LeaseID < out[j].LeaseID })
	return Look{Leases: out, Volumes: volumesHere}, nil
}

// replaced reports whether an exited container's exit is not its lease's, by
// the latest estate e (qits-4383): an entry that asks for another container
// stopped it to replace it, maybe in the runner before this one, cut off at
// its hand-over. Java: SystemRunnerDomain.replaced. Before the first estate
// the dispatcher reports no exit at all; a replacement this runner (or the Go
// runner before it) began is known here by its mark (Launcher.Replacing).
func (d *Domain) replaced(e *protocol.Estate, seen containers.Seen) bool {
	if e == nil {
		return false
	}
	for _, entry := range e.Leases {
		if entry.LeaseID == seen.LeaseID {
			return d.launcher.Replaces(entry, seen)
		}
	}
	return false
}

// workVolumesHere is the runner's own work volumes and every adopted one an estate entry names.
func (d *Domain) workVolumesHere(ctx context.Context, e *protocol.Estate) ([]string, error) {
	own, err := d.ownVolumes(ctx)
	if err != nil {
		return nil, err
	}
	here := map[string]bool{}
	for v := range own {
		if d.volumes.IsWork(v) {
			here[v] = true
		}
	}
	if e != nil {
		for _, entry := range e.Leases {
			if entry.Adopt == nil || entry.Adopt.Volume == nil || !slots.LegacyAllowed(entry.SlotType, entry.Adopt.Volume) {
				continue
			}
			exists, err := volumes.Exists(ctx, d.env.Docker, *entry.Adopt.Volume, d.containers.Deadline())
			if err != nil {
				return nil, err
			}
			if exists {
				here[*entry.Adopt.Volume] = true
			}
		}
	}
	out := make([]string, 0, len(here))
	for v := range here {
		out = append(out, v)
	}
	sort.Strings(out)
	return out, nil
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Stale reports whether a container resolving through dns is stale against
// the node's choice: the node offers a resolver and it is not the container's first.
func Stale(dns []string, choice string) bool {
	return choice != "" && (len(dns) == 0 || dns[0] != choice)
}

// offLeaseNetwork reports whether seen is a lease of a type this runner runs
// and is on networks that do not include leaseNetwork: a container from
// before qits-2269. One whose networks docker did not say is not counted.
func offLeaseNetwork(seen containers.Seen, leaseNetwork string) bool {
	if len(seen.Networks) == 0 || slots.Of(protocol.SlotType(seen.SlotType)) == nil {
		return false
	}
	return !slices.Contains(seen.Networks, leaseNetwork)
}

func (d *Domain) warnOffNetwork(off map[string][]string) {
	d.mu.Lock()
	var warn []string
	for id := range d.offWarned {
		if _, ok := off[id]; !ok {
			delete(d.offWarned, id)
		}
	}
	for id := range off {
		if !d.offWarned[id] {
			d.offWarned[id] = true
			warn = append(warn, id)
		}
	}
	d.mu.Unlock()
	sort.Strings(warn)
	for _, id := range warn {
		d.log.Warn(fmt.Sprintf("system-runner's lease %s runs on %v, not on the lease network %s: stale until its owner refreshes it",
			id, off[id], d.network.Name()))
	}
}

// tunnelDNS is the node tunnel's resolver address (edge: NodeTunnel.DNS_ADDRESS).
const tunnelDNS = "100.96.0.1"

func (d *Domain) warnStale(stale map[string]bool, choice string) {
	d.mu.Lock()
	var warn []string
	for id := range d.staleWarned {
		if !stale[id] {
			delete(d.staleWarned, id)
		}
	}
	if choice != "" {
		for id := range stale {
			if !d.staleWarned[id] {
				d.staleWarned[id] = true
				warn = append(warn, id)
			}
		}
	}
	d.mu.Unlock()
	which := "qits-dns"
	if choice == tunnelDNS {
		which = "node tunnel"
	}
	sort.Strings(warn)
	for _, id := range warn {
		d.log.Warn(fmt.Sprintf("system-runner's lease %s runs without the %s resolver although %s answers", id, which, choice))
	}
}

// pushesNothing reports whether the lease is a check or an export, whose build prints no digest.
func pushesNothing(e *protocol.Estate, leaseID string) bool {
	if e == nil {
		return false
	}
	for _, l := range e.Leases {
		if l.LeaseID == leaseID && l.ImageBuild != nil && !l.ImageBuild.Push {
			return true
		}
	}
	return false
}

// readImageDigest is the digest a finished image build printed, nil for none;
// answered false when docker gave no log.
func (d *Domain) readImageDigest(ctx context.Context, containerID string) (*string, bool) {
	argv, err := d.env.Docker.Argv.LogsTailSince(containerID, 20, nil)
	if err != nil {
		return nil, false
	}
	logs := d.env.Docker.RunWithin(ctx, argv, d.containers.Deadline())
	if !logs.OK() {
		return nil, false
	}
	return ExtractImageDigest(logs.Stdout + "\n" + logs.Stderr), true
}

var digestRe = func(s string) bool {
	if !strings.HasPrefix(s, "sha256:") || len(s) != len("sha256:")+64 {
		return false
	}
	for _, c := range s[len("sha256:"):] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// ExtractImageDigest is the last QITS_IMAGE_DIGEST=sha256:<64 hex> a build printed, nil for none.
func ExtractImageDigest(log string) *string {
	var found *string
	for _, line := range strings.Split(log, "\n") {
		line = strings.TrimSpace(line)
		if i := strings.Index(line, protocol.ImageDigestPrefix); i >= 0 {
			candidate := strings.TrimSpace(line[i+len(protocol.ImageDigestPrefix):])
			if digestRe(candidate) {
				c := candidate
				found = &c
			}
		}
	}
	return found
}

// Package dispatch is the target runner's domain: the frame dispatch of the
// Java SystemRunnerDomain over the area interfaces, with each lease converged
// independently.
//
// CONCURRENCY. Every piece of work runs on a lane (internal/lanes):
//
//	lease/<id>        one lease's convergence and removal, in order, coalesced
//	                  to the newest estate entry: Leases.Converge / Leases.Remove
//	exec/<id>         one lease's exec frames, in arrival order: Leases.Exec
//	node/converge     Ack handling and each estate's node-level part, in order
//	node/work-volumes Leases.HoldWorkVolumes, coalesced
//	node/purge        Housekeeping.Purge, after the estate's leases converged
//	node/warm         Leases.Warm
//	node/mirror       NodeMirror.Converge, coalesced
//	node/buildplane   BuildPlane.OnAck, coalesced
//	report            the inventory, coalesced
//	usage             the usage frame
//	health            healthCheck answers, in order
//	signin            signIn, signInCode, signInCancel, in order
//	docker/<request>  one docker frame each: concurrent
//
// So a slow docker call for lease A (a 47 s volume create inside Converge)
// holds only lease/A: lease B's memory change, B's execs, the inventory and
// any teardown run meanwhile; and two changes to A never overtake each other.
package dispatch

import (
	"bytes"
	"context"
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
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/edge"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/facts"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/health"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/housekeeping"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/lanes"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/session"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/signin"
)

// Timing is the domain's clocks. Java: SystemRunnerDomain.Timing.
type Timing struct {
	// LookEvery is the inventory's period (15 s).
	LookEvery time.Duration
	// UsageEvery is the usage frame's period (5 s); 0 is off.
	UsageEvery time.Duration
}

// DefaultTiming is the Java's.
func DefaultTiming() Timing { return Timing{LookEvery: 15 * time.Second, UsageEvery: 5 * time.Second} }

// Areas is every area the dispatcher calls.
type Areas struct {
	Leases       leases.Leases
	Housekeeping housekeeping.Housekeeping
	BuildPlane   buildplane.BuildPlane
	NodeMirror   nodemirror.NodeMirror
	Edge         edge.Edge
	SignIns      signin.SignIns
	Facts        facts.Facts
}

// Lane keys.
const (
	laneConverge    = "node/converge"
	laneWorkVolumes = "node/work-volumes"
	lanePurge       = "node/purge"
	laneWarm        = "node/warm"
	laneMirror      = "node/mirror"
	laneBuildPlane  = "node/buildplane"
	laneReport      = "report"
	laneUsage       = "usage"
	laneHealth      = "health"
	laneSignIn      = "signin"
)

// finishes reports whether a lane's running job is let finish when the
// process ends (qits-4383): a lease's convergence, a work volume's making and
// a purge. Cut between a container's stop and its removal, a lease would read
// as exited to the next runner; between create and start, it waits a docker
// deadline; in a purge, a checkout is left half removed.
func finishes(key string) bool {
	return strings.HasPrefix(key, "lease/") || key == laneWorkVolumes || key == lanePurge
}

// LeaseLane is lease id's convergence lane.
func LeaseLane(id runner.LeaseID) string { return "lease/" + string(id) }

// ExecLane is lease id's exec lane.
func ExecLane(id runner.LeaseID) string { return "exec/" + string(id) }

// Dispatcher implements session.Domain.
type Dispatcher struct {
	env    runner.Env
	a      Areas
	timing Timing
	log    *slog.Logger
	lanes  *lanes.Lanes
	health *health.Checks

	mu                sync.Mutex
	sess              runner.Session
	ack               protocol.Ack
	acked             bool
	live              bool
	connectedSince    *time.Time
	estate            *protocol.Estate
	estateSeq         uint64
	estateThisSession bool
	entries           map[runner.LeaseID]protocol.LeaseEntry
	// unread is why the newest estate's leases that the codec refuses are
	// unreadable (qits-4809): each has a stand-in in entries and is not converged.
	unread   map[runner.LeaseID]string
	outcomes map[runner.LeaseID]leases.Outcome
	known    map[runner.LeaseID]bool
	// settled is, per lease, the value of convergences when its last
	// convergence ended: a look that began before it does not release its slot.
	settled      map[runner.LeaseID]uint64
	convergences uint64
	// purgeReady is every estate whose leases converged and whose purges have
	// not been made yet; the purge lane takes them all (see purgesDue).
	purgeReady    []readyEstate
	lastInventory []byte
	engineID      *string
	engineHost    *string
	engineMajor   *int
	ticking       bool
	factsStarted  bool

	decommissioning atomic.Bool
	closing         atomic.Bool
	stopTicks       chan struct{}
	stopOnce        sync.Once
}

var _ session.Domain = (*Dispatcher)(nil)

// New is the dispatcher over areas. env.Kick and env.Report should be wired to
// the dispatcher's own Kick and Report (wiring does this).
func New(ctx context.Context, env runner.Env, a Areas, timing Timing) *Dispatcher {
	log := env.Logger("dispatch")
	d := &Dispatcher{
		env: env, a: a, timing: timing, log: log,
		lanes:     lanes.New(ctx, lanes.WithLogger(log), lanes.WithFinishing(finishes)),
		entries:   map[runner.LeaseID]protocol.LeaseEntry{},
		settled:   map[runner.LeaseID]uint64{},
		outcomes:  map[runner.LeaseID]leases.Outcome{},
		known:     map[runner.LeaseID]bool{},
		stopTicks: make(chan struct{}),
	}
	deadline := env.Settings.DockerTimeout * 3
	if deadline <= 0 {
		deadline = 6 * time.Minute
	}
	d.health = health.New(deadline)
	return d
}

// RegisterHealthChecks registers the checks in the Java's order: docker,
// nodeInventory, login, session, buildkit, network, resolvers, nodeMirror.
func (d *Dispatcher) RegisterHealthChecks() error {
	var checks []runner.HealthCheck
	checks = append(checks, health.Docker(d.env.Docker),
		health.NodeInventory(d.env.Docker, d.env.Settings.RunnerID, d.env.Version))
	checks = append(checks, d.a.SignIns.Checks()...)
	checks = append(checks, health.Session(d.sessionFacts))
	checks = append(checks, d.a.BuildPlane.Checks()...)
	checks = append(checks, d.a.Edge.Checks()...)
	checks = append(checks, d.a.NodeMirror.Checks()...)
	return d.health.Register(checks...)
}

// HealthCheckNames is the registered checks, in order.
func (d *Dispatcher) HealthCheckNames() []string { return d.health.Names() }

func (d *Dispatcher) sessionFacts() health.SessionFacts {
	d.mu.Lock()
	s, since, live := d.sess, d.connectedSince, d.live
	d.mu.Unlock()
	f := health.SessionFacts{Connected: live && s != nil && s.Connected(), ConnectedSince: since, Slots: d.env.Settings.Slots}
	if s != nil {
		f.Held = runner.IDs(s.Held())
	}
	if f.Held == nil {
		f.Held = []string{}
	}
	return f
}

func (d *Dispatcher) session() runner.Session {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sess != nil {
		return d.sess
	}
	return d.env.Session
}

// --- session.Domain ----------------------------------------------------------------------------

// Capabilities is the Hello's capabilities. Java: SystemRunnerDomain.capabilities.
func (d *Dispatcher) Capabilities(ctx context.Context, host session.HostFacts) protocol.Capabilities {
	d.mu.Lock()
	read := d.engineID == nil
	d.mu.Unlock()
	if read {
		d.readEngine(ctx)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	credential := d.env.Runner.Volumes.Credential
	if credential == "" {
		credential = identity.MustNodeName(d.env.Settings.RunnerID, "dot-claude")
	}
	return protocol.Capabilities{
		Docker: host.Docker, Arch: protocol.Ptr(host.Arch), OS: protocol.Ptr(host.OS),
		Slots: d.env.Settings.Slots, EngineID: d.engineID, Hostname: d.engineHost,
		CredentialVolume: &credential, Buildkit: true, ReleaseIsolation: true, KVM: d.a.Facts.KVM(),
		// A signIn with renew signs in although claude is logged in (qits-4997).
		RenewsSignIn: true,
		// qits-4739: only an engine too old says no. One whose version is not
		// known counts as able: the launch asks again, and never shows a
		// project's lease the shared session files.
		ProjectSessions: d.engineMajor == nil || *d.engineMajor >= runner.SubpathEngine,
	}
}

func (d *Dispatcher) readEngine(ctx context.Context) {
	if d.env.Docker == nil {
		return
	}
	r := d.env.Docker.Run(ctx, d.env.Docker.Argv.Info("{{.ID}}|{{.Name}}|{{.CgroupDriver}}|{{.ServerVersion}}"))
	if !r.OK() {
		d.log.Warn("system-runner could not read the docker engine's id: " + r.Detail())
		return
	}
	f := strings.Split(strings.TrimSpace(r.Stdout), "|")
	field := func(i int) string {
		if i < len(f) {
			return strings.TrimSpace(f[i])
		}
		return ""
	}
	if len(f) > 2 {
		d.a.Facts.CgroupDriver(field(2))
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if id := field(0); id != "" {
		d.engineID = &id
	}
	if name := field(1); name != "" {
		d.engineHost = &name
	}
	d.engineMajor = runner.EngineMajor(field(3))
}

// OnSessionStart counts the running lease containers as held. The keep set is
// the estate, which comes after the Ack, so nothing is removed here.
func (d *Dispatcher) OnSessionStart(ctx context.Context, s runner.Session, _ []string) {
	d.mu.Lock()
	d.sess = s
	d.live = false
	d.estateThisSession = false
	d.mu.Unlock()
	d.holdRunning(ctx, s, nil)
}

func (d *Dispatcher) holdRunning(ctx context.Context, s runner.Session, only []string) {
	running, err := d.a.Leases.Running(ctx)
	if err != nil {
		d.log.Warn("system-runner could not list its leases: " + err.Error())
		return
	}
	held := s.Held()
	for _, id := range running {
		d.mu.Lock()
		d.known[id] = true
		d.mu.Unlock()
		if !slices.Contains(held, id) && (only == nil || slices.Contains(only, string(id))) {
			s.Taken(id)
		}
	}
}

// OnAck plans, starts the node's planes and the ticks, and re-converges when an
// estate already came this session. The slow parts run on their lanes.
func (d *Dispatcher) OnAck(ctx context.Context, ack protocol.Ack, s runner.Session) {
	now := d.env.Clock()
	d.mu.Lock()
	d.sess = s
	d.ack = ack
	d.acked = true
	if !d.live || d.connectedSince == nil {
		d.connectedSince = &now
	}
	d.live = true
	again := d.estateThisSession
	startFacts := !d.factsStarted
	d.factsStarted = true
	d.mu.Unlock()
	if startFacts {
		d.a.Facts.Start(ctx)
	}
	d.lanes.Submit(laneConverge, func(ctx context.Context) {
		if err := d.a.Leases.OnAck(ctx, ack); err != nil {
			d.log.Warn("system-runner could not take the Ack: " + err.Error())
		}
	})
	d.lanes.Coalesce(laneMirror, "converge", func(ctx context.Context) { d.a.NodeMirror.Converge(ctx, ack) })
	d.lanes.Coalesce(laneBuildPlane, "ack", func(ctx context.Context) { d.a.BuildPlane.OnAck(ctx, ack) })
	d.a.SignIns.OnAck(ctx, ack)
	d.a.SignIns.ScheduleProbe(0)
	d.a.Edge.Start(ctx)
	d.Report(true)
	d.startTicks()
	if again {
		d.Kick()
	}
}

// OnDropped re-holds the dropped leases still running: the estate, not the
// reconnect, decides what goes. Java: onDropped -> holdRunning(only).
func (d *Dispatcher) OnDropped(ctx context.Context, ids []string, s runner.Session) {
	d.holdRunning(ctx, s, ids)
}

// OnSessionLost marks the domain not live; the next inventory is sent whole.
// Nothing is converged from the lost connection's estate any more (qits-4383,
// Java: estateThisSession): the server may have given its leases away meanwhile.
func (d *Dispatcher) OnSessionLost() {
	d.mu.Lock()
	d.live = false
	d.estateThisSession = false
	d.lastInventory = nil
	d.mu.Unlock()
}

// OnFrame dispatches one domain frame onto its lane and returns at once.
func (d *Dispatcher) OnFrame(ctx context.Context, f protocol.Frame, s runner.Session) {
	switch m := f.(type) {
	case protocol.Estate:
		d.onEstate(m, nil)
	case runner.PartialEstate:
		d.onEstate(m.Estate, m.Unread)
	case protocol.ProbeLogin:
		d.a.SignIns.ScheduleProbe(0)
	case protocol.HealthCheck:
		d.lanes.Submit(laneHealth, func(ctx context.Context) {
			_ = d.session().Send(ctx, health.Answer(m.RequestID, d.health.Run(ctx)))
		})
	case protocol.SignIn:
		d.lanes.Submit(laneSignIn, func(ctx context.Context) { d.a.SignIns.SignIn(ctx, m) })
	case protocol.SignInCode:
		d.lanes.Submit(laneSignIn, func(ctx context.Context) { d.a.SignIns.Code(ctx, m) })
	case protocol.SignInCancel:
		d.lanes.Submit(laneSignIn, func(ctx context.Context) { d.a.SignIns.Cancel(ctx, m) })
	case protocol.Docker:
		d.onDocker(ctx, m, s)
	case protocol.Exec:
		d.onExec(ctx, m, s)
	default:
		d.log.Debug("system-runner ignored a " + f.FrameType())
	}
}

const (
	refusedDecommissioning = "the target is being decommissioned"
	failedStopping         = "the runner is stopping"
)

func (d *Dispatcher) onDocker(ctx context.Context, r protocol.Docker, s runner.Session) {
	answer := func(status protocol.DockerStatus, msg string) {
		_ = s.Send(ctx, protocol.DockerResult{RequestID: r.RequestID, Status: status, Stderr: &msg})
	}
	if d.decommissioning.Load() {
		answer(protocol.StatusRefused, refusedDecommissioning)
		return
	}
	if !d.lanes.Submit("docker/"+r.RequestID, func(ctx context.Context) {
		if d.closing.Load() {
			answer(protocol.StatusFailed, failedStopping)
			return
		}
		_ = s.Send(ctx, d.a.Housekeeping.Docker(ctx, r))
	}) {
		answer(protocol.StatusFailed, failedStopping)
	}
}

func (d *Dispatcher) onExec(ctx context.Context, r protocol.Exec, s runner.Session) {
	answer := func(status protocol.DockerStatus, msg string) {
		_ = s.Send(ctx, protocol.ExecResult{RequestID: r.RequestID, Status: status, Detail: &msg})
	}
	if d.decommissioning.Load() {
		answer(protocol.StatusRefused, refusedDecommissioning)
		return
	}
	id := runner.LeaseID(r.LeaseID)
	if !d.lanes.Submit(ExecLane(id), func(ctx context.Context) {
		if d.closing.Load() {
			answer(protocol.StatusFailed, failedStopping)
			return
		}
		_ = s.Send(ctx, d.a.Leases.Exec(ctx, r))
		if r.Op == protocol.ExecCancel {
			d.Kick(id) // a cancelled command may let a held memory shrink go on
		}
	}) {
		answer(protocol.StatusFailed, failedStopping)
	}
}

// Quiescent reports no work queued or running on a lane that changes the
// node (changesNode): the rollover waits for it before it starts the
// successor. Java: SystemRunnerDomain.inFlight, which counts only estates
// under way. The lanes that only read and tell, which come again on their
// ticks, are not counted: on a slow docker the next look is queued before the
// last one ends, and counting them kept a runner from ever handing over
// (qits-4294 second review, N2).
func (d *Dispatcher) Quiescent() bool { return d.lanes.Idle(changesNode) }

// readsOnly is the lanes that change nothing on the node, or nothing a
// successor would not do again at once: the inventory and usage reports, the
// health checks, and warming the images (a pull the successor's estate pulls
// on, docker's layers shared).
var readsOnly = map[string]bool{laneReport: true, laneUsage: true, laneHealth: true, laneWarm: true}

// changesNode reports whether a lane's work changes the node, so that a
// hand-over waits for it (Quiescent): a lease's convergence and its execs, the
// estate's node part, the work volumes, a purge, an operator's docker request,
// the node mirror, the build plane, and a sign-in. A lane key that is not
// named in readsOnly counts: a lane added later is waited for until it is
// known to read only. Waiting on one that does not change anything costs a
// later hand-over at worst, and only one that is busy all the time keeps it
// off for good, which its test shows at once; not waiting on one that does
// would start the successor while the old runner changes what it converges.
func changesNode(key string) bool { return !readsOnly[key] }

// NetworkLeaver is what an area that put the node on the private network
// implements to take it off again when the target is deleted (qits-4390): the
// edge area's NodeTunnelUpdate.leave. Optional: the dispatcher asks
// Areas.Edge for it, so the Edge interface is unchanged. LeaveNetwork must
// never panic and must return within about a minute.
type NetworkLeaver interface {
	LeaveNetwork(ctx context.Context)
}

// OnDecommission stops every lane and the running lease containers, and then,
// whatever happened before, takes the node off the private network (qits-4390).
func (d *Dispatcher) OnDecommission(ctx context.Context, _ runner.Session) {
	if leaver, ok := d.a.Edge.(NetworkLeaver); ok {
		defer leaver.LeaveNetwork(ctx)
	}
	d.decommissioning.Store(true)
	d.mu.Lock()
	d.live = false
	d.mu.Unlock()
	d.a.SignIns.StopAll(refusedDecommissioning)
	d.stop()
	d.a.Leases.StopAll(ctx)
}

// Close stops the dispatcher's lanes and ticks (process exit). The work a
// lease, work volume or purge lane is at is let finish, for one docker
// deadline at most or until ctx ends, and none begins another (qits-4383, Java:
// SystemRunnerDomain.finish): a hand-over or a SIGTERM must not leave a lease's
// container stopped and not made again. After a decommission everything goes
// at once.
func (d *Dispatcher) Close(ctx context.Context) {
	d.closing.Store(true)
	d.stopOnce.Do(func() { close(d.stopTicks) })
	if !d.decommissioning.Load() {
		grace := d.env.Settings.DockerTimeout
		if grace <= 0 {
			grace = 2 * time.Minute
		}
		if !d.lanes.Finish(ctx, grace) {
			d.log.Warn(fmt.Sprintf("system-runner exits while it works on %v", d.lanes.Running()))
		}
	}
	d.lanes.Close()
	d.lanes.Wait(ctx)
	d.a.Leases.Close()
	d.a.SignIns.Stop()
	d.a.BuildPlane.Stop()
	d.a.NodeMirror.Stop()
	d.a.Edge.Stop()
	d.a.Facts.Stop()
}

func (d *Dispatcher) stop() {
	d.stopOnce.Do(func() { close(d.stopTicks) })
	d.lanes.Close()
}

// Teardown is the named objects in the Java's order: the build plane, the
// sign-in containers, the mirror's containers, the lease network, then the
// mirror's volumes.
func (d *Dispatcher) Teardown() []runner.TeardownItem {
	var out, volumes []runner.TeardownItem
	out = append(out, d.a.BuildPlane.Teardown()...)
	out = append(out, d.a.SignIns.Teardown()...)
	for _, item := range d.a.NodeMirror.Teardown() {
		if item.Kind == runner.TeardownVolume {
			volumes = append(volumes, item)
		} else {
			out = append(out, item)
		}
	}
	out = append(out, d.a.Leases.Teardown()...)
	return append(out, volumes...)
}

// SuccessorNetworking is the edge area's.
func (d *Dispatcher) SuccessorNetworking(ctx context.Context) runner.SuccessorNetworking {
	return d.a.Edge.SuccessorNetworking(ctx)
}

// --- the estate ---------------------------------------------------------------------------------

func (d *Dispatcher) onEstate(e protocol.Estate, unread map[runner.LeaseID]string) {
	d.mu.Lock()
	for id, why := range unread {
		if d.unread[id] != why { // once, not with every estate
			d.log.Error(fmt.Sprintf("system-runner cannot read lease %s: %s; it makes no container for it and leaves one that runs as it is", id, why))
		}
	}
	d.unread = unread
	d.estateSeq++
	seq := d.estateSeq
	d.estate = &e
	d.estateThisSession = true
	listed := map[runner.LeaseID]bool{}
	for _, entry := range e.Leases {
		id := runner.LeaseID(entry.LeaseID)
		listed[id] = true
		d.entries[id] = entry
		d.known[id] = true
	}
	var gone []runner.LeaseID
	for id := range d.entries {
		if !listed[id] {
			delete(d.entries, id)
		}
	}
	for id := range d.known {
		if !listed[id] {
			gone = append(gone, id)
		}
	}
	d.mu.Unlock()
	if d.decommissioning.Load() {
		return
	}
	sort.Slice(gone, func(i, j int) bool { return gone[i] < gone[j] })
	// The node part first, in order with the Ack's; then every lease on its own lane.
	d.lanes.Coalesce(laneConverge, "estate", func(ctx context.Context) { d.convergeEstate(ctx, seq, gone) })
}

func (d *Dispatcher) newest(seq uint64) (protocol.Estate, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.estate == nil || seq != d.estateSeq {
		return protocol.Estate{}, false
	}
	return *d.estate, true
}

func (d *Dispatcher) convergeEstate(ctx context.Context, seq uint64, gone []runner.LeaseID) {
	e, ok := d.newest(seq)
	if !ok {
		// A newer estate came after this one was queued; its own job is behind this one.
		d.log.Debug("system-runner skipped an estate: a newer one came while it waited")
		return
	}
	d.log.Info(fmt.Sprintf("system-runner's estate: %d lease(s), %d purge(s)", len(e.Leases), len(e.Purges)))
	d.Report(false)
	if err := d.a.Leases.Estate(ctx, e); err != nil {
		d.log.Warn("system-runner could not prepare the estate: " + err.Error())
	}
	listed := make([]runner.LeaseID, 0, len(e.Leases))
	for _, entry := range e.Leases {
		listed = append(listed, runner.LeaseID(entry.LeaseID))
	}
	if err := d.a.Housekeeping.Reconcile(ctx, listed); err != nil {
		d.log.Debug("system-runner could not reconcile its own resources: " + err.Error())
	}
	d.lanes.Coalesce(laneWorkVolumes, "hold", func(ctx context.Context) {
		if err := d.a.Leases.HoldWorkVolumes(ctx, e); err != nil {
			d.log.Warn("system-runner could not hold the work volumes: " + err.Error())
		}
	})
	keys := []string{laneWorkVolumes}
	for _, id := range gone {
		d.kickOne(id)
		keys = append(keys, LeaseLane(id))
	}
	for _, id := range listed {
		d.kickOne(id)
		keys = append(keys, LeaseLane(id))
	}
	d.a.Housekeeping.HostCleanup(ctx, e.HostCleanup)
	if len(e.WarmImages) > 0 {
		images := slices.Clone(e.WarmImages)
		d.lanes.Coalesce(laneWarm, "warm", func(ctx context.Context) { d.a.Leases.Warm(ctx, images) })
	}
	// The purge waits for exactly this estate's leases, on a lane of its own:
	// a volume goes only once the lease that used it was torn down.
	barrier := d.lanes.Barrier(keys)
	go func() {
		select {
		case <-barrier:
		case <-ctx.Done():
			return
		}
		if len(e.Purges) > 0 {
			d.mu.Lock()
			d.purgeReady = append(d.purgeReady, readyEstate{seq: seq, estate: e})
			d.mu.Unlock()
		}
		d.lanes.Coalesce(lanePurge, "purge", d.purge)
	}()
}

// readyEstate is an estate whose leases' lanes all drained.
type readyEstate struct {
	seq    uint64
	estate protocol.Estate
}

// purge runs on the purge lane: every ready estate's purges the newest estate
// still asks for. Java purges on every estate, in order; here an estate's
// purge waits for its leases, and a newer estate often arrives meanwhile on a
// busy node, so a purge is never dropped for being older (see purgesDue).
func (d *Dispatcher) purge(ctx context.Context) {
	d.mu.Lock()
	ready := d.purgeReady
	d.purgeReady = nil
	var newest protocol.Estate
	have := d.estate != nil
	if have {
		newest = *d.estate
	}
	seq := d.estateSeq
	d.mu.Unlock()
	if have {
		for _, job := range purgesDue(ready, newest, seq) {
			if err := d.a.Housekeeping.Purge(ctx, job); err != nil {
				d.log.Warn("system-runner could not purge: " + err.Error())
			}
		}
	}
	d.Report(true)
}

// purgesDue is the purges to make, as estates for Housekeeping.Purge, from the
// estates whose leases converged (ready, oldest first) and the newest estate
// (newestSeq). A volume is purged only when the newest estate still lists it
// in its purges, and it is never removed while a RUNNING lease of the newest
// estate mounts it: each job carries the newest estate's leases. A volume is
// decided by the newest ready estate that asks for it, whose converged leases
// are the latest view of what runs, so each job also carries that estate's
// leases: one a RUNNING lease of it mounts is kept, and comes back when a
// later estate that ended that lease has converged. A volume every later
// estate still asks for is therefore purged at the first ready estate where no
// lease mounts it, and the newest estate's own purge, once it is ready, is its
// purges whole, as Java's.
func purgesDue(ready []readyEstate, newest protocol.Estate, newestSeq uint64) []protocol.Estate {
	asked := map[string]bool{}
	for _, v := range newest.Purges {
		asked[v] = true
	}
	claimed := map[string]bool{}
	var jobs []protocol.Estate
	for i := len(ready) - 1; i >= 0; i-- {
		r := ready[i]
		if r.seq > newestSeq {
			continue
		}
		var volumes []string
		for _, v := range r.estate.Purges {
			if asked[v] && !claimed[v] {
				claimed[v] = true
				volumes = append(volumes, v)
			}
		}
		if len(volumes) == 0 {
			continue
		}
		job := newest
		job.Purges = volumes
		if r.seq != newestSeq {
			job.Leases = append(slices.Clone(newest.Leases), r.estate.Leases...)
		}
		jobs = append(jobs, job)
	}
	return jobs
}

// Kick converges ids again from the newest estate, each on its own lane; no
// ids is every lease of the newest estate. Never blocks.
func (d *Dispatcher) Kick(ids ...runner.LeaseID) {
	if len(ids) == 0 {
		d.mu.Lock()
		for id := range d.entries {
			ids = append(ids, id)
		}
		d.mu.Unlock()
	}
	for _, id := range ids {
		d.kickOne(id)
	}
}

func (d *Dispatcher) kickOne(id runner.LeaseID) {
	if d.decommissioning.Load() || d.closing.Load() {
		return
	}
	d.mu.Lock()
	_, unread := d.unread[id]
	d.mu.Unlock()
	if unread {
		return
	}
	d.lanes.Coalesce(LeaseLane(id), "converge", func(ctx context.Context) { d.convergeLease(ctx, id) })
}

// convergeLease runs on lease/<id>: the newest entry, or the removal when the
// newest estate no longer lists it. Nothing at all before an estate came on
// this connection (qits-4383): a new process lists no lease yet, so a kick
// then (an exec's cancel, a pull that settled) would remove a running one; and
// a lost connection's estate may hand out leases the server gave away.
func (d *Dispatcher) convergeLease(ctx context.Context, id runner.LeaseID) {
	d.mu.Lock()
	if !d.estateThisSession {
		d.mu.Unlock()
		d.log.Debug(fmt.Sprintf("system-runner leaves lease %s as it is until an estate comes on this connection", id))
		return
	}
	if _, unread := d.unread[id]; unread {
		d.mu.Unlock()
		return // neither made nor ended (qits-4809); the look says what there is of it
	}
	entry, listed := d.entries[id]
	images := d.ack.SlotImages
	d.mu.Unlock()
	var outcome leases.Outcome
	if listed {
		outcome = d.a.Leases.Converge(ctx, entry, images)
	} else {
		outcome = d.a.Leases.Remove(ctx, id)
	}
	d.mu.Lock()
	if listed {
		d.outcomes[id] = outcome
	} else {
		delete(d.outcomes, id)
		delete(d.known, id)
	}
	d.convergences++
	d.settled[id] = d.convergences
	s := d.sess
	d.mu.Unlock()
	if s != nil {
		held := slices.Contains(s.Held(), id)
		if outcome.Running && !held {
			s.Taken(id)
		} else if !outcome.Running && !outcome.Silent && held { // else the look decides (qits-4383)
			s.Released(id)
		}
	}
	d.Report(false)
}

// --- the inventory ------------------------------------------------------------------------------

// Report sends the inventory soon on its own lane, forced or only on change.
func (d *Dispatcher) Report(force bool) {
	slot := "look"
	if force {
		slot = "look-forced"
	}
	d.lanes.Coalesce(laneReport, slot, func(ctx context.Context) { d.sendInventory(ctx, force) })
}

// Inventory assembles the inventory now; false when it must not be sent (the
// listing failed). Java: SystemRunnerDomain.sendInventory.
func (d *Dispatcher) Inventory(ctx context.Context) (protocol.Inventory, bool) {
	look, ok := d.look(ctx)
	if !ok {
		return protocol.Inventory{}, false
	}
	return d.inventoryOf(ctx, look), true
}

// listing is a look, and the convergences counted when it began: a lease
// whose lane worked since may be missing from it, or be there as it was before.
// noEstate is that no estate had come when it began: the leases area judged
// its containers without one, so an exit it read is not one the estate
// confirmed, even when the first estate comes before the report is built
// (qits-4294 second review, N4).
type listing struct {
	leases.Look
	began    uint64
	noEstate bool
}

func (d *Dispatcher) look(ctx context.Context) (listing, bool) {
	d.mu.Lock()
	began := d.convergences
	noEstate := d.estate == nil
	d.mu.Unlock()
	look, err := d.a.Leases.Look(ctx)
	if err != nil {
		d.log.Debug("system-runner could not look at its leases: " + err.Error())
		return listing{}, false
	}
	return listing{Look: look, began: began, noEstate: noEstate}, true
}

// busy reports whether lease id's lane works now, or ended a convergence
// after a look that began at began: what the look says of it, or that it
// lacks it, may be from before (qits-4383). Under d.mu.
func (d *Dispatcher) busy(id runner.LeaseID, began uint64) bool {
	return d.lanes.Pending(LeaseLane(id)) || d.settled[id] > began
}

// The details of a STARTING lease that has nothing better to say (qits-4383):
// qits-system fails a lease it granted 10 minutes ago, and quarantines the
// node, when a report gives no reason for the wait; and a report without one
// wipes the reason it stored before.
const (
	beingMade   = "its container is being made"
	notStarted  = "its container is not started yet"
	noContainer = "it has no container yet"
)

// startingWhy is why lease id is STARTING: what its last convergence said
// when that was STARTING too, else what is known here. Never nil. Under d.mu.
func (d *Dispatcher) startingWhy(id runner.LeaseID, began uint64, otherwise string) *string {
	if o, ok := d.outcomes[id]; ok && o.State == protocol.LeaseStarting && o.Detail != nil {
		return o.Detail
	}
	if d.busy(id, began) {
		return protocol.Ptr(beingMade)
	}
	return protocol.Ptr(otherwise)
}

// releaseGone releases the slot of every held lease docker no longer reports
// running: one that exited by itself, or one the reconcile removed. A lease
// whose container docker did not answer an inspect of is reported RUNNING or
// STARTING as last known (qits-4383) and keeps its slot, as does one whose
// lease lane has work or ended a convergence after the look began: that
// convergence decides. Java: SystemRunnerDomain.look.
func (d *Dispatcher) releaseGone(look leases.Look, began uint64) {
	d.mu.Lock()
	s := d.sess
	d.mu.Unlock()
	if s == nil {
		return
	}
	running := map[string]bool{}
	for _, r := range look.Leases {
		if r.State == protocol.LeaseRunning || r.State == protocol.LeaseStarting {
			running[r.LeaseID] = true
		}
	}
	for _, id := range s.Held() {
		if running[string(id)] || d.lanes.Pending(LeaseLane(id)) {
			continue
		}
		d.mu.Lock()
		later := d.settled[id] > began
		d.mu.Unlock()
		if !later {
			s.Released(id)
		}
	}
	d.pruneSettled(s, began)
}

// pruneSettled forgets the settled mark of every lease that ended: neither
// held, listed nor known, with no lane work, whose last convergence ended
// before this look began. The guard above reads the mark only for a held
// lease, a lease becomes held only by a convergence, which writes a mark later
// than any look already running, and a mark later than began is kept; so no
// look that needs a mark loses it.
func (d *Dispatcher) pruneSettled(s runner.Session, began uint64) {
	held := map[runner.LeaseID]bool{}
	for _, id := range s.Held() {
		held[id] = true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for id, at := range d.settled {
		if at > began || held[id] || d.known[id] {
			continue
		}
		if _, listed := d.entries[id]; listed || d.lanes.Pending(LeaseLane(id)) {
			continue
		}
		delete(d.settled, id)
	}
}

// noEstateYet is why an exited container is STARTING before the first estate.
const noEstateYet = "its container has exited; the estate is to say whether its lease is over"

// unreadable is the detail of a lease whose entry the codec refuses (qits-4809).
func unreadable(why string) *string { return protocol.Ptr("its runner cannot read it: " + why) }

func (d *Dispatcher) inventoryOf(ctx context.Context, look listing) protocol.Inventory {
	reports := d.a.Facts.Enrich(ctx, slices.Clone(look.Leases))
	d.mu.Lock()
	noEstate := look.noEstate
	seen := map[string]bool{}
	for i := range reports {
		id := runner.LeaseID(reports[i].LeaseID)
		seen[reports[i].LeaseID] = true
		o, ok := d.outcomes[id]
		if noEstate && reports[i].State == protocol.LeaseExited {
			// qits-4383: the runner before this one may have stopped it to
			// replace it, and qits-system takes an exit as final; the estate says
			reports[i].State, reports[i].ExitCode, reports[i].OOMKilled = protocol.LeaseStarting, nil, nil
			reports[i].Detail = protocol.Ptr(noEstateYet)
		}
		why, unread := d.unread[id]
		switch {
		case unread:
			// what runs runs on and an exit is one; nobody starts one that is made and not started
			if reports[i].State == protocol.LeaseStarting && !noEstate && !d.busy(id, look.began) {
				reports[i].State, reports[i].Detail = protocol.LeaseFailed, unreadable(why)
			}
		case ok && o.Failed:
			reports[i].State = protocol.LeaseFailed
			reports[i].Detail = o.Detail
		case reports[i].State == protocol.LeaseStarting && (reports[i].Detail == nil ||
			ok && o.State == protocol.LeaseStarting && o.Detail != nil):
			// said for a container that is made and not started too (qits-4383):
			// a wait always says why
			reports[i].Detail = d.startingWhy(id, look.began, notStarted)
		}
	}
	for id, entry := range d.entries {
		if seen[string(id)] {
			continue
		}
		o, converged := d.outcomes[id]
		r := protocol.LeaseReport{LeaseID: string(id), SpecHash: entry.SpecHash}
		why, unread := d.unread[id]
		switch {
		case unread && !d.busy(id, look.began):
			// FAILED ends the wait for it at any version of qits-system
			r.State, r.Detail = protocol.LeaseFailed, unreadable(why)
		case !unread && converged && o.Failed:
			r.State, r.Detail = protocol.LeaseFailed, o.Detail
		case entry.Desired == protocol.DesiredRunning:
			r.State, r.Detail = protocol.LeaseStarting, d.startingWhy(id, look.began, noContainer)
		case converged && o.State == protocol.LeaseEnded:
			// qits-4294 second review, N3: its end was converged, and an
			// ENDED entry makes nothing; converged again (every estate
			// converges every listed lease) it is still over
			r.State = protocol.LeaseEnded
		case d.busy(id, look.began):
			// qits-4383: ended while its container is made, which this look
			// may have missed; ENDED would give its memory and volume away
			r.State, r.Detail = protocol.LeaseStarting, protocol.Ptr(beingMade)
		default:
			r.State = protocol.LeaseEnded
		}
		reports = append(reports, r)
	}
	for id := range d.known {
		if _, listed := d.entries[id]; listed || seen[string(id)] || !d.busy(id, look.began) {
			continue
		}
		// the same for one the estate no longer lists: missing reads as ended too
		reports = append(reports, protocol.LeaseReport{LeaseID: string(id), State: protocol.LeaseStarting,
			Detail: protocol.Ptr(beingMade)})
	}
	d.mu.Unlock()
	sort.Slice(reports, func(i, j int) bool { return reports[i].LeaseID < reports[j].LeaseID })
	volumes := look.Volumes
	if volumes == nil {
		volumes = []string{}
	}
	if reports == nil {
		reports = []protocol.LeaseReport{}
	}
	return protocol.Inventory{Leases: reports, Volumes: volumes, Node: d.a.Facts.NodeMemory(ctx)}
}

func (d *Dispatcher) sendInventory(ctx context.Context, force bool) {
	d.mu.Lock()
	live := d.live
	d.mu.Unlock()
	if !live || d.decommissioning.Load() {
		return
	}
	look, ok := d.look(ctx)
	if !ok {
		return
	}
	d.releaseGone(look.Look, look.began)
	inv := d.inventoryOf(ctx, look)
	data, err := protocol.Encode(inv)
	if err != nil {
		d.log.Warn("system-runner could not encode its inventory: " + err.Error())
		return
	}
	d.mu.Lock()
	same := bytes.Equal(data, d.lastInventory)
	d.mu.Unlock()
	if same && !force {
		return
	}
	if err := d.session().Send(ctx, inv); err != nil {
		return
	}
	d.mu.Lock()
	d.lastInventory = data
	d.mu.Unlock()
}

// --- the ticks ----------------------------------------------------------------------------------

func (d *Dispatcher) startTicks() {
	d.mu.Lock()
	if d.ticking {
		d.mu.Unlock()
		return
	}
	d.ticking = true
	d.mu.Unlock()
	if d.timing.LookEvery > 0 {
		go d.every(d.timing.LookEvery, func() { d.Report(false) })
	}
	if d.timing.UsageEvery > 0 {
		go d.every(d.timing.UsageEvery, func() {
			d.lanes.Coalesce(laneUsage, "usage", func(ctx context.Context) {
				d.mu.Lock()
				live := d.live
				d.mu.Unlock()
				if !live {
					return
				}
				if u := d.a.Housekeeping.Usage(ctx); u != nil {
					_ = d.session().Send(ctx, *u)
				}
			})
		})
	}
}

func (d *Dispatcher) every(period time.Duration, fn func()) {
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		select {
		case <-d.stopTicks:
			return
		case <-t.C:
			fn()
		}
	}
}

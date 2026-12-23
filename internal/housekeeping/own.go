package housekeeping

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// OwnResources is what on the node is this runner's, and the one sweep over
// it. Java: the toolkit's OwnResources.
//
// Its own label, and only its own: a listing is an exact
// label=qits.system.runner=<runnerId> filter (never name=, a substring match,
// never the bare label, another runner's), and a removal is of an id that
// listing just answered. It never removes a volume. The listings go through
// the runner's docker, so "could not list" never reads as "nothing is there".
type OwnResources struct {
	runnerID string
	docker   *runner.Docker
	log      *slog.Logger
}

// ListingFailed is a listing docker did not answer, never read as an empty one.
type ListingFailed struct{ Message string }

func (e *ListingFailed) Error() string { return e.Message }

// NewOwnResources is runnerID's resources on d.
func NewOwnResources(runnerID string, d *runner.Docker, log *slog.Logger) *OwnResources {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &OwnResources{runnerID: runnerID, docker: d, log: log}
}

// Labels is the labels a workload of workID carries, container and volume
// alike: they go in the driver's own-namespace labels argument, never in a
// spec's extra labels.
func (o *OwnResources) Labels(workID string) (map[string]string, error) {
	if _, err := docker.RequireContainerName(workID); err != nil {
		return nil, fmt.Errorf("Invalid work item id: '%s'", workID)
	}
	return map[string]string{identity.OwnerLabel(): o.runnerID, identity.WorkLabel(): workID}, nil
}

// ownerFilter is label=<labelRoot>=<runnerId>, the exact ownership filter.
func (o *OwnResources) ownerFilter() string {
	return docker.LabelFilter(identity.OwnerLabel(), o.runnerID)
}

// Containers is every container carrying the owner label, running or not.
func (o *OwnResources) Containers(ctx context.Context) ([]string, error) {
	argv, err := o.docker.Argv.PsAllQuiet([]string{o.ownerFilter()})
	if err != nil {
		return nil, err
	}
	return o.list(ctx, argv, "containers")
}

// Volumes is every volume carrying the owner label, by name.
func (o *OwnResources) Volumes(ctx context.Context) ([]string, error) {
	return o.list(ctx, o.docker.Argv.VolumeLsByLabels(map[string]string{identity.OwnerLabel(): o.runnerID}), "volumes")
}

// Reconcile removes every own container whose work item is not in keep; how
// many went. The candidates are listed first, the kept after (qits-1233), so a
// container a concurrent launch makes for a kept item is never a candidate the
// kept listing missed. A kept item whose containers cannot be listed keeps the
// whole pass from removing anything. Volumes are never touched.
func (o *OwnResources) Reconcile(ctx context.Context, keep []string) int {
	own, err := o.Containers(ctx)
	if err != nil {
		o.log.Warn(err.Error())
		return 0
	}
	kept := map[string]bool{}
	for _, work := range keep {
		if _, err := docker.RequireContainerName(work); err != nil {
			o.log.Warn(fmt.Sprintf("%s ignored a work item it cannot name: %s", identity.LogName, work))
			continue
		}
		argv, err := o.docker.Argv.PsAllQuiet([]string{o.ownerFilter(), docker.LabelFilter(identity.WorkLabel(), work)})
		if err != nil {
			continue
		}
		ids, err := o.list(ctx, argv, "containers of "+work)
		if err != nil {
			o.log.Warn(err.Error() + "; reconciling nothing this time")
			return 0
		}
		for _, id := range ids {
			kept[id] = true
		}
	}
	removed := 0
	for _, id := range own {
		if kept[id] {
			continue
		}
		argv, err := o.docker.Argv.Rm(id)
		if err != nil {
			o.log.Warn(fmt.Sprintf("%s ignored a line docker ps answered: %s", identity.LogName, id))
			continue
		}
		if gone := o.docker.Run(ctx, argv); gone.OK() {
			removed++
		} else {
			o.log.Warn(fmt.Sprintf("%s could not remove its container %s: %s", identity.LogName, id, gone.Detail()))
		}
	}
	if removed > 0 {
		o.log.Info(fmt.Sprintf("%s removed %d container(s) outside its keep set", identity.LogName, removed))
	}
	if len(kept) > 0 {
		o.log.Info(fmt.Sprintf("%s kept %d container(s) of %d work item(s)", identity.LogName, len(kept), len(keep)))
	}
	return removed
}

// lastWordsChars is how much of a container's last output is logged before it goes.
const lastWordsChars = 16_384

// lastWords logs a container's output before its removal destroys the only copy.
func (o *OwnResources) lastWords(ctx context.Context, id, what string) {
	argv, err := o.docker.Argv.LogsTail(id, 200)
	if err != nil {
		return
	}
	tail := o.docker.Run(ctx, argv)
	text := strings.TrimSpace(tail.Stdout + tail.Stderr)
	if r := []rune(text); len(r) > lastWordsChars {
		text = string(r[len(r)-lastWordsChars:])
	}
	if text != "" {
		o.log.Info(fmt.Sprintf("%s removes %s%s, whose last output was:\n%s", identity.LogName, id, what, text))
	}
}

func (o *OwnResources) list(ctx context.Context, argv []string, what string) ([]string, error) {
	listed := o.docker.Run(ctx, argv)
	if !listed.OK() {
		return nil, &ListingFailed{Message: fmt.Sprintf("%s could not list runner %s's %s: %s",
			identity.LogName, o.runnerID, what, listed.Detail())}
	}
	return strings.Fields(listed.Stdout), nil
}

// --- the estate's reconcile: leftovers by label (qits-4383, qits-4386) -------------------------

// StrayAfter is how long a container of this runner's that belongs to no lease
// is left alone: the helpers carry the owner label too, and one may work on
// past docker's deadline, as a purge of a large checkout does. Past this (and
// always past twice the docker deadline) it is taken as stuck and removed.
const StrayAfter = 10 * time.Minute

// leftovers is the estate's reconcile, on the area's own goroutine: the
// containers of leases the newest estate does not list are handed to their
// own lanes (Kick, which removes an unlisted lease through Leases.Remove, in
// order with its other work); and the runner's containers of no lease (helper
// leftovers) are removed once seen for StrayAfter.
type leftovers struct {
	own      *OwnResources
	docker   *runner.Docker
	log      *slog.Logger
	now      func() time.Time
	kick     func(ids ...runner.LeaseID)
	stopped  func() bool
	strayFor time.Duration

	mu      sync.Mutex
	pending []runner.LeaseID
	queued  bool
	running bool
	strays  map[string]time.Time
	// idle is closed while no sweep runs (tests wait on it).
	idle chan struct{}
}

func newLeftovers(own *OwnResources, d *runner.Docker, log *slog.Logger, now func() time.Time,
	kick func(ids ...runner.LeaseID), stopped func() bool) *leftovers {
	stray := StrayAfter
	if twice := 2 * d.Deadline; twice > stray {
		stray = twice
	}
	idle := make(chan struct{})
	close(idle)
	return &leftovers{own: own, docker: d, log: log, now: now, kick: kick, stopped: stopped,
		strayFor: stray, strays: map[string]time.Time{}, idle: idle}
}

// request records the newest listed set and runs a sweep soon: coalesced, so
// any number of estates while one runs leave one more, with the newest list.
func (l *leftovers) request(ctx context.Context, listed []runner.LeaseID) {
	l.mu.Lock()
	l.pending = append([]runner.LeaseID(nil), listed...)
	l.queued = true
	if l.running {
		l.mu.Unlock()
		return
	}
	l.running = true
	l.idle = make(chan struct{})
	l.mu.Unlock()
	go l.loop(ctx)
}

func (l *leftovers) loop(ctx context.Context) {
	for {
		l.mu.Lock()
		if !l.queued || ctx.Err() != nil || l.stopped() {
			l.running = false
			l.queued = false
			close(l.idle)
			l.mu.Unlock()
			return
		}
		listed := l.pending
		l.queued = false
		l.mu.Unlock()
		l.sweep(ctx, listed)
	}
}

// wait blocks until no sweep runs (tests).
func (l *leftovers) wait() {
	l.mu.Lock()
	idle := l.idle
	l.mu.Unlock()
	<-idle
}

// sweep is one look: `docker ps -a --filter label=qits.system.runner=<id>
// --format {{.ID}}|{{.Label "qits.system.runner.lease"}}|{{.Label "qits.system.runner.keeper"}}`.
// A standing container of the runner's (the keeper label, qits-5028) belongs
// to no lease and is no leftover: it is never removed here.
func (l *leftovers) sweep(ctx context.Context, listed []runner.LeaseID) {
	defer func() {
		if r := recover(); r != nil {
			l.log.Warn(fmt.Sprintf("system-runner removes no other leftover this time: %v", r))
		}
	}()
	argv, err := l.docker.Argv.PsFiltered(true, []string{l.own.ownerFilter()},
		`{{.ID}}|{{.Label "`+identity.WorkLabel()+`"}}|{{.Label "`+identity.KeeperLabel()+`"}}`)
	if err != nil {
		return
	}
	seen := l.docker.Run(ctx, argv)
	if !seen.OK() {
		l.log.Warn("system-runner removes no other leftover this time: could not list its containers: " + seen.Detail())
		return
	}
	keep := map[runner.LeaseID]bool{}
	for _, id := range listed {
		keep[id] = true
	}
	unlisted := map[runner.LeaseID]bool{}
	var outside []string
	for _, line := range lines(seen.Stdout) {
		fields := strings.Split(line, "|")
		id, lease, keeper := strings.TrimSpace(fields[0]), "", ""
		if len(fields) > 1 {
			lease = strings.TrimSpace(fields[1])
		}
		if len(fields) > 2 {
			keeper = strings.TrimSpace(fields[2])
		}
		if id == "" || (keeper != "" && keeper != "<no value>") {
			continue
		}
		if lease == "" || lease == "<no value>" {
			outside = append(outside, id)
			continue
		}
		if !keep[runner.LeaseID(lease)] {
			unlisted[runner.LeaseID(lease)] = true
		}
	}
	if len(unlisted) > 0 && l.kick != nil {
		ids := make([]runner.LeaseID, 0, len(unlisted))
		for id := range unlisted {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		l.kick(ids...)
	}
	l.removeStrays(ctx, outside)
}

// removeStrays removes the containers of no lease seen for longer than strayFor.
func (l *leftovers) removeStrays(ctx context.Context, now []string) {
	l.mu.Lock()
	present := map[string]bool{}
	for _, id := range now {
		present[id] = true
	}
	for id := range l.strays {
		if !present[id] {
			delete(l.strays, id)
		}
	}
	var due []string
	at := l.now()
	for _, id := range now {
		since, ok := l.strays[id]
		if !ok {
			l.strays[id] = at
			continue
		}
		if at.Sub(since) > l.strayFor {
			due = append(due, id)
		}
	}
	l.mu.Unlock()
	for _, id := range due {
		if l.stopped() || ctx.Err() != nil {
			return
		}
		l.remove(ctx, id)
	}
}

func (l *leftovers) remove(ctx context.Context, id string) {
	argv, err := l.docker.Argv.RmReferences([]string{id})
	if err != nil {
		return
	}
	l.own.lastWords(ctx, id, ", which belongs to no lease")
	gone := l.docker.Run(ctx, argv)
	switch {
	case gone.OK():
		l.log.Info(fmt.Sprintf("system-runner removed container %s, which belongs to no lease", id))
		l.mu.Lock()
		delete(l.strays, id)
		l.mu.Unlock()
	case !runner.Absent(gone.Detail()):
		l.log.Warn(fmt.Sprintf("system-runner could not remove container %s, which belongs to no lease: %s", id, gone.Detail()))
	}
}

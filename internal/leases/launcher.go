package leases

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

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

const (
	// ShrinkQuickTries is how many tries of a held shrink follow each other
	// within seconds; later ones come at the look's 15 s (qits-4348).
	ShrinkQuickTries = 3
	// ShrinkWarnAttempt is the attempt at a held shrink that is warned of.
	ShrinkWarnAttempt = ShrinkQuickTries + 4
	// ShrinkWarnAfter is how long a shrink may wait for running commands alone before that is warned of too.
	ShrinkWarnAfter = 10 * time.Minute
	// ShrinkRetryQuick is the pause before a quick try of a held shrink.
	ShrinkRetryQuick = 2500 * time.Millisecond
	// SilentMax is how long docker may leave a lease without a container
	// unmade, or its container unstarted, while it answers that this is so (qits-4383).
	SilentMax = 30 * time.Minute
	// UnreadMax is how long a preparer that cannot be looked into is kept
	// (qits-4734): nothing can run in one that is broken, so it is then replaced.
	UnreadMax = 5 * time.Minute
	// UnansweredMax is how long a kept preparer is kept while docker answers
	// no look into it at all (qits-4294 second review, N7). The looks get
	// longer each time one times out, up to execs.LookDeadlineMax, so a docker
	// that is merely slow answers one long before this and the preparer is
	// replaced only when nothing runs in it. One that answers no look of two
	// minutes for an hour cannot start a release step in the preparer either,
	// and every release request of the node waits for its new image meanwhile.
	UnansweredMax = time.Hour
	// UnansweredWarn is when that is warned of, once.
	UnansweredWarn = 15 * time.Minute
)

// ShrinkCheck sets a container's smaller memory limit once it may (LeaseExecs, qits-4348).
type ShrinkCheck interface {
	Look(ctx context.Context, leaseID, container string, wanted int64, kept, clear bool) execs.Look
	Set(leaseID string, look execs.Look, set func()) *execs.ShrinkWait
	// WhenIdle runs act while no command runs in container and none starts,
	// else answers why not (qits-4734).
	WhenIdle(ctx context.Context, leaseID, container string, act func()) *execs.ShrinkWait
}

// keptPreparer is a preparer whose old container keeps running although the
// estate names another spec (qits-4734), and since when it could not be
// looked into (zero: it could).
type keptPreparer struct {
	unread time.Time
	// looked is when it was last looked into: the time up to a look docker
	// did not answer is not counted as unread (qits-4294 review, 13).
	looked time.Time
	// silentSince is since when docker has answered no look into it at all,
	// zero while it answers; warned: that was warned of (qits-4294 second
	// review, N7).
	silentSince time.Time
	warned      bool
	// busy: its new image is here, and it is kept for its commands alone.
	busy bool
}

type appliedMemory struct {
	generation int64
	bytes      int64
}

type heldShrink struct {
	since  time.Time
	tries  int
	faults int
	warned bool
}

type foundContainer struct {
	id    string
	since time.Time
}

// Launcher brings one lease at a time to its entry. Java: LeaseLauncher.
//
// The Java holds the domain's converge lock around every convergence, so one
// lease's slow docker call held every other lease up. Here a convergence holds
// nothing but its own lease's lane: the per-lease records below are kept under
// one short mutex, never held across a docker call.
type Launcher struct {
	targetID    string
	docker      *runner.Docker
	names       names.Names
	volumes     *volumes.Volumes
	containers  *containers.Containers
	pulls       *pulls.Pulls
	network     *Network
	releaseWork *volumes.ReleaseWork
	sessions    *projectSessions
	userns      *slots.UserNamespaceProfile
	deps        Deps
	shrink      ShrinkCheck
	probeImage  func() string
	now         func() time.Time
	log         *slog.Logger
	// quick is told a lease whose shrink was just held and is to be tried again within seconds.
	quick func(leaseID string)

	mu             sync.Mutex
	awaitingMirror map[string]bool
	applied        map[string]appliedMemory
	held           map[string]heldShrink
	retry          map[string]bool
	silentSince    map[string]time.Time
	unstarted      map[string][]string
	found          map[string]foundContainer
	// replacing is the leases whose container is being replaced, each with
	// the id of the container that goes (qits-4294 second review, N1): a mark
	// holds for that container alone, never for the one made in its place.
	replacing map[string]string
	kept      map[string]keptPreparer

	// marks keeps replacing across a restart (qits-4383): a container this
	// process stopped to replace it, cut off before its removal, is not its
	// lease's exit to the next one either. No path: kept in memory alone.
	marks   statefile.File
	marksMu sync.Mutex

	// heldKey reports whether the latest estate holds a work key (qits-4383).
	heldKey func(key string) bool

	// turns is who may make a container now (qits-4383); waitsSince is since
	// when a lease waits for its turn.
	turns      *Turns
	waitsSince map[string]time.Time
}

// ReplacingFile is the state file that keeps the leases whose container is
// being replaced (qits-4383), one `<lease id>@<container id>` a line: the
// container that goes (qits-4294 second review, N1). A line of a lease id
// alone, as the runners before wrote, names no container and is dropped: it
// could be a mark a Java runner long since finished, and honouring it would
// remove the healthy container made in its place. The `@` keeps a runner of
// that older format from reading these lines as lease ids: it drops them.
const ReplacingFile = "lease-replacements"

// loadReplacing takes over the marks a runner before this one left: only
// those that name the container that goes.
func (l *Launcher) loadReplacing() {
	text, ok := l.marks.Read()
	if !ok || l.marks.Path == "" {
		return
	}
	l.mu.Lock()
	dropped := 0
	for _, line := range strings.Fields(text) {
		leaseID, containerID, ok := strings.Cut(line, "@")
		if _, err := l.names.Container(leaseID); err != nil || !ok || !containerIDLike(containerID) {
			dropped++
			continue
		}
		l.replacing[leaseID] = containerID
	}
	l.mu.Unlock()
	if dropped > 0 {
		l.log.Info(fmt.Sprintf("system-runner drops %d mark(s) of %s that name no container", dropped, ReplacingFile))
		l.saveReplacing()
	}
}

// containerIDLike reports whether s can be docker's id of a container: hex,
// or the fakes' words, never a separator of the file.
func containerIDLike(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// sameContainer reports whether two of docker's ids name the same container:
// a listing's id may be the 12-character short form of an inspect's.
func sameContainer(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	return len(a) >= 12 && strings.HasPrefix(b, a)
}

// saveReplacing writes the marks; a failure is logged, never the lease's.
func (l *Launcher) saveReplacing() {
	if l.marks.Path == "" {
		return
	}
	l.marksMu.Lock()
	defer l.marksMu.Unlock()
	l.mu.Lock()
	ids := make([]string, 0, len(l.replacing))
	for id, containerID := range l.replacing {
		ids = append(ids, id+"@"+containerID)
	}
	l.mu.Unlock()
	sort.Strings(ids)
	var err error
	if len(ids) == 0 {
		err = l.marks.Remove()
	} else {
		err = l.marks.Write(strings.Join(ids, "\n"))
	}
	if err != nil {
		l.log.Warn("system-runner could not keep which leases it replaces: " + err.Error())
	}
}

func outcome(state protocol.LeaseState, detail string, silent bool) Outcome {
	o := Outcome{State: state, Running: state == protocol.LeaseRunning, Failed: state == protocol.LeaseFailed, Silent: silent}
	if detail != "" {
		o.Detail = &detail
	}
	return o
}

func of(state protocol.LeaseState) Outcome { return outcome(state, "", false) }

func starting(detail string) Outcome { return outcome(protocol.LeaseStarting, detail, false) }

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// WorkVolumeOf is the volume a lease's /workspace is: the adopted one when it
// takes one over, the release work volume for the preparer, else its derived
// work volume, else "" (a type without one).
func (l *Launcher) WorkVolumeOf(entry protocol.LeaseEntry) (string, error) {
	if entry.Adopt != nil {
		return deref(entry.Adopt.Volume), nil
	}
	policy := slots.For(entry)
	if policy == nil {
		return "", fmt.Errorf("unknown slot type %s", entry.SlotType)
	}
	if policy.Preparer() {
		return l.releaseWork.Volume(), nil
	}
	if !policy.WorkVolume {
		return "", nil
	}
	return l.volumes.Work(deref(entry.WorkVolume))
}

// MirrorWaited reports whether a create waited for the node mirror's git
// since the last ask, which clears it (qits-4030).
func (l *Launcher) MirrorWaited() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	any := len(l.awaitingMirror) > 0
	l.awaitingMirror = map[string]bool{}
	return any
}

// MemoryGeneration is the memory generation a lease's container has
// limitBytes as (qits-3983): the recorded one when its memory is that limit, else nil.
func (l *Launcher) MemoryGeneration(leaseID string, limitBytes *int64) *int64 {
	if limitBytes == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.applied[leaseID]
	if !ok || a.bytes != *limitBytes {
		return nil
	}
	g := a.generation
	return &g
}

// Retain forgets every record of the leases not in running (qits-3983).
func (l *Launcher) Retain(running map[string]bool) {
	l.mu.Lock()
	marked := len(l.replacing)
	defer func() {
		forgot := len(l.replacing) != marked
		l.mu.Unlock()
		if forgot {
			l.saveReplacing()
		}
	}()
	for _, m := range []map[string]bool{l.awaitingMirror, l.retry} {
		for id := range m {
			if !running[id] {
				delete(m, id)
			}
		}
	}
	for id := range l.replacing {
		if !running[id] {
			delete(l.replacing, id)
		}
	}
	for id := range l.applied {
		if !running[id] {
			delete(l.applied, id)
		}
	}
	for id := range l.held {
		if !running[id] {
			delete(l.held, id)
		}
	}
	for id := range l.silentSince {
		if !running[id] {
			delete(l.silentSince, id)
		}
	}
	for id := range l.waitsSince {
		if !running[id] {
			delete(l.waitsSince, id)
		}
	}
	for id := range l.unstarted {
		if !running[id] {
			delete(l.unstarted, id)
		}
	}
	for id := range l.found {
		if !running[id] {
			delete(l.found, id)
		}
	}
	for id := range l.kept {
		if !running[id] {
			delete(l.kept, id)
		}
	}
}

// Kept reports whether the lease's old container still runs in the place of
// a new one (qits-4734): a command's end may let it be replaced.
func (l *Launcher) Kept(leaseID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.kept[leaseID]
	return ok
}

// KeptBusy is the leases of Kept whose new image is here, so that only their
// commands keep the old container.
func (l *Launcher) KeptBusy() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for id, k := range l.kept {
		if k.busy {
			out = append(out, id)
		}
	}
	return out
}

// changes tells the listings that the lease's container is made, started,
// replaced or removed now, until the returned func is called (qits-4383):
// what a listing reads of it meanwhile may be the middle of the change.
func (l *Launcher) changes(leaseID string) func() {
	l.containers.Changing(leaseID)
	var once sync.Once
	return func() { once.Do(func() { l.containers.Settled(leaseID) }) }
}

// Replaces reports whether entry asks for another container than seen: when
// that one has exited, it was stopped to be replaced, maybe by the runner
// before this one, and its exit is not the lease's (qits-4383). Java:
// LeaseLauncher.replaces.
func (l *Launcher) Replaces(entry protocol.LeaseEntry, seen containers.Seen) bool {
	if entry.Desired != protocol.DesiredRunning || entry.Spec == nil {
		return false
	}
	policy := slots.For(entry)
	if policy == nil {
		return false // nor would it be replaced: the entry fails
	}
	workVolume, err := l.WorkVolumeOf(entry)
	if err != nil {
		return false
	}
	return deref(entry.SpecHash) != seen.SpecHash || l.mountsOf(entry, policy, workVolume) != seen.Mounts ||
		entry.Generation != seen.Generation
}

// mountsOf is the mounts label of entry's container. qits-3510: the spec's
// mount policy is in it too, only when it has one; so is the session volume of
// its project (qits-4739).
func (l *Launcher) mountsOf(entry protocol.LeaseEntry, policy *slots.Policy, workVolume string) string {
	shape := volumes.Shape{Type: policy.Type, Preparer: policy.Preparer(), AgentVolumes: policy.AgentVolumes(),
		WorkVolume: policy.WorkVolume}
	if project := projectOf(policy, entry); project != "" {
		// no error: Refusal checks the project before a container is made
		shape.Sessions, _ = l.volumes.Sessions(project)
	}
	return l.volumes.MountsHash(shape, workVolume, entry.Spec.MountPolicy)
}

// Replacing reports whether the lease's container containerID is being
// replaced, so that its exit is not the lease's. A mark of another container
// of the lease says nothing of this one (qits-4294 second review, N1).
func (l *Launcher) Replacing(leaseID, containerID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	mark, ok := l.replacing[leaseID]
	return ok && sameContainer(mark, containerID)
}

// honoursMark reports whether the lease's mark is of seen, the container
// there now. A mark of another container (the one a runner before this one,
// or a Java runner, has replaced since) is dropped (qits-4294 second review, N1).
func (l *Launcher) honoursMark(leaseID string, seen containers.Seen, there bool) bool {
	l.mu.Lock()
	mark, marked := l.replacing[leaseID]
	if !marked {
		l.mu.Unlock()
		return false
	}
	if there && sameContainer(mark, seen.ID) {
		l.mu.Unlock()
		return true
	}
	delete(l.replacing, leaseID)
	l.mu.Unlock()
	l.saveReplacing()
	if there {
		l.log.Info(fmt.Sprintf("system-runner drops lease %s's mark of a replacement: it was of container %s, not of %s",
			leaseID, mark, seen.ID))
	}
	return false
}

// HeldShrinks is the leases whose smaller memory limit waits (qits-4348).
func (l *Launcher) HeldShrinks() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.held))
	for id := range l.held {
		out = append(out, id)
	}
	return out
}

// QuickShrinks is those of HeldShrinks still tried within seconds.
func (l *Launcher) QuickShrinks() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for id, h := range l.held {
		if h.tries <= ShrinkQuickTries {
			out = append(out, id)
		}
	}
	return out
}

// RetryShrink asks the lease's next convergence to try its held shrink again
// (Java: retryShrinks' lookAgain and settle, which here run on the lease's own
// lane, so nothing changes its container from outside it). False when no
// shrink of it waits.
func (l *Launcher) RetryShrink(leaseID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.held[leaseID]; !ok {
		return false
	}
	l.retry[leaseID] = true
	return true
}

func (l *Launcher) setApplied(entry protocol.LeaseEntry, bytes int64) {
	l.mu.Lock()
	l.applied[entry.LeaseID] = appliedMemory{generation: entry.MemoryGeneration, bytes: bytes}
	held, wasHeld := l.held[entry.LeaseID]
	delete(l.held, entry.LeaseID)
	delete(l.retry, entry.LeaseID)
	l.mu.Unlock()
	if wasHeld {
		l.log.Info(fmt.Sprintf("system-runner's lease %s has its memory of %s after %d s of waiting",
			entry.LeaseID, deref(entry.Memory), int64(l.now().Sub(held.since)/time.Second)))
	}
}

// removed forgets what was kept of a lease's container that is gone.
func (l *Launcher) removed(leaseID string) {
	l.mu.Lock()
	_, marked := l.replacing[leaseID]
	defer func() {
		l.mu.Unlock()
		if marked {
			l.saveReplacing()
		}
	}()
	delete(l.applied, leaseID)
	delete(l.held, leaseID)
	delete(l.retry, leaseID)
	delete(l.unstarted, leaseID)
	delete(l.found, leaseID)
	delete(l.replacing, leaseID)
	delete(l.kept, leaseID)
}

// Converge brings the node to the entry's desired state. Never panics: a failure is the outcome's.
func (l *Launcher) Converge(ctx context.Context, entry protocol.LeaseEntry, images protocol.SlotImages) Outcome {
	var o Outcome
	l.turns.Run(entry.LeaseID, func() {
		if entry.Desired == protocol.DesiredEnded {
			o = l.end(ctx, entry.LeaseID)
		} else {
			o = l.run(ctx, entry, images)
		}
	})
	if !o.Silent {
		l.mu.Lock()
		delete(l.silentSince, entry.LeaseID)
		delete(l.waitsSince, entry.LeaseID)
		l.mu.Unlock()
	}
	return o
}

// inTurn reports whether the lease may be made now (Turns, qits-4383): on its
// work volume alone, and with the builder alone when it builds images. When
// not, it is converged again once it may; until then it waits, and docker's
// SilentMax stands still.
func (l *Launcher) inTurn(entry protocol.LeaseEntry, policy *slots.Policy, workVolume string) bool {
	var alone []string
	if workVolume != "" {
		alone = append(alone, workVolume)
		if key := deref(entry.WorkVolume); strings.HasPrefix(key, protocol.ReleaseWorkKeyPrefix) && !policy.Preparer() {
			if git, err := l.volumes.WorkGit(key); err == nil {
				alone = append(alone, git)
			}
		}
	}
	if policy.BuildNetwork {
		alone = append(alone, theBuilder)
	}
	ok := l.turns.Begin(entry.LeaseID, alone, true)
	l.waited(entry.LeaseID, !ok)
	return ok
}

// waits is a lease that has no turn yet. The pull of one that has no
// container is started or told of all the same: it needs no turn.
func (l *Launcher) waits(ctx context.Context, entry protocol.LeaseEntry, policy *slots.Policy, there bool) Outcome {
	if !there && entry.Spec != nil {
		if o := l.awaitingImages(ctx, entry.LeaseID, entry.Spec.Image, policy.BuildNetwork && l.deps.BuildPlane != nil); o != nil {
			return *o
		}
	}
	return outcome(protocol.LeaseStarting, WaitsForTurn, true)
}

// waited moves the lease's SilentMax on by the time it waited for its turn
// (Java: LeaseLauncher.waited): goesOn is that it waits still.
func (l *Launcher) waited(leaseID string, goesOn bool) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	from, had := l.waitsSince[leaseID]
	if goesOn {
		l.waitsSince[leaseID] = now
	} else {
		delete(l.waitsSince, leaseID)
	}
	if since, silent := l.silentSince[leaseID]; had && silent {
		l.silentSince[leaseID] = since.Add(now.Sub(from))
	}
}

func (l *Launcher) run(ctx context.Context, entry protocol.LeaseEntry, images protocol.SlotImages) Outcome {
	leaseID := entry.LeaseID
	policy := slots.For(entry)
	if policy == nil {
		return l.failed(leaseID, "unknown slot type "+string(entry.SlotType))
	}
	if why, refused := policy.Refusal(entry, images); refused {
		return l.failed(leaseID, why)
	}
	if why, refused := slots.LegacyRefusal(entry); refused {
		return l.failed(leaseID, why)
	}
	name, err := l.names.Container(leaseID)
	if err != nil {
		return l.failed(leaseID, err.Error())
	}
	workVolume, err := l.WorkVolumeOf(entry)
	if err != nil {
		return l.failed(leaseID, err.Error())
	}
	seen, there, err := l.containers.Inspect(ctx, name)
	if err != nil {
		if l.containers.LastSeenRunning(leaseID) {
			// qits-4383: a failed lease is over for its owner, and its container would then be removed
			l.log.Warn(fmt.Sprintf("system-runner takes lease %s as running, as last seen: %s", leaseID, err.Error()))
			return outcome(protocol.LeaseRunning, "", true)
		}
		// docker did not say whether there is a container, let alone that the lease cannot run
		return l.silent(leaseID, err.Error(), false)
	}
	mounts := l.mountsOf(entry, policy, workVolume)
	replacing := l.honoursMark(leaseID, seen, there)
	// one that is being replaced or removed goes, even when the entry is its own again
	if there && !replacing && !seen.Goes() && deref(entry.SpecHash) == seen.SpecHash &&
		mounts == seen.Mounts && entry.Generation == seen.Generation {
		l.mu.Lock()
		delete(l.kept, leaseID)
		l.mu.Unlock()
		if seen.Status != "created" {
			l.mu.Lock()
			delete(l.unstarted, leaseID)
			delete(l.found, leaseID)
			l.mu.Unlock()
			if seen.Running() {
				l.resize(ctx, entry, seen, name)
				return of(protocol.LeaseRunning)
			}
			if seen.Starting() {
				return of(protocol.LeaseStarting)
			}
			return of(protocol.LeaseExited)
		}
		if o, done := l.resume(ctx, entry, policy, seen, name, workVolume); done {
			return o
		}
	}
	// An external node volume is the operator's: asked after, never made. Asked
	// before an old container goes, so a missing one never costs a lease that still runs.
	if policy.AgentVolumes() {
		if missing := l.volumes.Missing(ctx, l.docker); missing != "" {
			return l.unable(leaseID, missing, !there)
		}
	}
	// Asked before an old container goes, for the same reason.
	if projectOf(policy, entry) != "" {
		if why, unsure := l.sessions.cannot(ctx); unsure {
			return l.silent(leaseID, why, !there)
		} else if why != "" {
			return l.failed(leaseID, why)
		}
	}
	driver := l.docker.Driver
	deadline := l.docker.Deadline
	// Another spec, or one never started: the container goes, its volume stays.
	var gone string
	replace := func() {
		l.mu.Lock()
		mark, marked := l.replacing[leaseID]
		l.replacing[leaseID] = seen.ID
		l.mu.Unlock()
		if !marked || mark != seen.ID {
			l.saveReplacing()
		}
		settle := l.changes(leaseID)
		defer settle()
		gone = l.stopAndRemove(ctx, driver, name, deadline)
	}
	if there && entry.SlotType == protocol.SlotRelease && seen.Running() && !seen.Goes() && !replacing {
		// commands run in a request's container as in a preparer (qits-5044).
		// qits-4734: the old preparer runs on, on this lease's lane alone. Its
		// new image is asked after, and its memory set, without a turn: it
		// takes one only around its replacement (qits-4294 second review, N6).
		switch l.keepsPreparer(ctx, entry, name, func() bool {
			if !l.inTurn(entry, policy, workVolume) {
				return false
			}
			replace()
			return true
		}) {
		case preparerKept:
			l.resize(ctx, entry, seen, name)
			return of(protocol.LeaseRunning)
		case preparerWaits:
			l.resize(ctx, entry, seen, name)
			return l.waits(ctx, entry, policy, there)
		}
	} else {
		// the old container goes, and the new one comes, in the lease's turn
		if !l.inTurn(entry, policy, workVolume) {
			return l.waits(ctx, entry, policy, there)
		}
		if there {
			replace()
		}
	}
	if there {
		if gone != "" {
			// whatever docker's words: it is still there, and may run
			return l.silent(leaseID, gone, seen.Stopped())
		}
		l.removed(leaseID)
		l.log.Info(fmt.Sprintf("system-runner recreates lease %s: %s", leaseID, why(entry, seen, mounts)))
	} else {
		// also one whose removal docker did not confirm when it was asked to replace it
		l.removed(leaseID)
		if entry.Adopt != nil {
			if why := l.takeOver(ctx, leaseID, *entry.Adopt, driver, deadline); why != "" {
				// the retired container may still run: never given up while docker does not say
				return l.unable(leaseID, why, false)
			}
		}
	}
	return l.create(ctx, entry, policy, name, workVolume, mounts)
}

// preparerFate is what keepsPreparer did with a running preparer of another spec.
type preparerFate int

const (
	// preparerKept: the old container runs on for now.
	preparerKept preparerFate = iota
	// preparerReplaced: it went (or its removal is under way, as gone says).
	preparerReplaced
	// preparerWaits: it may go, but no turn was free: it runs on, and the
	// lease is kicked once one is (qits-4294 second review, N6).
	preparerWaits
)

// keepsPreparer decides whether the preparer's old container keeps running
// for now (qits-4734), else runs replace, which reports false when the lease
// has no turn and so did nothing. Every release request of the node needs it,
// so it goes only once the new image is here (gigabytes, minutes on a slow
// line), no command runs in it and the logs of its commands were read. A
// pull that fails is tried again from a later estate, as the pulls say; one
// that cannot be looked into for UnreadMax is replaced all the same, and one
// that docker leaves every look into unanswered for UnansweredMax too. Never waits on the pull, and holds nothing
// but this lease's lane and, around replace, its exec limit.
func (l *Launcher) keepsPreparer(ctx context.Context, entry protocol.LeaseEntry, name string, replace func() bool) preparerFate {
	leaseID := entry.LeaseID
	image := entry.Spec.Image
	l.mu.Lock()
	was, had := l.kept[leaseID]
	l.mu.Unlock()
	keep := func(k keptPreparer) {
		k.looked = l.now()
		l.mu.Lock()
		l.kept[leaseID] = k
		l.mu.Unlock()
	}
	gone := func() preparerFate {
		if replace() {
			return preparerReplaced
		}
		keep(was)
		return preparerWaits
	}
	status := pulls.Status{Phase: pulls.Ready}
	if !l.present(ctx, image) {
		status = l.pulls.Status(image, l.registryPull(image))
	}
	switch {
	case status.IsFailed():
		keep(keptPreparer{})
		l.log.Warn(fmt.Sprintf("system-runner keeps lease %s's old container: could not pull %s: %s", leaseID, image,
			names.Brief(status.Detail)))
		return preparerKept
	case status.IsPulling():
		keep(keptPreparer{})
		if !had {
			l.log.Info(fmt.Sprintf("system-runner keeps lease %s's old container until %s is pulled", leaseID, image))
		}
		return preparerKept
	}
	if l.shrink == nil {
		return gone()
	}
	turnless := false
	busy := l.shrink.WhenIdle(ctx, leaseID, name, func() { turnless = !replace() })
	if busy == nil {
		if turnless {
			keep(was)
			return preparerWaits
		}
		return preparerReplaced
	}
	now := l.now()
	next := keptPreparer{busy: true}
	// Only a look docker answered with an error counts as one that could not
	// be read: on a slow node a look that times out, or is backed off after
	// one, says nothing of the container, and replacing it would kill the
	// release steps that run in it (qits-4294 review, 13); the time unread
	// stands still meanwhile. One that found a command at work is an answer.
	if !busy.ByWork {
		next.unread = was.unread
		if busy.Unanswered && !next.unread.IsZero() && !was.looked.IsZero() {
			next.unread = next.unread.Add(now.Sub(was.looked))
		}
	}
	if !busy.ByWork && !busy.Unanswered {
		if next.unread.IsZero() {
			next.unread = now
		}
		if !now.Before(next.unread.Add(UnreadMax)) {
			l.log.Warn(fmt.Sprintf("system-runner replaces lease %s's container: %s", leaseID, busy.Why))
			return gone()
		}
	}
	if busy.Unanswered {
		// qits-4294 second review, N7: the looks get longer each time one
		// times out (execs.WhenIdle), so a slow docker answers one in the
		// end; one that leaves every look unanswered for UnansweredMax cannot
		// start a release step in it either, and it is replaced.
		next.silentSince, next.warned = was.silentSince, was.warned
		if next.silentSince.IsZero() {
			next.silentSince = now
		}
		silent := now.Sub(next.silentSince)
		if silent >= UnansweredMax {
			l.log.Warn(fmt.Sprintf("system-runner of target %s replaces lease %s's container %s: docker answered no look into it for %d min (%s)",
				l.targetID, leaseID, name, int64(silent/time.Minute), busy.Why))
			return gone()
		}
		if silent >= UnansweredWarn && !next.warned {
			next.warned = true
			l.log.Warn(fmt.Sprintf("system-runner of target %s keeps lease %s's old container %s, as docker answered no look into it for %d min; it is replaced after %d min of that",
				l.targetID, leaseID, name, int64(silent/time.Minute), int64(UnansweredMax/time.Minute)))
		}
	}
	keep(next)
	if !had {
		l.log.Info(fmt.Sprintf("system-runner keeps lease %s's old container: %s", leaseID, busy.Why))
	}
	return preparerKept
}

// resume is a container of the entry's own spec that docker made and never
// started (qits-4383). One this process made, by a call that did not answer,
// is joined to its networks and started; any other is replaced, but only
// after docker's deadline, as the runner before this one may just be starting it.
func (l *Launcher) resume(ctx context.Context, entry protocol.LeaseEntry, policy *slots.Policy, seen containers.Seen,
	name, workVolume string) (Outcome, bool) {
	leaseID := entry.LeaseID
	l.mu.Lock()
	_, ours := l.unstarted[leaseID]
	l.mu.Unlock()
	if ours {
		if !l.inTurn(entry, policy, workVolume) {
			return l.waits(ctx, entry, policy, true), true
		}
		settle := l.changes(leaseID)
		notUp := l.start(ctx, leaseID, name, policy.BuildNetwork, l.docker.Driver, l.docker.Deadline)
		settle()
		if notUp != "" {
			return l.unable(leaseID, notUp, true), true
		}
		l.log.Info(fmt.Sprintf("system-runner started lease %s, whose container it had made before", leaseID))
		// made with the memory of the entry of then
		l.resize(ctx, entry, seen, name)
		return of(protocol.LeaseRunning), true
	}
	now := l.now()
	l.mu.Lock()
	first, ok := l.found[leaseID]
	if !ok || first.id != seen.ID {
		first = foundContainer{id: seen.ID, since: now}
		l.found[leaseID] = first
	}
	l.mu.Unlock()
	if now.Before(first.since.Add(l.docker.Deadline)) {
		return starting("its container is made and not started yet"), true
	}
	return Outcome{}, false
}

// resize applies the entry's memory to its running container with docker
// update when docker reports another limit (qits-3601), swap at twice the
// memory. A smaller limit waits while the ShrinkCheck names a reason
// (qits-4348); a held one is tried again only when RetryShrink asked for it,
// with the look that clears the way, and otherwise only noted. A larger limit never waits.
func (l *Launcher) resize(ctx context.Context, entry protocol.LeaseEntry, seen containers.Seen, name string) {
	wanted, ok := Bytes(deref(entry.Memory))
	if !ok {
		return
	}
	if seen.MemoryBytes != nil && wanted == *seen.MemoryBytes {
		l.setApplied(entry, wanted)
		return
	}
	if seen.MemoryBytes == nil || wanted < *seen.MemoryBytes {
		l.mu.Lock()
		_, held := l.held[entry.LeaseID]
		retry := l.retry[entry.LeaseID]
		delete(l.retry, entry.LeaseID)
		_, applied := l.applied[entry.LeaseID]
		l.mu.Unlock()
		if l.shrink == nil {
			l.update(ctx, entry, seen, name, wanted)
			return
		}
		var look execs.Look
		switch {
		case held && !retry:
			l.keeps(entry, seen)
			return
		case held:
			look = l.shrink.Look(ctx, entry.LeaseID, name, wanted, true, true)
		default:
			look = l.shrink.Look(ctx, entry.LeaseID, name, wanted, !applied, false)
		}
		if waits := l.shrink.Set(entry.LeaseID, look, func() { l.update(ctx, entry, seen, name, wanted) }); waits != nil {
			l.holdShrink(entry, seen, *waits)
		}
		return
	}
	l.mu.Lock()
	delete(l.held, entry.LeaseID)
	delete(l.retry, entry.LeaseID)
	l.mu.Unlock()
	l.update(ctx, entry, seen, name, wanted)
}

func (l *Launcher) update(ctx context.Context, entry protocol.LeaseEntry, seen containers.Seen, name string, wanted int64) {
	argv, err := l.docker.Argv.UpdateMemory(name, wanted, wanted*2)
	var updated runner.DockerResult
	if err != nil {
		updated = runner.DockerResult{ExitCode: -1, Stderr: err.Error()}
	} else {
		updated = l.docker.Run(ctx, argv)
	}
	was := "null"
	if seen.MemoryBytes != nil {
		was = strconv.FormatInt(*seen.MemoryBytes, 10)
	}
	if updated.OK() {
		l.setApplied(entry, wanted)
		l.log.Info(fmt.Sprintf("system-runner set lease %s's memory to %s (was %s bytes)", entry.LeaseID, deref(entry.Memory), was))
		return
	}
	l.log.Warn(fmt.Sprintf("system-runner could not set lease %s's memory to %s: %s", entry.LeaseID, deref(entry.Memory),
		names.Brief(updated.Detail())))
}

// keeps records the larger limit a held shrink keeps as the entry's generation.
func (l *Launcher) keeps(entry protocol.LeaseEntry, seen containers.Seen) {
	if seen.MemoryBytes == nil {
		return
	}
	l.mu.Lock()
	l.applied[entry.LeaseID] = appliedMemory{generation: entry.MemoryGeneration, bytes: *seen.MemoryBytes}
	l.mu.Unlock()
}

// holdShrink keeps a shrink that waits, logged at its first attempt and once
// as a warning when it goes on: at ShrinkWarnAttempt, not counting an attempt
// that waits only for a running command, or after ShrinkWarnAfter.
func (l *Launcher) holdShrink(entry protocol.LeaseEntry, seen containers.Seen, wait execs.ShrinkWait) {
	l.keeps(entry, seen)
	now := l.now()
	l.mu.Lock()
	before, had := l.held[entry.LeaseID]
	since := now
	if had {
		since = before.since
	}
	faults := before.faults
	if !wait.ByWork {
		faults++
	}
	held := now.Sub(since)
	warn := !before.warned && ((!wait.ByWork && faults >= ShrinkWarnAttempt) || held >= ShrinkWarnAfter)
	tries := before.tries + 1
	l.held[entry.LeaseID] = heldShrink{since: since, tries: tries, faults: faults, warned: before.warned || warn}
	l.mu.Unlock()
	if tries <= ShrinkQuickTries && l.quick != nil {
		l.quick(entry.LeaseID)
	}
	if had && !warn {
		return
	}
	has := "null"
	if seen.MemoryBytes != nil {
		has = strconv.FormatInt(*seen.MemoryBytes, 10)
	}
	msg := fmt.Sprintf("system-runner keeps lease %s's memory at %s bytes and does not set %s yet, for %d s now: %s",
		entry.LeaseID, has, deref(entry.Memory), int64(held/time.Second), wait.Why)
	if warn {
		l.log.Warn(msg)
	} else {
		l.log.Info(msg)
	}
}

// Bytes is docker's size format in bytes: a whole number with an optional b,
// k, m or g, in either case. ok false for anything else. Java: LeaseLauncher.bytes.
func Bytes(size string) (int64, bool) {
	s := strings.ToLower(strings.TrimSpace(size))
	if s == "" {
		return 0, false
	}
	unit := int64(1)
	switch s[len(s)-1] {
	case 'b':
		s = s[:len(s)-1]
	case 'k':
		unit, s = 1<<10, s[:len(s)-1]
	case 'm':
		unit, s = 1<<20, s[:len(s)-1]
	case 'g':
		unit, s = 1<<30, s[:len(s)-1]
	}
	if s == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 || n > (1<<63-1)/unit/2 {
		return 0, false
	}
	return n * unit, true
}

// why a lease's container is recreated, for the log line: the spec first, then its volumes.
func why(entry protocol.LeaseEntry, seen containers.Seen, mounts string) string {
	switch {
	case deref(entry.SpecHash) != seen.SpecHash:
		return "its spec changed"
	case mounts != seen.Mounts:
		return "its volumes changed"
	case entry.Generation == seen.Generation:
		return "its container was " + seen.Status
	}
	return "refreshed (generation " + strconv.FormatInt(entry.Generation, 10) + ")"
}

// present reports whether image is on this node; a reference the belt refuses is not. Java: NodeImages.present.
func (l *Launcher) present(ctx context.Context, image string) bool {
	argv, err := l.docker.Argv.ImageInspectFormat(image, "{{.Id}}")
	if err != nil {
		return false
	}
	return l.docker.Run(ctx, argv).OK()
}

// registryPull is a lease image's pull under the registry login, or a plain one.
func (l *Launcher) registryPull(image string) pulls.Pull {
	return func(ctx context.Context) string {
		if l.deps.Registry != nil {
			return l.deps.Registry.PullImage(ctx, image)
		}
		argv, err := l.docker.Argv.Pull(image)
		if err != nil {
			return err.Error()
		}
		r := l.docker.RunWithin(ctx, argv, l.docker.PullDeadline)
		if r.OK() {
			return ""
		}
		return r.Detail()
	}
}

// awaitingImages is nil when the lease's image (and an IMAGE_BUILD lease's
// builder image) are on the node; else STARTING while a pull runs, or the
// failure. Never waits on a pull.
func (l *Launcher) awaitingImages(ctx context.Context, leaseID, image string, plane bool) *Outcome {
	lease := pulls.Status{Phase: pulls.Ready}
	if !l.present(ctx, image) {
		lease = l.pulls.Status(image, l.registryPull(image))
	}
	builder := pulls.Status{Phase: pulls.Ready}
	if plane && !l.deps.BuildPlane.BuilderImagePresent(ctx) {
		bp := l.deps.BuildPlane
		builder = l.pulls.Status(bp.BuilderImage(), func(ctx context.Context) string { return bp.PullBuilderImage(ctx) })
	}
	var o Outcome
	switch {
	case lease.IsFailed():
		o = l.notPulled(leaseID, "could not pull "+image+": "+names.Brief(lease.Detail))
	case builder.IsFailed():
		o = l.notPulled(leaseID, "the build plane is not up: "+names.Brief(builder.Detail))
	case lease.IsPulling() || builder.IsPulling():
		l.log.Debug(fmt.Sprintf("system-runner's lease %s is STARTING: its image is being pulled", leaseID))
		detail := lease.Detail
		if !lease.IsPulling() {
			detail = builder.Detail
		}
		l.mu.Lock()
		_, silent := l.silentSince[leaseID]
		l.mu.Unlock()
		// a pull tried again after docker was silent is no answer yet: SilentMax goes on
		o = outcome(protocol.LeaseStarting, detail, silent)
	default:
		return nil
	}
	return &o
}

// notPulled is a pull that failed: at its own long deadline the lease is not tried for ever.
func (l *Launcher) notPulled(leaseID, detail string) Outcome {
	if strings.Contains(detail, "did not answer within") {
		return l.failed(leaseID, detail)
	}
	return l.unable(leaseID, detail, true)
}

// Prefetch starts pulling a lease's image ahead of its convergence, when it
// is not on the node and room admits it (qits-4266). Never waits.
func (l *Launcher) Prefetch(ctx context.Context, image string, room func(string) bool) {
	if strings.TrimSpace(image) == "" || l.present(ctx, image) {
		return
	}
	if _, pulling := l.pulls.PullingSince(image); pulling || room(image) {
		l.pulls.Prefetch(image, l.registryPull(image))
	}
}

// Warm keeps image warm: pulled in the background when it is not on the node
// and room admits it, nobody waiting on it. Never waits and never fails a lease.
func (l *Launcher) Warm(ctx context.Context, image string, room func(string) bool) {
	if l.present(ctx, image) {
		return
	}
	if _, pulling := l.pulls.PullingSince(image); pulling || room(image) {
		l.pulls.Warm(image, l.registryPull(image))
	}
}

// bound reports whether a lease's work volume is made bound into the release
// work volume: only a request's (rel-...) ever is, and one the estate holds
// as the node's preparer would (BindsHeld, qits-4724), as the lease's lane is
// often quicker than the work volumes' (qits-4383). unsure is why docker did
// not say, of this call alone: another lane's trouble never holds a lease up.
func (l *Launcher) bound(ctx context.Context, entry protocol.LeaseEntry) (bound bool, unsure string) {
	key := deref(entry.WorkVolume)
	if !strings.HasPrefix(key, protocol.ReleaseWorkKeyPrefix) {
		return false, ""
	}
	if l.heldKey != nil && l.heldKey(key) {
		return l.releaseWork.BindsHeldWhy(ctx)
	}
	return l.releaseWork.BindsWhy(ctx)
}

// End stops and removes the lease's container, if there is one, and every
// other container of this runner carrying the lease's label: the lease is
// over. Never ENDED before docker said they are gone. Java: LeaseLauncher.end,
// and removeOutside's removal of every container of the lease.
func (l *Launcher) End(ctx context.Context, leaseID string) Outcome {
	var o Outcome
	l.turns.Run(leaseID, func() { o = l.end(ctx, leaseID) })
	return o
}

func (l *Launcher) end(ctx context.Context, leaseID string) Outcome {
	name, err := l.names.Container(leaseID)
	if err != nil {
		// No container of this runner can carry a name it cannot derive.
		return of(protocol.LeaseEnded)
	}
	_, there, err := l.containers.Inspect(ctx, name)
	if err != nil {
		// it goes whatever its state is: waiting for that would keep its memory, which nobody counts
		l.log.Debug(fmt.Sprintf("system-runner ends lease %s without a look at it: %s", leaseID, err.Error()))
	}
	// a container stopped to end its lease has not exited by itself (qits-4383)
	settle := l.changes(leaseID)
	defer settle()
	if err != nil || there {
		if gone := l.stopAndRemove(ctx, l.docker.Driver, name, l.docker.Deadline); gone != "" {
			return l.silent(leaseID, gone, false)
		}
	}
	if gone := l.endLabelled(ctx, leaseID); gone != "" {
		return l.silent(leaseID, gone, false)
	}
	l.removed(leaseID)
	return of(protocol.LeaseEnded)
}

// endLabelled stops and removes every container of this runner that carries
// leaseID's label, whatever its name: one a Java runner or an earlier version
// made under another. "" when none is left.
func (l *Launcher) endLabelled(ctx context.Context, leaseID string) string {
	ids, err := l.containers.Of(ctx, leaseID)
	if err != nil {
		return "docker did not list the containers of lease " + leaseID + ": " + names.Brief(err.Error())
	}
	for _, id := range ids {
		if gone := l.stopAndRemove(ctx, l.docker.Driver, id, l.docker.Deadline); gone != "" {
			return gone
		}
		l.log.Info(fmt.Sprintf("system-runner removed container %s of lease %s, which is over", id, leaseID))
	}
	return ""
}

// takeOver stops and removes the retired runner's container when it is there,
// and asks after its volume: an adopted volume is never created.
func (l *Launcher) takeOver(ctx context.Context, leaseID string, adopt protocol.Adopt, driver docker.ContainersDriver,
	deadline time.Duration) string {
	container := deref(adopt.Container)
	if container != "" {
		exists, err := l.containers.Exists(ctx, container)
		if err != nil {
			return err.Error()
		}
		if exists {
			if gone := l.stopAndRemove(ctx, driver, container, deadline); gone != "" {
				return gone
			}
			l.log.Info(fmt.Sprintf("system-runner removed the retired runner's %s for lease %s", container, leaseID))
		}
	}
	return volumes.AdoptedMissing(ctx, l.docker, deref(adopt.Volume))
}

func (l *Launcher) create(ctx context.Context, entry protocol.LeaseEntry, policy *slots.Policy, name, workVolume,
	mounts string) Outcome {
	leaseID := entry.LeaseID
	driver := l.docker.Driver
	deadline := l.docker.Deadline
	var build *slots.Build
	if policy.BuildNetwork {
		if l.deps.BuildPlane == nil {
			return l.failed(leaseID, "the build plane is not up: this runner has no build plane")
		}
		network, address := l.deps.BuildPlane.LeaseNetwork()
		build = &slots.Build{Network: network, BuildkitHost: address}
	}
	// qits-3601: the entry's memory, when it has one, replaces the spec's; swap is docker's default for it
	spec := *entry.Spec
	if entry.Memory != nil {
		limits := spec.Limits
		limits.Memory = entry.Memory
		limits.MemorySwap = nil
		spec.Limits = limits
	}
	// qits-3959: a request lease that builds its images itself, with user namespaces of its own
	var nested *docker.UserNamespaces
	registries := ""
	if policy.ImageBuilder(&spec) {
		uid, _ := strconv.Atoi(deref(spec.User))
		ns, err := l.userns.Get(uid)
		if err != nil {
			return l.failed(leaseID, "its image builder cannot be given user namespaces: "+err.Error())
		}
		nested = &ns
		if l.deps.BuildPlane != nil {
			registries = l.deps.BuildPlane.RegistryToml()
		}
	}
	// qits-4030: never made while the mirror's git is on but not routed
	var gitEnv map[string]string
	var views []docker.VolumeView
	if l.deps.Mirror != nil {
		if waits := l.deps.Mirror.GitWaits(policy, entry); waits != "" {
			l.mu.Lock()
			first := !l.awaitingMirror[leaseID]
			l.awaitingMirror[leaseID] = true
			l.mu.Unlock()
			if first {
				l.log.Info(fmt.Sprintf("system-runner makes lease %s later: %s", leaseID, waits))
			}
			return starting(waits)
		}
		// qits-3545: decided here, never hashed, so a running lease keeps what it was created with
		gitEnv, views = l.deps.Mirror.GitObjects(policy, entry)
	}
	l.mu.Lock()
	delete(l.awaitingMirror, leaseID)
	l.mu.Unlock()
	m := slots.Mounts{WorkVolume: workVolume, Credential: l.volumes.Credential(), M2: l.volumes.M2(),
		PNPM: l.volumes.Pnpm(), NodeGit: l.volumes.NodeGit()}
	if (policy.Step || policy.Type == protocol.SlotImageBuild) && !policy.Preparer() {
		m = m.WithWorkKey(deref(entry.WorkVolume))
	}
	var artifacts map[string]string
	if l.deps.Mirror != nil {
		artifacts = l.deps.Mirror.Artifacts(policy.NodeArtifacts)
	}
	var kvm *slots.KVMDevice
	if len(spec.Requires) > 0 && l.deps.KVM != nil {
		kvm = l.deps.KVM()
	}
	container, err := policy.ContainerSpec(slots.Options{Name: name, Spec: spec, Mounts: m, Build: build,
		LeaseNetwork: l.network.Name(), NodeArtifacts: artifacts, NodeGitEnv: gitEnv, ImageBuild: entry.ImageBuild,
		BuilderRegistries: registries, KVM: kvm, LeaseID: leaseID, TargetID: l.targetID})
	if err != nil {
		return l.failed(leaseID, "the lease spec was refused: "+err.Error())
	}
	// qits-3510: the request's git store read-only over its work volume
	gitReadOnly := policy.GitReadOnly(entry)
	bound, unsure := false, ""
	if policy.WorkVolume && !policy.Preparer() {
		bound, unsure = l.bound(ctx, entry)
	}
	if unsure != "" {
		// a plain volume would stay plain: the preparer never sees it (qits-3956)
		return l.silent(leaseID, unsure, true)
	}
	views = append([]docker.VolumeView(nil), views...)
	if gitReadOnly {
		if entry.Adopt != nil || !bound {
			return l.failed(leaseID, "mount policy "+string(protocol.MountGitReadOnly)+
				" needs the request's work volume bound into the release work volume, and this target runs no release preparer")
		}
		gitVolume, err := l.volumes.WorkGit(deref(entry.WorkVolume))
		if err != nil {
			return l.failed(leaseID, "the lease spec was refused: "+err.Error())
		}
		more, err := slots.GitViews(gitVolume, deref(entry.WorkVolume))
		if err != nil {
			return l.failed(leaseID, "the lease spec was refused: "+err.Error())
		}
		views = append(views, more...)
	}
	// qits-4739: the session files of the lease's project over those all share
	project, sessions := projectOf(policy, entry), ""
	if project != "" {
		if sessions, err = l.volumes.Sessions(project); err != nil {
			return l.failed(leaseID, "the lease spec was refused: "+err.Error())
		}
		views = append(views, slots.SessionViews(sessions)...)
	}
	if notYet := l.awaitingImages(ctx, leaseID, entry.Spec.Image, build != nil); notYet != nil {
		return *notYet
	}
	switch {
	case policy.Preparer():
		if root := l.releaseWork.EnsureRoot(ctx, driver, deadline); !root.OK {
			return l.unable(leaseID, "docker could not create the volume "+workVolume+": "+names.Brief(root.Detail), true)
		}
	case policy.WorkVolume && entry.Adopt == nil && bound:
		if why := l.releaseWork.Ensure(ctx, driver, deref(entry.WorkVolume), deadline); why != "" {
			return l.unable(leaseID, why, true)
		}
		if gitReadOnly {
			// qits-3510: <key>/git made, and its volume bound to it, before the container exists
			if why := l.releaseWork.EnsureGit(ctx, driver, deref(entry.WorkVolume), deadline); why != "" {
				return l.unable(leaseID, why, true)
			}
		}
	case policy.WorkVolume && entry.Adopt == nil:
		if work := l.volumes.EnsureWork(ctx, driver, deref(entry.WorkVolume), deadline); !work.OK {
			return l.unable(leaseID, "docker could not create the volume "+workVolume+": "+names.Brief(work.Detail), true)
		}
	}
	if build != nil {
		if why := l.deps.BuildPlane.EnsureBuilder(ctx); why != "" {
			return l.unable(leaseID, "the build plane is not up: "+names.Brief(why), true)
		}
	}
	// Made sure of at every create, so one removed by hand is made again; no bridge fallback (qits-2269).
	if why := l.network.Ensure(ctx); why != "" {
		return l.unable(leaseID, names.Brief(why), true)
	}
	// A RELEASE lease (qits-3372) mounts no node volume: its work volume is all it has.
	var nodeVolumes []string
	if policy.AgentVolumes() {
		nodeVolumes = append(nodeVolumes, l.volumes.Owned()...)
	}
	if policy.NodeGit {
		// qits-3003: made here too, labelled, so the -v never makes it unlabelled
		nodeVolumes = append(nodeVolumes, l.volumes.NodeGit())
	}
	for _, node := range nodeVolumes {
		if made := l.volumes.EnsureNode(ctx, driver, node, deadline); !made.OK {
			return l.unable(leaseID, "docker could not create the volume "+node+": "+names.Brief(made.Detail), true)
		}
	}
	if project != "" {
		if made := l.volumes.EnsureSessions(ctx, driver, project, deadline); !made.OK {
			return l.unable(leaseID, "docker could not create the volume "+sessions+": "+names.Brief(made.Detail), true)
		}
	}
	if policy.AgentVolumes() {
		l.seedFirstRunKeys(ctx, leaseID, entry.Spec.Image, driver)
	}
	if project != "" {
		if why := l.sessions.ensure(ctx, sessions, entry.Spec.Image, deadline); why != "" {
			return l.unable(leaseID, why, true)
		}
	}
	labels := map[string]string{
		identity.OwnerLabel(): l.targetID,
		identity.WorkLabel():  leaseID,
		names.SlotTypeLabel(): string(entry.SlotType),
		names.SpecHashLabel(): deref(entry.SpecHash),
		names.MountsLabel():   mounts,
	}
	if entry.Generation > 0 {
		// Only above 0: a lease the owner never refreshed keeps the labels it had before qits-2091.
		labels[names.GenerationLabel()] = strconv.FormatInt(entry.Generation, 10)
	}
	run := container
	if l.deps.Networking != nil {
		applied, refusal := l.deps.Networking.ApplyNetworking(ctx, container, name)
		if refusal != "" {
			return l.unable(leaseID, refusal, true)
		}
		run = applied
	}
	settle := l.changes(leaseID)
	notUp := l.launch(ctx, leaseID, run, name, labels, policy.Lifecycle(), views, nested, build != nil, driver, deadline)
	settle()
	if notUp != "" {
		if project != "" {
			// maybe an entry is gone: the next lease makes sure of them again
			l.sessions.forget(sessions)
		}
		return l.unable(leaseID, notUp, true)
	}
	// qits-3983: created with the entry's memory, so docker holds it at that entry's generation
	if created, ok := Bytes(deref(entry.Memory)); ok {
		l.setApplied(entry, created)
	}
	network := run.Network
	if network == "" {
		network = "bridge"
	}
	extra := ""
	if len(run.ExtraNetworks) > 0 || len(run.DNS) > 0 {
		extra = fmt.Sprintf(" and %v, resolvers %v", run.ExtraNetworks, run.DNS)
	}
	l.log.Info(fmt.Sprintf("system-runner runs %s lease %s as %s on %s%s", entry.SlotType, leaseID, name, network, extra))
	return of(protocol.LeaseRunning)
}

// launch makes the lease's container, joins it to each further network, and
// only then starts it (qits-2270): a container started before the join runs
// with the raw resolver list for a moment. Any failure docker answers removes
// the container, which never started; where docker does not answer, the
// container stays for resume (qits-4383). "" on success.
func (l *Launcher) launch(ctx context.Context, leaseID string, run docker.ContainerSpec, name string,
	labels map[string]string, lifecycle docker.LifecyclePolicy, views []docker.VolumeView, nested *docker.UserNamespaces,
	plane bool, driver docker.ContainersDriver, deadline time.Duration) string {
	ns, err := docker.NewLabelNamespace(identity.DriverNamespace())
	if err != nil {
		return "docker could not run " + name + ": " + err.Error()
	}
	create, err := l.docker.Argv.Create(ns, name, run, labels, lifecycle,
		docker.CreateOptions{Views: views, UserNamespaces: nested})
	if err != nil {
		return "docker could not run " + name + ": " + err.Error()
	}
	l.mu.Lock()
	l.unstarted[leaseID] = append([]string(nil), run.ExtraNetworks...)
	l.mu.Unlock()
	created := l.docker.RunWithin(ctx, create, deadline)
	if !created.OK() {
		why := "docker could not run " + name + ": " + names.Brief(created.Detail())
		if runner.DockerUnsettled(created.Detail()) {
			return why
		}
		l.mu.Lock()
		delete(l.unstarted, leaseID)
		l.mu.Unlock()
		// A create that failed half way can leave the container behind.
		l.discard(ctx, driver, name, deadline)
		return why
	}
	return l.start(ctx, leaseID, name, plane, driver, deadline)
}

// start is the rest of launch for a container that is made: the joins, where one made before counts, and the start.
func (l *Launcher) start(ctx context.Context, leaseID, name string, plane bool, driver docker.ContainersDriver,
	deadline time.Duration) string {
	l.mu.Lock()
	networks := append([]string(nil), l.unstarted[leaseID]...)
	l.mu.Unlock()
	for _, network := range networks {
		argv, err := l.docker.Argv.NetworkConnect(network, name)
		var joined runner.DockerResult
		if err != nil {
			joined = runner.DockerResult{ExitCode: -1, Stderr: err.Error()}
		} else {
			joined = l.docker.RunWithin(ctx, argv, deadline)
		}
		if !joined.OK() && !strings.Contains(joined.Detail(), "already exists in network") {
			return l.notStarted(ctx, leaseID, name, "docker could not run "+name+" and join it to "+network+": "+
				names.Brief(joined.Detail()), driver, deadline)
		}
	}
	if plane && l.deps.BuildPlane != nil {
		if why := l.deps.BuildPlane.ConnectBuilder(ctx, name); why != "" {
			return l.notStarted(ctx, leaseID, name, names.Brief(why), driver, deadline)
		}
	}
	started := runner.Worded(opResult(driver.Start(ctx, name, deadline)), "start", deadline)
	if !started.OK {
		return l.notStarted(ctx, leaseID, name, "docker could not start "+name+": "+names.Brief(started.Detail), driver,
			deadline)
	}
	l.mu.Lock()
	delete(l.unstarted, leaseID)
	l.mu.Unlock()
	return ""
}

func opResult(r docker.OpResult, err error) docker.OpResult {
	if err != nil {
		return docker.OpResult{OK: false, Detail: err.Error()}
	}
	return r
}

// notStarted is why, the container removed first when it is docker's answer.
func (l *Launcher) notStarted(ctx context.Context, leaseID, name, why string, driver docker.ContainersDriver,
	deadline time.Duration) string {
	if !runner.DockerUnsettled(why) {
		l.mu.Lock()
		delete(l.unstarted, leaseID)
		l.mu.Unlock()
		l.discard(ctx, driver, name, deadline)
	}
	return why
}

// discard removes a container that never started; one already gone counts as gone.
func (l *Launcher) discard(ctx context.Context, driver docker.ContainersDriver, name string, deadline time.Duration) {
	gone := remove(ctx, driver, name, deadline)
	if !gone.OK && !names.Absent(gone.Detail) {
		l.log.Warn(fmt.Sprintf("system-runner could not remove %s after a failed start: %s", name, gone.Detail))
	}
}

// seedFirstRunKeys writes claude's first-run keys on the credential volume an
// agent lease is about to mount (qits-2088), in the probe image when it is on
// the node, else in the lease's own. A merge that fails never fails the lease.
func (l *Launcher) seedFirstRunKeys(ctx context.Context, leaseID, leaseImage string, driver docker.ContainersDriver) {
	if l.deps.FirstRun == nil {
		return
	}
	image := leaseImage
	if probe := l.probeImage(); strings.TrimSpace(probe) != "" && l.present(ctx, probe) {
		image = probe
	}
	keys := l.deps.FirstRun.EnsureFirstRun(ctx, driver, image)
	if !keys.OK() {
		l.log.Warn(fmt.Sprintf("system-runner could not write claude's first-run keys before lease %s (exit %d): %s",
			leaseID, keys.ExitCode, names.Brief(keys.Detail())))
	}
}

// stopAndRemove is a graceful stop, then the removal; either already gone counts as gone. "" on success.
func (l *Launcher) stopAndRemove(ctx context.Context, driver docker.ContainersDriver, name string,
	deadline time.Duration) string {
	stopped := opResult(driver.Stop(ctx, name, deadline))
	if !stopped.OK && !names.Absent(stopped.Detail) {
		l.log.Warn(fmt.Sprintf("system-runner could not stop %s before removing it: %s", name, stopped.Detail))
	}
	gone := remove(ctx, driver, name, deadline)
	if !gone.OK && !names.Absent(gone.Detail) {
		return "docker could not remove " + name + ": " + names.Brief(gone.Detail)
	}
	return ""
}

func remove(ctx context.Context, driver docker.ContainersDriver, name string, deadline time.Duration) docker.OpResult {
	return runner.Worded(opResult(driver.Remove(ctx, name, deadline)), "rm", deadline)
}

// unable is silent when detail holds no answer of docker's, else failed.
func (l *Launcher) unable(leaseID, detail string, idle bool) Outcome {
	if runner.DockerUnsettled(detail) {
		return l.silent(leaseID, detail, idle)
	}
	return l.failed(leaseID, detail)
}

// silent is docker that did not say, or did not remove what is there
// (qits-4383): the lease waits. idle: docker answered in this very
// convergence that the lease has no container, or one that does not run; only
// then is it given up, after SilentMax without a convergence docker answered.
func (l *Launcher) silent(leaseID, detail string, idle bool) Outcome {
	if idle {
		now := l.now()
		l.mu.Lock()
		since, ok := l.silentSince[leaseID]
		if !ok {
			since = now
			l.silentSince[leaseID] = now
		}
		l.mu.Unlock()
		if !now.Before(since.Add(SilentMax)) {
			return l.failed(leaseID, fmt.Sprintf("docker did not start it within %d min: %s", int(SilentMax/time.Minute), detail))
		}
	}
	l.log.Warn(fmt.Sprintf("system-runner tries lease %s again at the next estate: %s", leaseID, detail))
	return outcome(protocol.LeaseStarting, "waits for docker: "+detail, true)
}

func (l *Launcher) failed(leaseID, detail string) Outcome {
	l.log.Warn(fmt.Sprintf("system-runner could not converge lease %s: %s", leaseID, detail))
	return outcome(protocol.LeaseFailed, detail, false)
}

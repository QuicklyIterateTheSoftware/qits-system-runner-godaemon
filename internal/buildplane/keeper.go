package buildplane

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/pulls"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/statefile"
)

// KeeperFile is the shared builds and the pins, in the state directory.
const KeeperFile = "shared-builds.json"

// cleanBatch is how many records one prune names.
const cleanBatch = 150

// cleanDeadline is for one look at the builder or one prune.
const cleanDeadline = 5 * time.Minute

// Keeper knows the image builds on the shared builder and deletes from its
// store what Keep does not name (qits-5447): after every build, and when the
// clean-up brings the pins. Until it was given pins it deletes nothing.
type Keeper struct {
	docker *runner.Docker
	plane  func() *Plane
	log    *slog.Logger
	now    func() time.Time
	file   statefile.File
	// disk is the node's docker disk; reserve is what must stay free on it for a build to start.
	disk    pulls.Disk
	reserve int64

	cleaning sync.Mutex

	mu      sync.Mutex
	state   keeperState
	open    func(request string) (open, known bool)
	pulling bool
}

type keeperState struct {
	Pins   []string      `json:"pins"`
	Builds []sharedBuild `json:"builds"`
}

type sharedBuild struct {
	Build
	Container string `json:"container"`
}

// NewKeeper is the keeper of plane's builder, with what stateDir remembers.
func NewKeeper(d *runner.Docker, plane func() *Plane, stateDir string, disk pulls.Disk, reserve int64, now func() time.Time, log *slog.Logger) *Keeper {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if now == nil {
		now = time.Now
	}
	k := &Keeper{docker: d, plane: plane, log: log, now: now, disk: disk, reserve: reserve}
	if stateDir != "" {
		k.file = statefile.In(stateDir, KeeperFile)
		if text, ok := k.file.Read(); ok {
			if err := json.Unmarshal([]byte(text), &k.state); err != nil {
				log.Warn("system-runner cannot read " + KeeperFile + ", and deletes nothing from its builder until it has pins again: " + err.Error())
				k.state = keeperState{}
			}
		}
	}
	return k
}

// UseRequests gives the keeper the open release requests; known is false while
// the runner has no estate yet, and then nothing is deleted.
func (k *Keeper) UseRequests(open func(request string) (open, known bool)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.open = open
}

// save writes the state; called with mu held.
func (k *Keeper) save() {
	if k.file.Path == "" {
		return
	}
	text, err := json.Marshal(k.state)
	if err == nil {
		err = k.file.Write(string(text))
	}
	if err != nil {
		k.log.Warn("system-runner could not write " + KeeperFile + ": " + err.Error())
	}
}

// Refusal is why no image build may start now: the disk is short. "" when one
// may. It has what nothing needs deleted meanwhile, so the build waits.
func (k *Keeper) Refusal(ctx context.Context) string {
	why := k.short()
	if why == "" {
		return ""
	}
	go k.Clean(context.WithoutCancel(ctx), false) // the next ask finds the room, or not
	return why
}

func (k *Keeper) short() string {
	if k.disk == nil || k.reserve <= 0 {
		return ""
	}
	free, ok := k.disk.Free()
	if !ok || free >= k.reserve {
		return ""
	}
	return fmt.Sprintf("the node's disk has %s free, and an image build starts only with %s", pulls.GiB(free), pulls.GiB(k.reserve))
}

// Begin joins container to the shared builder for the build exec of image,
// and answers the builder's address; "" and why when the build uses its
// request's own builder.
func (k *Keeper) Begin(ctx context.Context, exec, request, image, container string) (address, why string) {
	if k.knows(exec) {
		return "", "it was started before"
	}
	p := k.plane()
	if !p.ImagePresent(ctx) {
		k.pullLater(p)
		return "", "the shared builder's image is still being pulled"
	}
	// On record first: a clean-up that runs now then keeps what the build may use.
	k.mu.Lock()
	k.state.Builds = append(k.state.Builds, sharedBuild{Build{Exec: exec, Request: request, Image: image, Started: k.now().UTC()}, container})
	k.save()
	k.mu.Unlock()
	if why = p.Ensure(ctx); why == "" {
		why = p.Connect(ctx, container)
	}
	if why != "" {
		k.Abandon(exec)
		return "", why
	}
	return p.Names().Address(), ""
}

// knows reports whether exec is on record, running or ended.
func (k *Keeper) knows(exec string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.ContainsFunc(k.state.Builds, func(b sharedBuild) bool { return b.Exec == exec })
}

func (k *Keeper) pullLater(p *Plane) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.pulling {
		return
	}
	k.pulling = true
	go func() {
		if why := p.PullImage(context.Background()); why != "" {
			k.log.Warn("system-runner's shared builder: " + why)
		}
		k.mu.Lock()
		k.pulling = false
		k.mu.Unlock()
	}()
}

// Abandon forgets a build that did not start.
func (k *Keeper) Abandon(exec string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.state.Builds = slices.DeleteFunc(k.state.Builds, func(b sharedBuild) bool { return b.Exec == exec })
	k.save()
}

// Runs reports whether exec is a shared build that has not ended.
func (k *Keeper) Runs(exec string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.ContainsFunc(k.state.Builds, func(b sharedBuild) bool { return b.Exec == exec && !b.Ended })
}

// End notes the layers the build exec used, takes its container off the build
// network when no other build runs in it, and deletes what nothing needs.
func (k *Keeper) End(ctx context.Context, exec string) {
	k.cleaning.Lock()
	records, err := k.records(ctx)
	k.mu.Lock()
	i := slices.IndexFunc(k.state.Builds, func(b sharedBuild) bool { return b.Exec == exec && !b.Ended })
	if i < 0 {
		k.mu.Unlock()
		k.cleaning.Unlock()
		return
	}
	b := &k.state.Builds[i]
	b.Ended, b.EndedAt = true, k.now().UTC()
	if err == nil {
		k.note(records, i)
	} // else nil: whatever was used since it started stays
	container := b.Container
	busy := slices.ContainsFunc(k.state.Builds, func(o sharedBuild) bool { return o.Container == container && !o.Ended })
	k.save()
	k.mu.Unlock()
	k.cleaning.Unlock()
	if !busy {
		p := k.plane()
		argv, err := k.docker.Argv.NetworkDisconnect(p.Names().Network, container)
		if left := p.run(ctx, argv, err); !left.OK() && !Gone(left) && !strings.Contains(left.Detail(), "is not connected") {
			k.log.Warn("system-runner could not take " + container + " off the build network: " + left.Detail())
		}
	}
	k.Clean(ctx, false)
}

// note writes down the layers of the build at i; called with mu held.
func (k *Keeper) note(records []Record, i int) {
	b := &k.state.Builds[i]
	b.Layers = UsedSince(records, b.Started)
	before := -1
	for j, o := range k.state.Builds {
		if j != i && o.Image == b.Image && o.Layers != nil && o.Started.Before(b.Started) &&
			(before < 0 || o.Started.After(k.state.Builds[before].Started)) {
			before = j
		}
	}
	if before >= 0 {
		b.Reused = Reused(records, k.state.Builds[before].Build, b.Build)
	}
}

// Pin replaces the pins. An empty list is no answer and changes nothing.
func (k *Keeper) Pin(pins []string) {
	if len(pins) == 0 {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.state.Pins = slices.Clone(pins)
	k.save()
}

// Cleaned is what one clean-up did, or would do.
type Cleaned struct {
	Kept, Deleted int
	Bytes         int64
	// Skipped is why nothing was decided; Err is what docker or the builder said.
	Skipped, Err string
}

func (c Cleaned) String() string {
	switch {
	case c.Err != "":
		return c.Err
	case c.Skipped != "":
		return "nothing deleted: " + c.Skipped
	}
	return fmt.Sprintf("kept %d layers, deleted %d (%s)", c.Kept, c.Deleted, pulls.GiB(c.Bytes))
}

// Clean deletes what Keep does not name; a dry run only counts it.
func (k *Keeper) Clean(ctx context.Context, dryRun bool) (out Cleaned) {
	k.cleaning.Lock()
	defer k.cleaning.Unlock()
	defer func() {
		if out.Err != "" {
			k.log.Warn("system-runner could not clean its builder's store: " + out.Err)
		} else if out.Deleted > 0 && !dryRun {
			k.log.Info("system-runner cleaned its builder's store: " + out.String())
		}
	}()
	if b := k.plane().Builder(ctx); b.Presence != Present || b.Status != "running" {
		return Cleaned{Skipped: "the builder does not run"}
	}
	users, known := k.plane().Users(ctx)
	if !known {
		return Cleaned{Skipped: "docker cannot say who uses the builder"}
	}
	if why := k.stranger(users); why != "" {
		return Cleaned{Skipped: why}
	}
	for round := 0; ; round++ {
		records, err := k.records(ctx)
		if err != nil {
			out.Err = err.Error()
			return out
		}
		if round == 0 {
			k.settle(records, users)
		}
		keep, why := k.keep(records)
		if why != "" {
			out.Skipped = why
			return out
		}
		doomed := Doomed(records, keep)
		out.Kept = len(records) - len(doomed)
		if round == 0 {
			for _, r := range records {
				if slices.Contains(doomed, r.ID) {
					out.Bytes += r.Size
				}
			}
		}
		if dryRun {
			out.Deleted = len(doomed)
			return out
		}
		// A layer goes only once the layers above it are gone, so look again, a few times.
		if len(doomed) == 0 || round == 3 {
			return out
		}
		for batch := range slices.Chunk(doomed, cleanBatch) {
			// Asked again right before: a build may have begun since the look.
			if keep, why = k.keep(records); why != "" {
				out.Skipped = why
				return out
			}
			batch = slices.DeleteFunc(slices.Clone(batch), func(id string) bool { return keep[id] })
			if len(batch) == 0 {
				continue
			}
			command := []string{"buildctl", "prune", "--all"}
			for _, id := range batch {
				command = append(command, "--filter", "id=="+id)
			}
			if pruned := k.exec(ctx, command); !pruned.OK() {
				out.Err = "buildctl prune: " + pruned.Detail()
				return out
			}
			if round == 0 {
				out.Deleted += len(batch)
			}
		}
	}
}

// keep is Keep for the builds and pins of now, after it forgot the builds that
// keep nothing any more; why nothing may be decided otherwise.
func (k *Keeper) keep(records []Record) (map[string]bool, string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.state.Pins) == 0 {
		return nil, "no pins were given yet"
	}
	if k.open == nil {
		return nil, "the open release requests are not known"
	}
	unknown := false
	builds := make([]Build, len(k.state.Builds))
	for i, b := range k.state.Builds {
		builds[i] = b.Build
	}
	current := CurrentBuilds(builds, func(request string) bool {
		open, known := k.open(request)
		unknown = unknown || !known
		return open
	})
	if unknown {
		return nil, "the open release requests are not known yet"
	}
	if len(current) < len(builds) {
		k.state.Builds = slices.DeleteFunc(k.state.Builds, func(b sharedBuild) bool {
			return !slices.ContainsFunc(current, func(c Build) bool { return c.Exec == b.Exec })
		})
		k.save()
	}
	return Keep(records, k.state.Pins, current), ""
}

// lostAfter is how long a build may be on record without its container on the
// build network: Begin records it first and then connects it.
const lostAfter = 10 * time.Minute

// settle ends the builds whose container went without a word, and notes the
// layers of the ended ones the builder did not list at their end, so that
// neither keeps all that was used since it started.
func (k *Keeper) settle(records []Record, users []string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	changed := false
	for i := range k.state.Builds {
		b := &k.state.Builds[i]
		if !b.Ended && !slices.Contains(users, b.Container) && k.now().Sub(b.Started) > lostAfter {
			b.Ended, b.EndedAt = true, k.now().UTC()
		}
		if b.Ended && b.Layers == nil {
			k.note(records, i)
			changed = true
		}
	}
	if changed {
		k.save()
	}
}

// stranger is why the store is left alone: a container builds on it that the
// keeper has not on record (an IMAGE_BUILD lease's).
func (k *Keeper) stranger(users []string) string {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, user := range users {
		if !slices.ContainsFunc(k.state.Builds, func(b sharedBuild) bool { return b.Container == user }) {
			return user + " builds on it"
		}
	}
	return ""
}

func (k *Keeper) records(ctx context.Context) ([]Record, error) {
	listed := k.exec(ctx, []string{"buildctl", "du", "--verbose", "--format", "{{json .}}"})
	if !listed.OK() {
		return nil, fmt.Errorf("buildctl du: %s", listed.Detail())
	}
	if listed.StdoutTruncated {
		return nil, fmt.Errorf("buildctl du answered more than the runner reads")
	}
	return ParseRecords(listed.Stdout)
}

func (k *Keeper) exec(ctx context.Context, command []string) runner.DockerResult {
	argv, err := k.docker.Argv.Exec(k.plane().Names().Builder, command)
	if err != nil {
		return runner.DockerResult{ExitCode: -1, Stderr: err.Error()}
	}
	return k.docker.RunWithin(ctx, argv, cleanDeadline)
}

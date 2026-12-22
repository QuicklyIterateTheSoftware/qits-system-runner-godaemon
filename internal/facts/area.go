package facts

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/otlp"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// NodeRecordsPrefix and TargetIDAttribute name the target's own node-record
// bucket: qits-target-<runner id>, with qits.target.id beside the resource.
// Java: SystemRunnerDomain.NODE_RECORDS_PREFIX, TARGET_ID.
const (
	NodeRecordsPrefix = "qits-target-"
	TargetIDAttribute = "qits.target.id"
)

// ListDeadline bounds the facts area's own listing of the lease containers.
const ListDeadline = 10 * time.Second

// NodeRecorder is where the area ships its node records: the otlp area's
// NodeRecords (Java: RunnerSession.nodeRecords).
type NodeRecorder interface {
	NodeRecords(serviceName string, resource []otlp.Attr) (otlp.Records, error)
}

// Options is the area's collaborators and seams; every field is optional.
type Options struct {
	// Records ships the docker events and kernel lines; nil ships nothing
	// (the readers still run, as the Java's do with telemetry off).
	Records NodeRecorder
	// Builder is the build plane's builder container id, "" for none (qits-3739).
	Builder func() string
	// Budget is the builder's cap and width now (qits-3957); nil is the
	// environment's: the operator's width or one, x 8 GiB.
	Budget Budget
	// KVM replaces the host's probe (tests).
	KVM KVMProbe
	// Stream, Sleep and Now replace the readers' process, wait and clock (tests).
	Stream StreamFunc
	Sleep  SleepFunc
	Now    func() time.Time
}

// Area is the facts area: what the runner observes on its node.
type Area struct {
	env     runner.Env
	o       Options
	log     *slog.Logger
	sampler *Sampler
	kvm     KVMProbe

	mu       sync.Mutex
	started  bool
	stopped  bool
	events   *ContainerEvents
	kernel   *KernelLog
	lastSeen []Seen
}

var _ Facts = (*Area)(nil)

// New is the area over env.
func New(env runner.Env, o Options) *Area {
	budget := o.Budget
	if budget == nil {
		width := env.Runner.Buildkit.ConcurrentBuilds
		if width <= 0 {
			width = 1
		}
		budget = func() (int64, int, bool) { return int64(width) * MemoryPerBuild, width, true }
	}
	kvm := o.KVM
	if kvm == nil {
		kvm = HostKVM
	}
	return &Area{env: env, o: o, log: env.Logger(area), kvm: kvm,
		sampler: NewSampler(env.Runner.Cgroup, o.Builder, budget)}
}

// MemoryPerBuild is what one image build may take in the builder (qits-3957),
// the environment budget's unit. Java: BuildkitSettings.MEMORY_PER_BUILD.
const MemoryPerBuild int64 = 8 << 30

// Sampler is the area's memory sampler.
func (a *Area) Sampler() *Sampler { return a.sampler }

// Start runs ContainerEvents and KernelLog on goroutines of their own, once:
// they are the node's, not the connection's.
func (a *Area) Start(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.started || a.stopped {
		return
	}
	a.started = true
	records := otlp.Off
	if a.o.Records != nil {
		id := a.env.Settings.RunnerID
		r, err := a.o.Records.NodeRecords(NodeRecordsPrefix+id, []otlp.Attr{{Key: TargetIDAttribute, Value: id}})
		if err != nil {
			a.log.Warn("system-runner ships no docker events or kernel lines: " + err.Error())
			return
		}
		records = r
	}
	// the readers outlive a session's context: they end at Stop
	base := context.WithoutCancel(ctx)
	a.events = NewContainerEvents(a.env.Settings.DockerBinary, a.env.Settings.RunnerID, a.env.Settings.StateDir,
		records, a.o.Stream, a.o.Now, a.o.Sleep, EventsHold, a.log)
	a.kernel = NewKernelLog(a.env.Runner.KernelLog, a.env.Settings.StateDir, records, a.o.Now, a.o.Sleep,
		KernelRetry, KernelPoll, a.sampler.LeasesOfContainer, a.log)
	a.events.Start(base)
	a.kernel.Start(base)
}

// Stop ends the readers.
func (a *Area) Stop() {
	a.mu.Lock()
	a.stopped = true
	events, kernel := a.events, a.kernel
	a.mu.Unlock()
	var wg sync.WaitGroup
	if events != nil {
		wg.Add(1)
		go func() { defer wg.Done(); events.Close() }()
	}
	if kernel != nil {
		wg.Add(1)
		go func() { defer wg.Done(); kernel.Close() }()
	}
	wg.Wait()
}

// KVM reports a usable kvm device (the Hello's kvm capability).
func (a *Area) KVM() bool {
	_, ok := a.kvm()
	return ok
}

// KVMDevice is the node's kvm device for a lease that requires one, probed at
// each ask (the leases area's KVMDevices port).
func (a *Area) KVMDevice() (path string, gid int, ok bool) {
	d, ok := a.kvm()
	return d.Path, d.GID, ok
}

// CgroupDriver takes docker info's CgroupDriver.
func (a *Area) CgroupDriver(driver string) { a.sampler.Driver(driver) }

// NodeMemory is the node's facts at the last sample (Enrich samples before
// every inventory); nil when none could be read.
func (a *Area) NodeMemory(context.Context) *protocol.NodeMemory { return a.sampler.Node() }

// Enrich samples the node and every lease container (one docker ps of this
// runner's lease containers, then file reads), and adds each lease's
// oomKills, oomEvents and memoryPeakBytes to its report. oomKilled and
// memoryLimitBytes are docker's, which the leases' look already set. A
// listing docker did not answer samples nothing new: the last samples stand.
func (a *Area) Enrich(ctx context.Context, reports []protocol.LeaseReport) []protocol.LeaseReport {
	if seen, err := a.list(ctx); err == nil {
		a.mu.Lock()
		a.lastSeen = seen
		a.mu.Unlock()
		a.sampler.Sample(seen)
	} else {
		a.log.Debug("system-runner samples no lease memory this look: " + err.Error())
	}
	for i := range reports {
		m := a.sampler.Lease(reports[i].LeaseID)
		reports[i].OOMKills, reports[i].OOMEvents, reports[i].MemoryPeakBytes = m.OOMKills, m.OOMEvents, m.MemoryPeakBytes
	}
	return reports
}

// listFormat is a lease container's full id, state, lease and slot type.
var listFormat = `{{.ID}}|{{.State}}|{{.Label "` + identity.WorkLabel() + `"}}|{{.Label "` + names.SlotTypeLabel() + `"}}`

// ListArgv is ps -a of this runner's lease containers, full ids.
func ListArgv(d *runner.Docker, targetID string) ([]string, error) {
	owner, err := docker.RequireReferenceOf("runner", targetID)
	if err != nil {
		return nil, err
	}
	argv, err := d.Argv.PsFiltered(true, []string{docker.LabelFilter(identity.OwnerLabel(), owner),
		"label=" + identity.WorkLabel()}, listFormat)
	if err != nil {
		return nil, err
	}
	return append(argv, "--no-trunc"), nil
}

func (a *Area) list(ctx context.Context) ([]Seen, error) {
	d := a.env.Docker
	if d == nil {
		return nil, errNoDocker
	}
	argv, err := ListArgv(d, a.env.Settings.RunnerID)
	if err != nil {
		return nil, err
	}
	r := d.RunWithin(ctx, argv, min(ListDeadline, d.Deadline))
	if !r.OK() {
		return nil, &listError{r.Detail()}
	}
	var seen []Seen
	for _, line := range strings.Split(r.Stdout, "\n") {
		f := strings.Split(strings.TrimSpace(line), "|")
		if len(f) != 4 || f[0] == "" || f[2] == "" {
			continue
		}
		seen = append(seen, Seen{ID: f[0], State: f[1], LeaseID: f[2], SlotType: f[3]})
	}
	return seen, nil
}

type listError struct{ detail string }

func (e *listError) Error() string { return "could not list the lease containers: " + e.detail }

var errNoDocker = &listError{"no docker"}

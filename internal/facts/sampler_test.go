package facts

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// The memory facts over a fake cgroup tree in a temp dir (Java: MemorySamplerTest).

const (
	id1       = "aaaa1111bbbb2222cccc3333dddd4444eeee5555ffff6666aaaa7777bbbb8888"
	id2       = "1234123412341234123412341234123412341234123412341234123412341234"
	id3       = "5678567856785678567856785678567856785678567856785678567856785678"
	builderID = "9b1d2c3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b1c"
	mib       = int64(1) << 20
)

type tree struct {
	t         *testing.T
	tmp, root string
	vmstat    string
}

func newTree(t *testing.T) *tree {
	tmp := t.TempDir()
	tr := &tree{t: t, tmp: tmp, root: filepath.Join(tmp, "host-cgroup"), vmstat: filepath.Join(tmp, "vmstat")}
	tr.mkdir(tr.root)
	tr.write(tr.vmstat, "nr_free_pages 12345\noom_kill 297\nnr_foo 1\n")
	return tr
}

func (tr *tree) mkdir(p string) string {
	tr.t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		tr.t.Fatal(err)
	}
	return p
}

func (tr *tree) write(p, text string) string {
	tr.t.Helper()
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		tr.t.Fatal(err)
	}
	return p
}

func (tr *tree) rm(p string) {
	tr.t.Helper()
	if err := os.RemoveAll(p); err != nil {
		tr.t.Fatal(err)
	}
}

func (tr *tree) events(dir string, oom, oomKill int64) {
	tr.write(filepath.Join(dir, "memory.events"),
		fmt.Sprintf("low 0\nhigh 0\nmax 4\noom %d\noom_kill %d\noom_group_kill 0\n", oom, oomKill))
}

func (tr *tree) peak(dir string, bytes int64) {
	tr.write(filepath.Join(dir, "memory.peak"), fmt.Sprintf("%d\n", bytes))
}

func (tr *tree) scope(id string) string {
	return tr.mkdir(filepath.Join(tr.root, "system.slice", "docker-"+id+".scope"))
}

// sampler reads no CPU count (Java: the two-path CgroupSettings) and no builder figure.
func (tr *tree) sampler() *Sampler { return samplerOf(tr.root, tr.vmstat, "", nil) }

func samplerOf(root, vmstat, online string, budget Budget) *Sampler {
	return NewSampler(settings.Cgroup{HostCgroup: root, Vmstat: vmstat, CPUOnline: online}, nil, budget)
}

func running(lease, id string) Seen {
	return Seen{ID: id, LeaseID: lease, State: "running", SlotType: "IMAGE_BUILD"}
}
func exited(lease, id string) Seen {
	return Seen{ID: id, LeaseID: lease, State: "exited", SlotType: "IMAGE_BUILD"}
}
func seen(lease, id, state, slot string) Seen {
	return Seen{ID: id, LeaseID: lease, State: state, SlotType: slot}
}

func i64(v int64) *int64     { return &v }
func f64(v float64) *float64 { return &v }
func iptr(v int) *int        { return &v }
func lm(k, e, p *int64) LeaseMemory {
	return LeaseMemory{OOMKills: k, OOMEvents: e, MemoryPeakBytes: p}
}

func eq(t *testing.T, got, want any, why ...any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%v\n got  %s\n want %s", fmt.Sprint(why...), show(got), show(want))
	}
}

func show(v any) string {
	switch x := v.(type) {
	case *protocol.NodeMemory:
		if x == nil {
			return "nil"
		}
		return fmt.Sprintf("%+v", nodeView(*x))
	case LeaseMemory:
		return fmt.Sprintf("{kills %s events %s peak %s}", p(x.OOMKills), p(x.OOMEvents), p(x.MemoryPeakBytes))
	case *int64:
		return p(x)
	case *float64:
		if x == nil {
			return "nil"
		}
		return fmt.Sprint(*x)
	}
	return fmt.Sprintf("%#v", v)
}

func p(v *int64) string {
	if v == nil {
		return "nil"
	}
	return fmt.Sprint(*v)
}

func nodeView(n protocol.NodeMemory) map[string]any {
	out := map[string]any{}
	add := func(k string, v any) {
		switch x := v.(type) {
		case *int64:
			if x != nil {
				out[k] = *x
			}
		case *int:
			if x != nil {
				out[k] = *x
			}
		case *float64:
			if x != nil {
				out[k] = *x
			}
		}
	}
	add("nodeOomKills", n.NodeOOMKills)
	add("kernelOomKills", n.KernelOOMKills)
	add("memoryMax", n.MemoryMaxBytes)
	add("memoryTotal", n.MemoryTotalBytes)
	add("builderMemory", n.BuilderMemoryBytes)
	add("builderBuilds", n.BuilderConcurrentBuilds)
	add("available", n.MemoryAvailableBytes)
	add("swapTotal", n.SwapTotalBytes)
	add("swapFree", n.SwapFreeBytes)
	add("pressure300", n.MemoryPressureFullAvg300)
	add("cpus", n.CPUCount)
	add("load1", n.CPULoad1)
	add("cpuPressure", n.CPUPressureSomeAvg10)
	add("ioPressure", n.IOPressureFullAvg60)
	return out
}

// ---- the reader ----------------------------------------------------------------------------------

func TestTheReaderReadsTheCountersPeakAndLimitAndAnswersNilForAnythingElse(t *testing.T) {
	tr := newTree(t)
	dir := tr.mkdir(filepath.Join(tr.tmp, "lease"))
	if r := readCgroup(dir); r.events || r.peak != nil || r.maxBytes != nil {
		t.Fatalf("%+v", r)
	}
	tr.events(dir, 3, 2)
	tr.write(filepath.Join(dir, "memory.peak"), "4294967296\n")
	tr.write(filepath.Join(dir, "memory.max"), "max\n")
	r := readCgroup(dir)
	eq(t, []any{r.oom, r.oomKill, r.peak, r.maxBytes}, []any{i64(3), i64(2), i64(4 << 30), (*int64)(nil)}, "no limit is no number")

	tr.write(filepath.Join(dir, "memory.max"), "8589934592\n")
	tr.write(filepath.Join(dir, "memory.peak"), "garbage\n")
	tr.write(filepath.Join(dir, "memory.events"), "low 0\nhigh 0\n")
	r = readCgroup(dir)
	eq(t, []any{r.events, r.oom, r.oomKill, r.peak, r.maxBytes}, []any{true, (*int64)(nil), (*int64)(nil), (*int64)(nil), i64(8 << 30)})

	eq(t, vmstatOOMKills(tr.vmstat), i64(297))
	eq(t, vmstatOOMKills(filepath.Join(tr.tmp, "no-vmstat")), (*int64)(nil))
	eq(t, counter("oom 1\noom_kill 5\noom_group_kill 0\n", "oom_kill"), i64(5), "not oom")

	meminfo := tr.write(filepath.Join(tr.tmp, "meminfo"), "MemTotal:       16369608 kB\nMemFree:         1234567 kB\nMemAvailable:    9876543 kB\n"+
		"SwapTotal:       2097148 kB\nSwapFree:         524287 kB\n")
	eq(t, meminfoBytes(meminfo, "MemTotal"), i64(16369608*1024))
	eq(t, meminfoBytes(filepath.Join(tr.tmp, "no-meminfo"), "MemTotal"), (*int64)(nil), "unreadable is nil")
	eq(t, meminfoBytes(tr.write(filepath.Join(tr.tmp, "no-total"), "MemFree: 1 kB\n"), "MemTotal"), (*int64)(nil), "absent is nil")
	eq(t, meminfoBytes(meminfo, "MemAvailable"), i64(9876543*1024))
	eq(t, meminfoBytes(meminfo, "SwapTotal"), i64(2097148*1024))
	eq(t, meminfoBytes(meminfo, "SwapFree"), i64(524287*1024))
	noSwap := tr.write(filepath.Join(tr.tmp, "no-swap"), "MemTotal: 1 kB\nSwapTotal:       0 kB\nSwapFree:        0 kB\n")
	eq(t, meminfoBytes(noSwap, "SwapTotal"), i64(0), "no swap is a real answer")
	eq(t, meminfoBytes(noSwap, "SwapFree"), i64(0))

	psi := tr.write(filepath.Join(tr.tmp, "pressure-memory"), "some avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"+
		"full avg10=1.23 avg60=4.56 avg300=7.89 total=12345\n")
	eq(t, pressure(psi, "full", "avg300"), f64(7.89))
	eq(t, pressure(filepath.Join(tr.tmp, "no-pressure"), "full", "avg300"), (*float64)(nil))
	for _, none := range []string{"NaN", "Infinity", "-1.0"} {
		f := tr.write(filepath.Join(tr.tmp, "pressure-none"), "full avg60="+none+" total=0\n")
		eq(t, pressure(f, "full", "avg60"), (*float64)(nil), none)
	}
	eq(t, pressure(tr.write(filepath.Join(tr.tmp, "no-full"), "some avg10=0.00 avg300=0.00 total=0\n"), "full", "avg300"),
		(*float64)(nil), "missing the full line is nil")
	eq(t, pressure(tr.write(filepath.Join(tr.tmp, "garbled"), "full avg10=1.23 avg300=garbage\n"), "full", "avg300"),
		(*float64)(nil), "a malformed value is nil")
	eq(t, pressure(tr.write(filepath.Join(tr.tmp, "fullish"), "fullx avg300=1.00\n"), "full", "avg300"),
		(*float64)(nil), "the first field matches exactly")
}

// ---- the node ------------------------------------------------------------------------------------

func TestAnLxcsRootCarriesTheNodeCounterAndItsLimit(t *testing.T) {
	tr := newTree(t)
	tr.events(tr.root, 9, 292)
	tr.write(filepath.Join(tr.root, "memory.max"), "34359738368\n")
	tr.write(filepath.Join(tr.tmp, "meminfo"), "MemTotal:       16777216 kB\n")
	s := tr.sampler()
	s.Sample(nil)
	eq(t, s.Node(), &protocol.NodeMemory{NodeOOMKills: i64(292), KernelOOMKills: i64(297), MemoryMaxBytes: i64(32 << 30),
		MemoryTotalBytes: i64(16777216 * 1024)})
}

func TestABareHostsRootHasNoMemoryEventsAndOnlyTheKernelsCountAndTheTotalAreLeft(t *testing.T) {
	tr := newTree(t)
	s := tr.sampler()
	s.Sample(nil)
	eq(t, s.Node(), &protocol.NodeMemory{KernelOOMKills: i64(297)}, "meminfo not readable yet")
	tr.write(filepath.Join(tr.tmp, "meminfo"), "MemTotal:       8388608 kB\n")
	s.Sample(nil)
	eq(t, s.Node(), &protocol.NodeMemory{KernelOOMKills: i64(297), MemoryTotalBytes: i64(8388608 * 1024)})
}

func TestTheNodesAvailableMemorySwapAndPressureRideBesideTheRest(t *testing.T) {
	tr := newTree(t)
	tr.events(tr.root, 9, 292)
	tr.write(filepath.Join(tr.root, "memory.max"), "34359738368\n")
	tr.write(filepath.Join(tr.tmp, "meminfo"), "MemTotal:       16777216 kB\nMemAvailable:    8388608 kB\nSwapTotal:       2097152 kB\n"+
		"SwapFree:         524288 kB\n")
	psi := tr.mkdir(filepath.Join(tr.tmp, "pressure"))
	tr.write(filepath.Join(psi, "memory"), "some avg10=0.00 avg60=0.00 avg300=0.00 total=0\nfull avg10=2.50 avg60=3.75 avg300=5.25 total=999\n")
	s := tr.sampler()
	s.Sample(nil)
	eq(t, s.Node(), &protocol.NodeMemory{NodeOOMKills: i64(292), KernelOOMKills: i64(297), MemoryMaxBytes: i64(32 << 30),
		MemoryTotalBytes: i64(16777216 * 1024), MemoryAvailableBytes: i64(8388608 * 1024), SwapTotalBytes: i64(2097152 * 1024),
		SwapFreeBytes: i64(524288 * 1024), MemoryPressureFullAvg300: f64(5.25)})
}

func TestNoTreeAtAllIsNilForEveryCgroupFactNeverAnError(t *testing.T) {
	tr := newTree(t)
	s := samplerOf(filepath.Join(tr.tmp, "not-bound"), tr.vmstat, "", nil)
	s.Sample([]Seen{running("l1", id1)})
	eq(t, s.Node(), &protocol.NodeMemory{KernelOOMKills: i64(297)})
	eq(t, s.Lease("l1"), LeaseMemory{})
	eq(t, s.resolve(id1), "")

	nothing := samplerOf(filepath.Join(tr.tmp, "not-bound"), filepath.Join(tr.tmp, "no-vmstat"), "", nil)
	nothing.Sample(nil)
	eq(t, nothing.Node(), (*protocol.NodeMemory)(nil), "nothing read is no node, not a node of nils")
}

func TestTheBuildersCapAndWidthAreReportedWhetherOrNotAnythingElseIsRead(t *testing.T) {
	tr := newTree(t)
	s := samplerOf(filepath.Join(tr.tmp, "not-bound"), filepath.Join(tr.tmp, "no-vmstat"), "",
		func() (int64, int, bool) { return 32 << 30, 4, true })
	s.Sample(nil)
	eq(t, s.Node(), &protocol.NodeMemory{BuilderMemoryBytes: i64(32 << 30), BuilderConcurrentBuilds: iptr(4)})

	// the environment's budget when no plane says otherwise: one build, 8 GiB
	a := New(envOf(tr, nil), Options{})
	a.sampler.Sample(nil)
	eq(t, a.NodeMemory(nil).BuilderMemoryBytes, i64(8<<30))
	eq(t, *a.NodeMemory(nil).BuilderConcurrentBuilds, 1)
}

// ---- finding a lease's cgroup --------------------------------------------------------------------

func TestTheSystemdDriversScopeIsTheLeasesCgroup(t *testing.T) {
	tr := newTree(t)
	scope := tr.scope(id1)
	tr.events(scope, 1, 1)
	tr.peak(scope, 512*mib)
	s := tr.sampler()
	s.Driver("systemd")
	s.Sample([]Seen{running("l1", id1)})
	eq(t, s.resolve(id1), scope)
	eq(t, s.Lease("l1"), lm(i64(1), i64(1), i64(512*mib)))
}

func TestTheCgroupfsDriversDirectoryIsTheLeasesCgroup(t *testing.T) {
	tr := newTree(t)
	dir := tr.mkdir(filepath.Join(tr.root, "docker", id1))
	tr.events(dir, 0, 0)
	s := tr.sampler()
	s.Driver("cgroupfs")
	s.Sample([]Seen{running("l1", id1)})
	eq(t, s.resolve(id1), dir)
	eq(t, s.Lease("l1"), lm(i64(0), i64(0), nil))
}

func TestACgroupElsewhereIsFoundByTheBoundedSearchAndNothingDeeper(t *testing.T) {
	tr := newTree(t)
	nested := tr.mkdir(filepath.Join(tr.root, "lxc.payload", "docker.slice", "docker-"+id1+".scope"))
	tr.mkdir(filepath.Join(tr.root, "a", "b", "c", "docker-"+id2+".scope"))
	s := tr.sampler()
	s.Driver("systemd")
	eq(t, s.resolve(id1), nested)
	eq(t, s.resolve(id2), "", "four levels down is past the search")
	eq(t, s.resolve("../"+id1), "")
	eq(t, s.resolve(""), "")
}

// ---- the churn rule ------------------------------------------------------------------------------

func TestThePeakMovesOnlyBy64MiBButEveryOomCounterChangeIsReported(t *testing.T) {
	tr := newTree(t)
	scope := tr.scope(id1)
	tr.events(scope, 0, 0)
	tr.peak(scope, 100*mib)
	s := tr.sampler()
	s.Sample([]Seen{running("l1", id1)})
	eq(t, s.Lease("l1"), lm(i64(0), i64(0), i64(100*mib)))
	tr.peak(scope, 163*mib)
	s.Sample([]Seen{running("l1", id1)})
	eq(t, s.Lease("l1").MemoryPeakBytes, i64(100*mib), "63 MiB more is no news")
	tr.peak(scope, 164*mib)
	s.Sample([]Seen{running("l1", id1)})
	eq(t, s.Lease("l1").MemoryPeakBytes, i64(164*mib), "64 MiB more is")
	tr.peak(scope, 200*mib)
	tr.events(scope, 0, 1)
	s.Sample([]Seen{running("l1", id1)})
	eq(t, s.Lease("l1"), lm(i64(1), i64(0), i64(164*mib)))
	eq(t, Coarse(nil, nil), (*int64)(nil))
	eq(t, Coarse(i64(5), nil), i64(5))
}

// ---- an exited lease -----------------------------------------------------------------------------

func TestAnExitedLeaseKeepsItsLastSampleUntilItIsRecreatedOrGone(t *testing.T) {
	tr := newTree(t)
	scope := tr.scope(id1)
	tr.events(scope, 1, 2)
	tr.peak(scope, 4096*mib)
	s := tr.sampler()
	s.Sample([]Seen{running("l1", id1)})
	tr.rm(scope)
	s.Sample([]Seen{exited("l1", id1)})
	last := lm(i64(2), i64(1), i64(4096*mib))
	eq(t, s.Lease("l1"), last)
	s.Sample([]Seen{running("l1", id1)})
	eq(t, s.Lease("l1"), last, "listed running but its cgroup is gone: kept")
	s.Sample([]Seen{exited("l1", id2)})
	eq(t, s.Lease("l1"), LeaseMemory{}, "recreated under another id: from nothing")
	tr.events(tr.scope(id2), 0, 0)
	s.Sample([]Seen{running("l1", id2)})
	eq(t, s.Lease("l1"), lm(i64(0), i64(0), nil))
	s.Sample(nil)
	eq(t, s.Lease("l1"), LeaseMemory{}, "gone from docker's listing: forgotten")
}

// ---- kills inside a lease (qits-3739) ------------------------------------------------------------

func TestAChildProcessKilledInsideARunningLeaseCountsInItsOomKills(t *testing.T) {
	tr := newTree(t)
	scope := tr.scope(id1)
	tr.events(scope, 0, 0)
	s := tr.sampler()
	s.Sample([]Seen{running("l1", id1)})
	eq(t, s.Lease("l1").OOMKills, i64(0))
	tr.events(scope, 1, 1)
	s.Sample([]Seen{running("l1", id1)})
	eq(t, s.Lease("l1"), lm(i64(1), i64(1), nil))
}

func TestAMainProcessKillTheLookCaughtIsCountedOnceWhenTheLeaseExits(t *testing.T) {
	tr := newTree(t)
	scope := tr.scope(id1)
	tr.events(scope, 0, 0)
	s := tr.sampler()
	s.Sample([]Seen{running("l1", id1)})
	tr.events(scope, 1, 1)
	s.Sample([]Seen{running("l1", id1)})
	tr.rm(scope)
	s.Sample([]Seen{exited("l1", id1)})
	s.Sample([]Seen{exited("l1", id1)})
	eq(t, s.Lease("l1").OOMKills, i64(1))
}

// ---- a lease killed whole (qits-4051) ------------------------------------------------------------

func TestALeaseWhoseCgroupVanishedWhileListedRunningHoldsTheNodesKillsForItsExitedReport(t *testing.T) {
	tr := newTree(t)
	tr.events(tr.root, 0, 131)
	scope := tr.scope(id1)
	tr.events(scope, 0, 0)
	s := tr.sampler()
	s.Sample([]Seen{running("l1", id1)})
	eq(t, s.Node().NodeOOMKills, i64(131))
	eq(t, s.Node().KernelOOMKills, i64(297))

	tr.events(tr.root, 0, 142)
	tr.write(tr.vmstat, "oom_kill 308\n")
	tr.write(filepath.Join(tr.tmp, "meminfo"), "MemTotal:       8388608 kB\n")
	tr.rm(scope)
	s.Sample([]Seen{running("l1", id1)})
	eq(t, s.Node().NodeOOMKills, i64(131), "held: no lease could carry the rise")
	eq(t, s.Node().KernelOOMKills, i64(297), "held")
	eq(t, s.Node().MemoryTotalBytes, i64(8388608*1024), "the rest is fresh")
	eq(t, s.Lease("l1").OOMKills, i64(0))

	s.Sample([]Seen{exited("l1", id1)})
	eq(t, s.Node().NodeOOMKills, i64(142))
	eq(t, s.Node().KernelOOMKills, i64(308))
}

func TestAVanishedCgroupHoldsTheKillsBackOnlyForABoundedNumberOfLooks(t *testing.T) {
	tr := newTree(t)
	scope := tr.scope(id1)
	tr.events(scope, 0, 0)
	s := tr.sampler()
	s.Sample([]Seen{running("l1", id1)})
	tr.write(tr.vmstat, "oom_kill 300\n")
	tr.rm(scope)
	for look := 1; look <= HoldLooks; look++ {
		s.Sample([]Seen{running("l1", id1)})
		eq(t, s.Node().KernelOOMKills, i64(297), "look ", look, " holds")
	}
	s.Sample([]Seen{running("l1", id1)})
	eq(t, s.Node().KernelOOMKills, i64(300), "a docker that never says exited is let go")
}

func TestALeaseWhoseCgroupWasNeverFoundHoldsNothingBack(t *testing.T) {
	tr := newTree(t)
	s := tr.sampler()
	s.Sample([]Seen{running("l1", id1)})
	tr.write(tr.vmstat, "oom_kill 300\n")
	s.Sample([]Seen{running("l1", id1)})
	eq(t, s.Node().KernelOOMKills, i64(300))
}

func TestALeaseStillReadableHoldsNothingBack(t *testing.T) {
	tr := newTree(t)
	scope := tr.scope(id1)
	tr.events(scope, 0, 0)
	s := tr.sampler()
	s.Sample([]Seen{running("l1", id1)})
	tr.events(scope, 1, 1)
	tr.write(tr.vmstat, "oom_kill 298\n")
	s.Sample([]Seen{running("l1", id1)})
	eq(t, s.Node().KernelOOMKills, i64(298), "the lease's rise rides beside it")
	eq(t, s.Lease("l1").OOMKills, i64(1))
}

func TestAContainerIdNamesItsLeaseWhileTheLastLookListedIt(t *testing.T) {
	tr := newTree(t)
	s := tr.sampler()
	if _, ok := s.LeaseOfContainer(id1); ok {
		t.Fatal("nothing listed yet")
	}
	s.Sample([]Seen{running("l1", id1), exited("l2", id2)})
	l, _ := s.LeaseOfContainer(id1)
	eq(t, l, "l1")
	l, _ = s.LeaseOfContainer(id2)
	eq(t, l, "l2", "an exited one too")
	if _, ok := s.LeaseOfContainer(""); ok {
		t.Fatal("no id is no lease")
	}
	s.Sample([]Seen{exited("l2", id2)})
	if _, ok := s.LeaseOfContainer(id1); ok {
		t.Fatal("no longer listed: forgotten")
	}
}

// ---- kills inside a lease's image build (qits-3739) ----------------------------------------------

func (tr *tree) builderScope(oomKill int64) string {
	scope := tr.scope(builderID)
	tr.mkdir(filepath.Join(scope, "buildkit", "k3x0m2q9v8b7n6c5z4l1p0o9i"))
	tr.events(scope, oomKill, oomKill)
	return scope
}

func (tr *tree) builderSampler(ids ...string) *Sampler {
	s := tr.sampler()
	s.Driver("systemd")
	s.builder = func() string {
		if len(ids) > 0 {
			next := ids[0]
			ids = ids[1:]
			return next
		}
		return builderID
	}
	return s
}

func TestAKillInTheBuilderWhileAnImageBuildRunsIsThatLeasesEvenOnceItHasExited(t *testing.T) {
	tr := newTree(t)
	builder := tr.builderScope(0)
	tr.events(tr.scope(id1), 0, 0)
	tr.events(tr.scope(id2), 0, 0)
	s := tr.builderSampler()
	s.Sample([]Seen{seen("build", id1, "running", "IMAGE_BUILD"), seen("ws", id2, "running", "WORKSPACE")})
	eq(t, s.Lease("build").OOMKills, i64(0))

	tr.events(builder, 1, 1)
	tr.rm(filepath.Join(tr.root, "system.slice", "docker-"+id1+".scope"))
	s.Sample([]Seen{seen("build", id1, "exited", "IMAGE_BUILD"), seen("ws", id2, "running", "WORKSPACE")})
	eq(t, s.Lease("build").OOMKills, i64(1))
	eq(t, s.Lease("ws").OOMKills, i64(0), "a workspace sends nothing to the builder")
	s.Sample([]Seen{seen("build", id1, "exited", "IMAGE_BUILD"), seen("ws", id2, "running", "WORKSPACE")})
	eq(t, s.Lease("build").OOMKills, i64(1), "counted once")
}

func TestABuilderKillAddsToTheLeasesOwnAndConcurrentBuildsEachGetIt(t *testing.T) {
	tr := newTree(t)
	builder := tr.builderScope(0)
	own := tr.scope(id1)
	tr.events(own, 0, 0)
	s := tr.builderSampler()
	both := []Seen{seen("a", id1, "running", "IMAGE_BUILD"), seen("b", id2, "running", "IMAGE_BUILD"),
		seen("ws", id3, "running", "WORKSPACE")}
	s.Sample(both)
	tr.events(own, 1, 1)
	tr.events(builder, 2, 2)
	s.Sample(both)
	eq(t, s.Lease("a").OOMKills, i64(3))
	eq(t, s.Lease("a").OOMEvents, i64(1), "its own limit only")
	eq(t, s.Lease("b").OOMKills, i64(2))
	eq(t, s.Lease("ws").OOMKills, (*int64)(nil))
	eq(t, s.LeasesOfContainer(builderID), []string{"a", "b"})
	eq(t, s.LeasesOfContainer(id1), []string{"a"})
	eq(t, s.LeasesOfContainer("f"+id3[1:]), []string(nil))
}

func TestABuilderKillWithNoBuildInItIsNobodysAndTheBaselineDoesNotLinger(t *testing.T) {
	tr := newTree(t)
	builder := tr.builderScope(4)
	s := tr.builderSampler()
	s.Sample([]Seen{seen("a", id1, "running", "IMAGE_BUILD")})
	s.Sample(nil)
	eq(t, s.LeasesOfContainer(builderID), []string(nil))
	tr.events(builder, 5, 5)
	s.Sample([]Seen{seen("b", id2, "running", "IMAGE_BUILD")})
	eq(t, s.Lease("b").OOMKills, (*int64)(nil))
	s.Sample([]Seen{seen("b", id2, "running", "IMAGE_BUILD")})
	eq(t, s.Lease("b").OOMKills, (*int64)(nil))
}

func TestAReplacedBuildersKillsCountFromNothing(t *testing.T) {
	tr := newTree(t)
	tr.builderScope(7)
	s := tr.builderSampler(builderID, id3)
	s.Sample([]Seen{seen("a", id1, "running", "IMAGE_BUILD")})
	tr.rm(filepath.Join(tr.root, "system.slice", "docker-"+builderID+".scope"))
	tr.events(tr.scope(id3), 1, 1)
	s.Sample([]Seen{seen("a", id1, "running", "IMAGE_BUILD")})
	eq(t, s.Lease("a").OOMKills, i64(1))
	eq(t, s.LeasesOfContainer(id3), []string{"a"})
}

func TestOnlyImageBuildDialsTheBuilder(t *testing.T) {
	if !DialsBuilder("IMAGE_BUILD") {
		t.Fatal("IMAGE_BUILD")
	}
	for _, other := range []string{"WORKSPACE", "DESK", "AGENT", "RELEASE", "CI", "NOPE", ""} {
		if DialsBuilder(other) {
			t.Fatal(other)
		}
	}
}

// ---- CPU count and load (qits-3958) --------------------------------------------------------------

func TestTheOnlineListIsCountedRangeByRange(t *testing.T) {
	for text, want := range map[string]*int{"0-23\n": iptr(24), "0-3,8-11\n": iptr(8), "0\n": iptr(1), "0,2,4-6": iptr(5),
		"": nil, "garbage": nil, "3-1": nil, "0-1-2": nil} {
		eq(t, onlineCPUs(text), want, text)
	}
}

func TestTheCPUCountFallsBackToTheProcessorsAndIsNilWhenNeitherAnswers(t *testing.T) {
	tr := newTree(t)
	online := tr.write(filepath.Join(tr.tmp, "online"), "0-3,8-11\n")
	two := func() int { return 2 }
	eq(t, CPUCount(online, two), iptr(8))
	eq(t, CPUCount(filepath.Join(tr.tmp, "no-online"), two), iptr(2))
	eq(t, CPUCount(filepath.Join(tr.tmp, "no-online"), func() int { return 0 }), (*int)(nil))
	eq(t, CPUCount("", two), (*int)(nil), "settings that read no CPU count")
}

func TestTheLoadIsLoadavgsFirstField(t *testing.T) {
	tr := newTree(t)
	eq(t, load1(tr.write(filepath.Join(tr.tmp, "loadavg"), "3.47 2.10 1.05 2/1234 56789\n")), f64(3.47))
	eq(t, load1(filepath.Join(tr.tmp, "no-loadavg")), (*float64)(nil))
	eq(t, load1(tr.write(filepath.Join(tr.tmp, "bad"), "x 1 2\n")), (*float64)(nil))
	eq(t, load1(tr.write(filepath.Join(tr.tmp, "empty"), "")), (*float64)(nil))
}

func TestTheReportedLoadIsRoundedAndMovesOnlyByHalfALoadOrMore(t *testing.T) {
	eq(t, CoarseLoad(nil, f64(3.47)), f64(3.5), "the first is rounded to one decimal")
	eq(t, CoarseLoad(f64(3.5), f64(3.9)), f64(3.5), "0.4 up is no move")
	eq(t, CoarseLoad(f64(3.5), f64(3.01)), f64(3.5), "0.49 down is no move")
	eq(t, CoarseLoad(f64(3.5), f64(4.0)), f64(4.0), "0.5 up moves")
	eq(t, CoarseLoad(f64(3.5), f64(2.94)), f64(2.9), "so does 0.56 down")
	eq(t, CoarseLoad(f64(3.5), nil), (*float64)(nil), "nothing read is no load")
}

func TestTheNodeReportsItsCPUsAndACoarseLoad(t *testing.T) {
	tr := newTree(t)
	online := tr.write(filepath.Join(tr.tmp, "online"), "0-23\n")
	proc := tr.mkdir(filepath.Join(tr.tmp, "proc"))
	loadavg := tr.write(filepath.Join(proc, "loadavg"), "1.23 0.50 0.25 1/100 42\n")
	s := samplerOf(filepath.Join(tr.tmp, "not-bound"), filepath.Join(proc, "vmstat"), online, nil)
	s.Sample(nil)
	eq(t, s.Node(), &protocol.NodeMemory{CPUCount: iptr(24), CPULoad1: f64(1.2)})
	tr.write(loadavg, "1.60 0.50 0.25 1/100 42\n")
	s.Sample(nil)
	eq(t, s.Node().CPULoad1, f64(1.2), "0.4 more is not worth a frame")
	tr.write(loadavg, "1.74 0.50 0.25 1/100 42\n")
	s.Sample(nil)
	eq(t, s.Node().CPULoad1, f64(1.7))
}

// ---- pressure (qits-4386) ------------------------------------------------------------------------

func psi(some10, full60 string) string {
	return "some avg10=" + some10 + " avg60=7.20 avg300=9.29 total=1\n" +
		"full avg10=0.55 avg60=" + full60 + " avg300=5.90 total=2\n"
}

func TestThePressuresAreTheNodesOwnElseTheHostsAndNoneWhereTheKernelHasNone(t *testing.T) {
	tr := newTree(t)
	proc := tr.mkdir(filepath.Join(tr.tmp, "proc"))
	node := tr.mkdir(filepath.Join(tr.tmp, "node"))
	s := samplerOf(node, filepath.Join(proc, "vmstat"), "", nil)
	s.Sample(nil)
	eq(t, s.Node(), (*protocol.NodeMemory)(nil), "no pressure, no figure")

	host := tr.mkdir(filepath.Join(proc, "pressure"))
	tr.write(filepath.Join(host, "cpu"), psi("12.34", "0.00"))
	tr.write(filepath.Join(host, "io"), psi("1.00", "37.04"))
	s.Sample(nil)
	eq(t, s.Node().CPUPressureSomeAvg10, f64(12.3))
	eq(t, s.Node().IOPressureFullAvg60, f64(37.0))

	// the node's own cgroup: the host's file counts disks this node does not use
	tr.write(filepath.Join(node, "cpu.pressure"), psi("40.00", "0.00"))
	tr.write(filepath.Join(node, "io.pressure"), psi("1.00", "4.40"))
	s.Sample(nil)
	eq(t, s.Node().CPUPressureSomeAvg10, f64(40.0))
	eq(t, s.Node().IOPressureFullAvg60, f64(4.4))

	tr.write(filepath.Join(node, "io.pressure"), psi("1.00", "9.30"))
	s.Sample(nil)
	eq(t, s.Node().IOPressureFullAvg60, f64(4.4), "4.9 more is not worth a frame")
	tr.write(filepath.Join(node, "io.pressure"), psi("1.00", "x"))
	tr.rm(filepath.Join(host, "io"))
	s.Sample(nil)
	eq(t, s.Node().IOPressureFullAvg60, (*float64)(nil), "malformed is none")
	eq(t, s.Node().CPUPressureSomeAvg10, f64(40.0), "the cpu's stands")
}

func TestAKernelWithoutPSILeavesBothPressuresNil(t *testing.T) {
	tr := newTree(t)
	tr.write(filepath.Join(tr.tmp, "loadavg"), "0.10 0.10 0.10 1/1 1\n")
	s := tr.sampler()
	s.Sample(nil)
	n := s.Node()
	if n == nil || n.CPULoad1 == nil || n.CPUPressureSomeAvg10 != nil || n.IOPressureFullAvg60 != nil {
		t.Fatalf("%s", show(n))
	}
}

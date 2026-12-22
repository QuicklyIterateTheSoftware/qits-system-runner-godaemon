package facts

import (
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"

	"qits.wohlben.eu/qits-integrations-golib/cgroupmem"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// The sampler's steps and bounds. Java: MemorySampler's constants.
const (
	// PeakStep: the reported peak moves only by this much or more.
	PeakStep int64 = 64 << 20
	// LoadStep: the reported load moves only by this much or more.
	LoadStep = 0.5
	// PressureStep: a reported pressure moves only by this many points or more (qits-4386).
	PressureStep = 5.0
	// HoldLooks: how many looks one vanished lease cgroup holds the node's kill counters back, at most.
	HoldLooks = 3
)

// Seen is one lease container as the facts area's listing has it: its full
// id, lease, docker state and slot type. Java: LeaseContainers.Seen, the
// fields the sampler reads.
type Seen struct {
	ID, LeaseID, State, SlotType string
}

// Running is docker's "running".
func (s Seen) Running() bool { return s.State == "running" }

// LeaseMemory is what an inventory reports of one lease; every field may be nil.
type LeaseMemory struct {
	OOMKills, OOMEvents, MemoryPeakBytes *int64
}

type sample struct {
	containerID, dir string
	memory           LeaseMemory
}

type credit struct {
	containerID string
	kills       int64
}

// Budget is the builder's cap and its gate's width now (qits-2503,
// qits-2568, qits-3957); ok false is none.
type Budget func() (memoryBytes int64, width int, ok bool)

// Sampler is the node's and every lease container's memory facts, sampled
// before each inventory is built (qits-1818), out of the node's cgroup tree the
// runner's container sees read-only. Java: MemorySampler; see its class doc
// for every rule this keeps: a lease's cgroup by docker's driver or a bounded
// search, a stopped lease's last sample kept, the coarse peak, load and
// pressures, the builder's kills credited to the image builds that may have
// had a step in it (qits-3739), and the node's kill counters held while a lease
// listed running has lost its cgroup (qits-4051).
type Sampler struct {
	root, vmstat, meminfo, pressureMemory string
	cpuOnline, loadavg                    string
	pressureCPU, pressureIO               string
	processors                            func() int

	mu       sync.Mutex
	samples  map[string]sample
	holding  map[string]int
	credited map[string]credit
	builder  func() string
	budget   Budget
	driver   string
	node     *protocol.NodeMemory

	builderDir   string
	builderKills *int64
	builderUsers []string

	// idx is read by the kernel log's goroutine while a sample may be reading the tree.
	idx               sync.RWMutex
	leaseByContainer  map[string]string
	builderContainer  string
	builderCandidates []string
}

// NewSampler reads the paths of c. builder is the build plane's builder
// container id ("" none) and budget its cap and width; either may be nil.
func NewSampler(c settings.Cgroup, builder func() string, budget Budget) *Sampler {
	s := &Sampler{
		root: c.HostCgroup, vmstat: c.Vmstat, cpuOnline: c.CPUOnline,
		processors: runtime.NumCPU, builder: builder, budget: budget,
		samples: map[string]sample{}, holding: map[string]int{}, credited: map[string]credit{},
	}
	if c.Vmstat != "" {
		s.meminfo, s.pressureMemory, s.loadavg = c.Meminfo(), c.PressureMemory(), c.Loadavg()
		s.pressureCPU, s.pressureIO = c.Pressure("cpu"), c.Pressure("io")
	}
	return s
}

// Driver takes docker's cgroup driver (systemd, cgroupfs); "" when docker did not say.
func (s *Sampler) Driver(driver string) {
	s.mu.Lock()
	s.driver = strings.TrimSpace(driver)
	s.mu.Unlock()
}

// Sample reads the node's facts and every running lease container's; keeps
// the last sample of a stopped one, forgets a lease that is no longer listed.
func (s *Sampler) Sample(now []Seen) {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := s.node
	s.node = s.readNode()
	vanished := map[string]bool{}
	listed := map[string]bool{}
	containers := map[string]string{}
	for _, seen := range now {
		listed[seen.LeaseID] = true
		if seen.ID != "" && seen.LeaseID != "" {
			containers[seen.ID] = seen.LeaseID
		}
		last, had := s.samples[seen.LeaseID]
		if had && last.containerID != seen.ID {
			delete(s.samples, seen.LeaseID)
			had = false
		}
		if c, ok := s.credited[seen.LeaseID]; ok && c.containerID != seen.ID {
			delete(s.credited, seen.LeaseID)
		}
		if !seen.Running() {
			continue
		}
		dir := ""
		if had && isDir(last.dir) {
			dir = last.dir
		} else {
			dir = s.resolve(seen.ID)
		}
		if dir == "" {
			if had {
				// qits-4051: the cgroup an earlier look read is gone while docker still lists it running
				vanished[seen.ID] = true
			}
			continue
		}
		m := readCgroup(dir)
		if !m.events && m.peak == nil {
			// the container stopped between the listing and the read: keep what the last look saw
			if had {
				vanished[seen.ID] = true
			}
			continue
		}
		before := last.memory
		next := LeaseMemory{OOMKills: before.OOMKills, OOMEvents: before.OOMEvents,
			MemoryPeakBytes: Coarse(before.MemoryPeakBytes, m.peak)}
		if m.oomKill != nil {
			next.OOMKills = m.oomKill
		}
		if m.oom != nil {
			next.OOMEvents = m.oom
		}
		s.samples[seen.LeaseID] = sample{containerID: seen.ID, dir: dir, memory: next}
	}
	for id := range s.samples {
		if !listed[id] {
			delete(s.samples, id)
		}
	}
	for id := range s.credited {
		if !listed[id] {
			delete(s.credited, id)
		}
	}
	s.idx.Lock()
	s.leaseByContainer = containers
	s.idx.Unlock()
	s.sampleBuilder(now)
	s.holdKills(previous, vanished)
}

// holdKills puts the node's kill counters back at previous's while a container
// in vanished has held them fewer than HoldLooks looks (qits-4051).
func (s *Sampler) holdKills(previous *protocol.NodeMemory, vanished map[string]bool) {
	for id := range s.holding {
		if !vanished[id] {
			delete(s.holding, id)
		}
	}
	hold := false
	for id := range vanished {
		s.holding[id]++
		if s.holding[id] <= HoldLooks {
			hold = true
		}
	}
	if !hold || previous == nil || s.node == nil {
		return
	}
	held := *s.node
	if previous.NodeOOMKills != nil {
		held.NodeOOMKills = previous.NodeOOMKills
	}
	if previous.KernelOOMKills != nil {
		held.KernelOOMKills = previous.KernelOOMKills
	}
	s.node = &held
}

// sampleBuilder credits the builder's oom_kill rise to every lease that may
// have had a build in it (qits-3739): a builder-dialing lease running now or at
// the last look and still listed. With no such lease the baseline is dropped.
func (s *Sampler) sampleBuilder(now []Seen) {
	var users []string
	listedIDs := map[string]string{}
	for _, seen := range now {
		if seen.LeaseID == "" || seen.ID == "" {
			continue
		}
		listedIDs[seen.LeaseID] = seen.ID
		if seen.Running() && DialsBuilder(seen.SlotType) && !slices.Contains(users, seen.LeaseID) {
			users = append(users, seen.LeaseID)
		}
	}
	candidates := slices.Clone(users)
	for _, before := range s.builderUsers {
		if _, ok := listedIDs[before]; ok && !slices.Contains(candidates, before) {
			candidates = append(candidates, before)
		}
	}
	sort.Strings(candidates)
	s.builderUsers = users
	if len(candidates) == 0 {
		s.builderKills = nil
		s.idx.Lock()
		s.builderCandidates = nil
		s.idx.Unlock()
		return
	}
	s.idx.Lock()
	s.builderCandidates = candidates
	known := s.builderContainer
	s.idx.Unlock()
	if !isDir(s.builderDir) {
		if !isDir(s.root) {
			return // no tree to read it in: not worth asking
		}
		id := ""
		if s.builder != nil {
			id = s.builder()
		}
		dir := s.resolve(id)
		if dir == "" {
			s.builderDir, s.builderKills = "", nil
			return
		}
		// a builder that replaced the one we knew started from nothing; the first
		// one we see, from whatever it had counted before this runner looked
		replaced := known != "" && known != id
		s.idx.Lock()
		s.builderContainer = id
		s.idx.Unlock()
		s.builderDir = dir
		s.builderKills = nil
		if replaced {
			zero := int64(0)
			s.builderKills = &zero
		}
	}
	m := readCgroup(s.builderDir)
	if m.oomKill == nil {
		return
	}
	kills := *m.oomKill
	if s.builderKills != nil && kills > *s.builderKills {
		delta := kills - *s.builderKills
		for _, lease := range candidates {
			c := s.credited[lease]
			s.credited[lease] = credit{containerID: listedIDs[lease], kills: c.kills + delta}
		}
	}
	s.builderKills = &kills
}

// DialsBuilder reports whether a lease of slotType sends builds to the builder:
// IMAGE_BUILD (SlotPolicy.injectsBuildkitHost).
func DialsBuilder(slotType string) bool { return slotType == string(protocol.SlotImageBuild) }

// LeaseOfContainer is the lease whose container has the full id containerID,
// as the last sample's listing had it, running or not.
func (s *Sampler) LeaseOfContainer(containerID string) (string, bool) {
	if containerID == "" {
		return "", false
	}
	s.idx.RLock()
	defer s.idx.RUnlock()
	l, ok := s.leaseByContainer[containerID]
	return l, ok
}

// LeasesOfContainer is the leases a kill in containerID is theirs: its own
// lease, or (the builder's) every lease a kill there would be credited to now.
func (s *Sampler) LeasesOfContainer(containerID string) []string {
	if l, ok := s.LeaseOfContainer(containerID); ok {
		return []string{l}
	}
	s.idx.RLock()
	defer s.idx.RUnlock()
	if containerID != "" && containerID == s.builderContainer {
		return slices.Clone(s.builderCandidates)
	}
	return nil
}

// Lease is the last sample of leaseID, its oomKills with the builder kills
// credited to it added (qits-3739).
func (s *Sampler) Lease(leaseID string) LeaseMemory {
	s.mu.Lock()
	defer s.mu.Unlock()
	own := s.samples[leaseID].memory
	c, ok := s.credited[leaseID]
	if !ok || c.kills == 0 {
		return own
	}
	kills := c.kills
	if own.OOMKills != nil {
		kills += *own.OOMKills
	}
	own.OOMKills = &kills
	return own
}

// Node is the node's facts at the last sample, nil when none could be read.
func (s *Sampler) Node() *protocol.NodeMemory {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.node == nil {
		return nil
	}
	n := *s.node
	return &n
}

// Coarse is the peak to report: the read one only when it is the first or
// grew by PeakStep.
func Coarse(reported, read *int64) *int64 {
	if read == nil {
		return reported
	}
	if reported == nil || *read-*reported >= PeakStep {
		return read
	}
	return reported
}

// CoarseLoad is the load to report: nil when none was read, else the read one
// rounded to one decimal when it is the first or moved by LoadStep or more.
func CoarseLoad(reported, read *float64) *float64 { return coarseBy(reported, read, LoadStep) }

// CoarsePressure is CoarseLoad with PressureStep (qits-4386).
func CoarsePressure(reported, read *float64) *float64 { return coarseBy(reported, read, PressureStep) }

func coarseBy(reported, read *float64, step float64) *float64 {
	if read == nil {
		return nil
	}
	if reported == nil || math.Abs(*read-*reported) >= step {
		v := javaRound(*read*10) / 10
		return &v
	}
	return reported
}

// javaRound is Java's Math.round: half up.
func javaRound(v float64) float64 { return math.Floor(v + 0.5) }

// CPUCount is the node's online CPUs (qits-3958): the online file's count,
// else processors; nil when online is "" (read no CPU count) or neither answers.
func CPUCount(online string, processors func() int) *int {
	if online == "" {
		return nil
	}
	if text, ok := read(online); ok {
		if n := onlineCPUs(text); n != nil && *n > 0 {
			return n
		}
	}
	if n := processors(); n > 0 {
		return &n
	}
	return nil
}

func (s *Sampler) readNode() *protocol.NodeMemory {
	var n protocol.NodeMemory
	if isDir(s.root) {
		r := readCgroup(s.root)
		n.NodeOOMKills, n.MemoryMaxBytes = r.oomKill, r.maxBytes
	}
	n.KernelOOMKills = vmstatOOMKills(s.vmstat)
	// qits-2362: a root cgroup that is max leaves memoryMax nil, so MemTotal is read unconditionally
	n.MemoryTotalBytes = meminfoBytes(s.meminfo, "MemTotal")
	n.MemoryAvailableBytes = meminfoBytes(s.meminfo, "MemAvailable")
	n.SwapTotalBytes = meminfoBytes(s.meminfo, "SwapTotal")
	n.SwapFreeBytes = meminfoBytes(s.meminfo, "SwapFree")
	n.MemoryPressureFullAvg300 = pressure(s.pressureMemory, "full", "avg300")
	n.CPUCount = CPUCount(s.cpuOnline, s.processors)
	var last protocol.NodeMemory
	if s.node != nil {
		last = *s.node
	}
	n.CPULoad1 = CoarseLoad(last.CPULoad1, load1(s.loadavg))
	n.CPUPressureSomeAvg10 = CoarsePressure(last.CPUPressureSomeAvg10, s.nodePressure("cpu.pressure", s.pressureCPU, "some", "avg10"))
	n.IOPressureFullAvg60 = CoarsePressure(last.IOPressureFullAvg60, s.nodePressure("io.pressure", s.pressureIO, "full", "avg60"))
	if s.budget != nil {
		if memory, width, ok := s.budget(); ok {
			n.BuilderMemoryBytes, n.BuilderConcurrentBuilds = &memory, &width
		}
	}
	// qits-2503: the builder's cap counts as a figure too
	if n == (protocol.NodeMemory{}) {
		return nil
	}
	return &n
}

// nodePressure is the node's own cgroup's PSI file, else the host's
// (qits-4386): inside an LXC the host's also counts disks the node does not use.
func (s *Sampler) nodePressure(own, host, line, window string) *float64 {
	if s.root != "" {
		if v := pressure(filepath.Join(s.root, own), line, window); v != nil {
			return v
		}
	}
	return pressure(host, line, window)
}

// resolve is where the container's cgroup is: the driver's path, else a
// bounded search (cgroupmem.Locate); "" when absent.
func (s *Sampler) resolve(containerID string) string {
	return cgroupmem.Locate(s.root, containerID, s.driver)
}

func isDir(path string) bool {
	if path == "" {
		return false
	}
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

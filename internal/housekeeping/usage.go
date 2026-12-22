package housekeeping

import (
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"qits.wohlben.eu/qits-system-golib/protocol"
)

// HostUsage is the node's live use for the usage frame (qits-3963): CPU busy
// share, memory and the disk docker keeps its data on. Files only, never
// docker. Java: HostUsage.
//
//   - CPU is /proc/stat's cpu line: busy is every field but idle and iowait,
//     over the time since the last sample; the first sample reports no share.
//   - Memory is MemTotal and MemAvailable.
//   - Disk is the filesystem under the state directory (the state volume, in
//     docker's data root): used is size less free blocks, as df counts it.
//
// Nothing here fails: an unreadable source reads as nil.
type HostUsage struct {
	stat, meminfo, cpuOnline, disk string
	processors                     func() int

	mu      sync.Mutex
	lastCPU *[2]int64
}

// NewHostUsage reads stat, meminfo and cpuOnline ("" is none) and the disk under disk ("" is none).
func NewHostUsage(stat, meminfo, cpuOnline, disk string, processors func() int) *HostUsage {
	if processors == nil {
		processors = runtime.NumCPU
	}
	return &HostUsage{stat: stat, meminfo: meminfo, cpuOnline: cpuOnline, disk: disk, processors: processors}
}

// Sample is one sample of every reading; the CPU share is the one since the last call.
func (u *HostUsage) Sample() protocol.Usage {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := protocol.Usage{
		CPUBusyPercent:       u.cpuBusyPercent(),
		CPUCount:             cpuCount(u.cpuOnline, u.processors),
		MemoryTotalBytes:     meminfoBytes(u.meminfo, "MemTotal"),
		MemoryAvailableBytes: meminfoBytes(u.meminfo, "MemAvailable"),
	}
	if u.disk != "" {
		if total, free, ok := diskSpace(u.disk); ok && total > 0 {
			used := max(0, total-free)
			out.DiskTotalBytes, out.DiskUsedBytes = &total, &used
		}
	}
	return out
}

func (u *HostUsage) cpuBusyPercent() *float64 {
	now, ok := CPUTimes(readText(u.stat))
	if !ok {
		return nil
	}
	before := u.lastCPU
	u.lastCPU = &now
	if before == nil {
		return nil
	}
	return BusyPercent(*before, now)
}

// BusyPercent is {total, idle} between two samples as a share, one decimal; nil when no time passed.
func BusyPercent(before, now [2]int64) *float64 {
	total := now[0] - before[0]
	idle := now[1] - before[1]
	if total <= 0 || idle < 0 {
		return nil
	}
	busy := 100.0 * float64(total-min(idle, total)) / float64(total)
	v := math.Round(busy*10) / 10.0
	return &v
}

// CPUTimes is {total, idle} of a /proc/stat-shaped text's cpu line: total is
// user through steal, idle is idle plus iowait. False without such a line or
// when it is malformed.
func CPUTimes(text *string) ([2]int64, bool) {
	if text == nil {
		return [2]int64{}, false
	}
	for _, line := range strings.Split(*text, "\n") {
		parts := strings.Fields(line)
		if len(parts) < 5 || parts[0] != "cpu" {
			continue
		}
		var total, idle int64
		fields := min(len(parts)-1, 8)
		for i := 1; i <= fields; i++ {
			v, err := strconv.ParseInt(parts[i], 10, 64)
			if err != nil || v < 0 {
				return [2]int64{}, false
			}
			total += v
			if i == 4 || i == 5 {
				idle += v
			}
		}
		return [2]int64{total, idle}, true
	}
	return [2]int64{}, false
}

// cpuCount is the online CPUs, else the process's count; nil without an online file.
func cpuCount(online string, processors func() int) *int {
	if online == "" {
		return nil
	}
	if text := readText(online); text != nil {
		if n, ok := OnlineCPUs(*text); ok && n > 0 {
			return &n
		}
	}
	if n := processors(); n > 0 {
		return &n
	}
	return nil
}

// OnlineCPUs counts a cpu list such as 0-3,8,10-11.
func OnlineCPUs(text string) (int, bool) {
	list := strings.TrimSpace(text)
	if list == "" {
		return 0, false
	}
	count := 0
	for _, part := range strings.Split(list, ",") {
		bounds := strings.Split(strings.TrimSpace(part), "-")
		if len(bounds) > 2 {
			return 0, false
		}
		from, err1 := strconv.ParseInt(bounds[0], 10, 64)
		to := from
		var err2 error
		if len(bounds) == 2 {
			to, err2 = strconv.ParseInt(bounds[1], 10, 64)
		}
		if err1 != nil || err2 != nil || from < 0 || to < from {
			return 0, false
		}
		count += int(to - from + 1)
	}
	return count, true
}

// meminfoBytes is the kB value of "<field>: <n> kB", in bytes.
func meminfoBytes(path, field string) *int64 {
	text := readText(path)
	if text == nil {
		return nil
	}
	key := field + ":"
	for _, line := range strings.Split(*text, "\n") {
		parts := strings.Fields(line)
		if len(parts) >= 2 && parts[0] == key {
			kb, err := strconv.ParseInt(parts[1], 10, 64)
			if err != nil {
				return nil
			}
			b := kb * 1024
			return &b
		}
	}
	return nil
}

func readText(path string) *string {
	if path == "" {
		return nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	s := string(b)
	return &s
}

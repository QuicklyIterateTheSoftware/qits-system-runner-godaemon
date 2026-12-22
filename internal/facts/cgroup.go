package facts

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/cgroupmem"
)

// The memory facts one cgroup v2 directory tells (qits-1818), read through
// integrations-golib's cgroupmem: memory.events' oom (this cgroup's own limit
// was hit) and oom_kill (processes the OOM killer took in it or below it),
// memory.peak and memory.max. And the kernel's own counters beside them:
// oom_kill out of /proc/vmstat, MemTotal, MemAvailable, SwapTotal and SwapFree
// out of /proc/meminfo, PSI lines, the online CPUs and the load. Inside the
// runner's container /proc/meminfo, /proc/pressure and /proc/loadavg report the
// HOST's figures: the kernel does not namespace them. Java: CgroupMemory.
//
// Every read tolerates the file not being there: a cgroup v1 host, a bare
// host's root cgroup, a stopped lease's cgroup, an unreadable file and a
// malformed value all answer nil, never an error.

// cgroupRead is one cgroup's memory facts.
type cgroupRead struct {
	// events is false when memory.events cannot be read at all.
	events         bool
	oom, oomKill   *int64
	peak, maxBytes *int64
}

func readCgroup(dir string) cgroupRead {
	s := cgroupmem.Read(dir)
	r := cgroupRead{peak: s.Peak, maxBytes: s.Max}
	if _, err := os.ReadFile(filepath.Join(dir, "memory.events")); err == nil {
		r.events = true
		if v, ok := s.Events["oom"]; ok {
			r.oom = &v
		}
		if v, ok := s.Events["oom_kill"]; ok {
			r.oomKill = &v
		}
	}
	return r
}

func read(path string) (string, bool) {
	if path == "" {
		return "", false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// counter is the value of the "<key> <n>" line, nil when there is none.
func counter(text, key string) *int64 {
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == key {
			return parseInt(f[1])
		}
	}
	return nil
}

// vmstatOOMKills is oom_kill out of a /proc/vmstat-shaped file.
func vmstatOOMKills(path string) *int64 {
	text, ok := read(path)
	if !ok {
		return nil
	}
	return counter(text, "oom_kill")
}

// meminfoBytes is the kB value of "<field>: <n> kB" in bytes (qits-2362, qits-2844).
func meminfoBytes(path, field string) *int64 {
	text, ok := read(path)
	if !ok {
		return nil
	}
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == field+":" {
			kb := parseInt(f[1])
			if kb == nil {
				return nil
			}
			v := *kb * 1024
			return &v
		}
	}
	return nil
}

// pressure is one value of a PSI file (qits-4386): line is "some" or "full",
// window "avg10", "avg60" or "avg300"; the first field must be line exactly.
// Nil when the kernel has no PSI, the line is missing or the value is no
// measure. Java: CgroupMemory.pressure.
func pressure(path, line, window string) *float64 {
	text, ok := read(path)
	if !ok {
		return nil
	}
	for _, candidate := range strings.Split(text, "\n") {
		f := strings.Fields(candidate)
		if len(f) == 0 || f[0] != line {
			continue
		}
		for _, part := range f {
			if v, ok := strings.CutPrefix(part, window+"="); ok {
				return measure(parseFloat(v))
			}
		}
		return nil
	}
	return nil
}

// onlineCPUs counts a /sys/devices/system/cpu/online-shaped list (qits-3958):
// "0-23" is 24, "0-3,8-11" is 8; nil when malformed.
func onlineCPUs(text string) *int {
	list := strings.TrimSpace(text)
	if list == "" {
		return nil
	}
	count := 0
	for _, part := range strings.Split(list, ",") {
		r := strings.Split(strings.TrimSpace(part), "-")
		if len(r) > 2 {
			return nil
		}
		from := parseInt(r[0])
		to := from
		if len(r) == 2 {
			to = parseInt(r[1])
		}
		if from == nil || to == nil || *from < 0 || *to < *from {
			return nil
		}
		count += int(*to - *from + 1)
	}
	return &count
}

// load1 is the first field of a /proc/loadavg-shaped file (qits-3958).
func load1(path string) *float64 {
	text, ok := read(path)
	if !ok {
		return nil
	}
	f := strings.Fields(text)
	if len(f) == 0 {
		return nil
	}
	return measure(parseFloat(f[0]))
}

// measure is v, or nil for what is no measure (negative, NaN, infinite),
// which would not encode either.
func measure(v *float64) *float64 {
	if v == nil || *v < 0 || math.IsNaN(*v) || math.IsInf(*v, 0) {
		return nil
	}
	return v
}

func parseInt(s string) *int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return nil
	}
	return &v
}

// parseFloat reads Java's Double.parseDouble spellings too: NaN and Infinity.
func parseFloat(s string) *float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return nil
	}
	return &v
}

//go:build linux || darwin

package pulls

import "syscall"

type statfsDisk struct{ path string }

// DiskUnder is the filesystem under path, as the usage frame reads it; unreadable is false.
func DiskUnder(path string) Disk { return statfsDisk{path} }

func (d statfsDisk) read(free bool) (int64, bool) {
	if d.path == "" {
		return 0, false
	}
	var s syscall.Statfs_t
	if err := syscall.Statfs(d.path, &s); err != nil {
		return 0, false
	}
	total := int64(s.Blocks) * int64(s.Bsize)
	if total <= 0 {
		return 0, false
	}
	if free {
		return int64(s.Bfree) * int64(s.Bsize), true
	}
	return total, true
}

func (d statfsDisk) Free() (int64, bool)  { return d.read(true) }
func (d statfsDisk) Total() (int64, bool) { return d.read(false) }

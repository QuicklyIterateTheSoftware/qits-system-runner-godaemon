//go:build linux || darwin || freebsd

package housekeeping

import "syscall"

// diskSpace is the filesystem under path: its size and its free blocks, in bytes.
func diskSpace(path string) (total, free int64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, false
	}
	bsize := int64(st.Bsize)
	return int64(st.Blocks) * bsize, int64(st.Bfree) * bsize, true
}

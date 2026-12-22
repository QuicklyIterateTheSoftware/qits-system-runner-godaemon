//go:build !(linux || darwin || freebsd)

package housekeeping

// diskSpace has no figure on this platform.
func diskSpace(string) (int64, int64, bool) { return 0, 0, false }

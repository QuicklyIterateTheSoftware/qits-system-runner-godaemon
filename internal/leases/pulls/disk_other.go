//go:build !linux && !darwin

package pulls

type noDisk struct{}

// DiskUnder is unreadable here: a disk that cannot be read refuses nothing.
func DiskUnder(string) Disk { return noDisk{} }

func (noDisk) Free() (int64, bool)  { return 0, false }
func (noDisk) Total() (int64, bool) { return 0, false }

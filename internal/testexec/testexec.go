// Package testexec writes executables for tests that also start processes.
//
// A file written with os.WriteFile and run soon after can fail to start with
// "text file busy" (ETXTBSY) when another goroutine forks while the file is
// still open for writing: the forked child holds the write handle until it
// execs (golang/go#22315). It happened in a release build of this module, with
// parallel subtests each writing a fake docker. Holding syscall.ForkLock while
// the file is opened, written and closed means no fork can inherit it.
package testexec

import (
	"os"
	"syscall"
)

// Write writes data to path with mode perm, as os.WriteFile does, so that no
// process forked meanwhile holds it open.
func Write(path string, data []byte, perm os.FileMode) error {
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()
	return os.WriteFile(path, data, perm)
}

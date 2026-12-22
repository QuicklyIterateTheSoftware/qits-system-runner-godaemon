// Package heartbeat is the health file and the `health` subcommand. Java:
// the toolkit's Heartbeat.
//
// Healthy means connected to the host: the runner touches <stateDir>/heartbeat
// when the host acknowledges its Hello and on every Heartbeat it actually sends
// on a connected socket (every 10 s), never while disconnected. A file younger
// than MaxAge is a runner that was talking to its host a moment ago.
package heartbeat

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

const (
	// Arg is the first argument that selects the health answer.
	Arg = "health"
	// File is the heartbeat file's name below the state directory.
	File = "heartbeat"
	// MaxAge is six heartbeat intervals.
	MaxAge = 60 * time.Second

	// Healthy is the exit code of a fresh heartbeat.
	Healthy = 0
	// Unhealthy is a stale or missing heartbeat.
	Unhealthy = 1
	// NoStateDir is a state directory that does not exist.
	NoStateDir = 2
)

// Verdict is the health answer: the exit code and the one line printed.
type Verdict struct {
	Code    int
	Message string
}

// Check reads <stateDir>/heartbeat's mtime against now.
func Check(stateDir string, now time.Time) Verdict {
	if info, err := os.Stat(stateDir); err != nil || !info.IsDir() {
		return Verdict{NoStateDir, "unhealthy: state directory " + stateDir + " does not exist"}
	}
	file := filepath.Join(stateDir, File)
	info, err := os.Stat(file)
	if err != nil {
		return Verdict{Unhealthy, "unhealthy: no heartbeat at " + file + " (never connected)"}
	}
	age := int64(now.Sub(info.ModTime()) / time.Second)
	if age > int64(MaxAge/time.Second) {
		return Verdict{Unhealthy, fmt.Sprintf("unhealthy: last heartbeat %ds ago (limit %ds)", age, int64(MaxAge/time.Second))}
	}
	// A negative age is a clock step between two touches; the file was still written recently.
	return Verdict{Healthy, fmt.Sprintf("healthy: last heartbeat %ds ago", max(0, age))}
}

// Touch creates <stateDir>/heartbeat or sets its mtime to now.
func Touch(stateDir string, now time.Time) error {
	file := filepath.Join(stateDir, File)
	err := os.Chtimes(file, now, now)
	if errors.Is(err, fs.ErrNotExist) {
		f, cerr := os.OpenFile(file, os.O_CREATE|os.O_WRONLY, 0o644)
		if cerr != nil {
			return cerr
		}
		if cerr = f.Close(); cerr != nil {
			return cerr
		}
		return os.Chtimes(file, now, now)
	}
	return err
}

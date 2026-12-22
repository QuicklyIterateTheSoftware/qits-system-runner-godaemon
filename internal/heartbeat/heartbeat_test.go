package heartbeat

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTheHeartbeatVerdicts(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	if v := Check(dir, now); v.Code != Unhealthy || v.Message != "unhealthy: no heartbeat at "+filepath.Join(dir, File)+" (never connected)" {
		t.Fatal(v)
	}
	if err := Touch(dir, now.Add(-10*time.Second)); err != nil {
		t.Fatal(err)
	}
	if v := Check(dir, now); v.Code != Healthy || v.Message != "healthy: last heartbeat 10s ago" {
		t.Fatal(v)
	}
	_ = Touch(dir, now.Add(-60*time.Second))
	if v := Check(dir, now); v.Code != Healthy {
		t.Fatal("the threshold itself is still healthy", v)
	}
	_ = Touch(dir, now.Add(-61*time.Second))
	if v := Check(dir, now); v.Code != Unhealthy || v.Message != "unhealthy: last heartbeat 61s ago (limit 60s)" {
		t.Fatal(v)
	}
	_ = Touch(dir, now.Add(5*time.Second))
	if v := Check(dir, now); v.Message != "healthy: last heartbeat 0s ago" {
		t.Fatal("a clock step", v)
	}
	if v := Check(filepath.Join(dir, "missing"), now); v.Code != NoStateDir {
		t.Fatal(v)
	}
}

func TestTouchCreatesTheFileAndThenMovesItsMtime(t *testing.T) {
	dir := t.TempDir()
	then := time.Now().Add(-time.Hour).Truncate(time.Second)
	_ = Touch(dir, then)
	info, err := os.Stat(filepath.Join(dir, File))
	if err != nil {
		t.Fatal(err)
	}
	_ = Touch(dir, then.Add(time.Minute))
	again, _ := os.Stat(filepath.Join(dir, File))
	if !again.ModTime().After(info.ModTime()) {
		t.Fatal("mtime did not move")
	}
}

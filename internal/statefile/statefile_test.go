package statefile

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestAStateFileIsWrittenWholeAndReadStripped(t *testing.T) {
	f := In(t.TempDir(), "x")
	if _, ok := f.Read(); ok {
		t.Fatal("absent reads as present")
	}
	if err := f.Write("  value "); err != nil {
		t.Fatal(err)
	}
	if v, ok := f.Read(); !ok || v != "value" {
		t.Fatal(v)
	}
	b, _ := os.ReadFile(f.Path)
	if string(b) != "  value \n" {
		t.Fatalf("%q", b)
	}
	if _, err := os.Stat(f.Path + ".tmp"); err == nil {
		t.Fatal("temp left")
	}
	if f.Remove() != nil || f.Remove() != nil {
		t.Fatal("remove")
	}
}

// Two runners write the same state during a hand-over (the old one until it
// exits, the new one from its start): each write has its own temporary file,
// so none fails on the other's rename and none leaves a .tmp behind.
func TestTwoWritersOfOneStateFileNeverTripOverEachOther(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "docker-events.cursor")
	var wg sync.WaitGroup
	errs := make(chan error, 400)
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				if err := WriteAtomic(path, []byte(fmt.Sprintf("%d-%d\n", w, i)), 0o644); err != nil {
					errs <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("a write failed: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "docker-events.cursor" {
		t.Fatalf("the directory holds %v, want only the state file", entries)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v, want 0644", info.Mode().Perm())
	}
}

// Package statefile is one small text file in the state directory, written
// atomically. Java: StateFile.
package statefile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// File is one state file.
type File struct{ Path string }

// In is the file name below dir.
func In(dir, name string) File { return File{Path: filepath.Join(dir, name)} }

// Read is the file's text, stripped, and whether it exists. An unreadable file
// reads as absent, as the Java does.
func (f File) Read() (string, bool) {
	b, err := os.ReadFile(f.Path)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(b)), true
}

// Write replaces the file with text and a newline, through <file>.tmp and a
// rename, so a crash leaves the old content or the new. It never panics; a
// failure is the returned reason.
func (f File) Write(text string) error {
	return WriteAtomic(f.Path, []byte(text+"\n"), 0o644)
}

// Remove deletes the file; an absent one is no error.
func (f File) Remove() error {
	if err := os.Remove(f.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// WriteAtomic writes data to path through a temporary file of its own in the
// same directory and a rename, with perm. It creates the parent directory. The
// temporary name is unique per write: during a hand-over the old and the new
// runner write the same state for a moment, and a shared path+".tmp" let one
// rename the other's file away between its write and its chmod.
func WriteAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmp, perm)
	}
	if werr == nil {
		werr = os.Rename(tmp, path)
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return werr
	}
	return nil
}

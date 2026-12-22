package statefile

import (
	"os"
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

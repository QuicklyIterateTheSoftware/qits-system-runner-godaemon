package wiring

import (
	"slices"
	"testing"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
)

// the real leases area offers what housekeeping protects
var _ interface{ ProtectedImages() []string } = (*leases.Domain)(nil)

type protectingLeases struct {
	*leases.Stub
}

func (protectingLeases) ProtectedImages() []string { return []string{"mirror:1", "probe:1"} }

// Housekeeping's host image cleanup keeps what the leases area's old lease
// images' pass keeps: the node mirror's and the sign-in probe's image among
// them. Java: SystemRunnerDomain.protectedImages.
func TestHousekeepingProtectsTheLeasesAreasKeptImages(t *testing.T) {
	opts := housekeepingOptions(protectingLeases{})
	if opts.ProtectedImages == nil {
		t.Fatal("ProtectedImages is not wired")
	}
	if got := opts.ProtectedImages(); !slices.Equal(got, []string{"mirror:1", "probe:1"}) {
		t.Fatalf("protected %v", got)
	}
}

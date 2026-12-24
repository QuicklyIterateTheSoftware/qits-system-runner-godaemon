package slots

import (
	"regexp"

	"qits.wohlben.eu/qits-system-golib/protocol"
)

// Which retired runner's container and volume a lease may take over: only
// names matching the retired runners' own patterns, so an adopt can never make
// this runner stop, remove or mount anything else on the node. Java:
// LegacyAdoption.

// AdoptNotAllowed is the refusal of any other name. Java: SystemRunnerProtocol.ADOPT_NOT_ALLOWED.
const AdoptNotAllowed = "adopt name not allowed"

var (
	// LegacyWorkspace is qits-workspaces-runner-daemon's workspace container and volume.
	LegacyWorkspace = regexp.MustCompile(`^qits-workspaces-runner-ws-[0-9]+-[0-9a-f]{8}$`)
	// LegacyDesk is qits-projects-desk-runner-daemon's desk container and volume.
	// No lease adopts one any more; a purge may still name such a volume (LegacyPurgeable).
	LegacyDesk = regexp.MustCompile(`^qits-projects-desk-runner-desk-[0-9a-f-]{36}-[0-9a-f]{8}$`)
)

// LegacyPattern is the pattern a type's adopted names must match; nil for a
// type with none (RELEASE, IMAGE_BUILD).
func LegacyPattern(t protocol.SlotType) *regexp.Regexp {
	switch t {
	case protocol.SlotWorkspace:
		return LegacyWorkspace
	}
	return nil
}

// LegacyAllowed reports whether name may be adopted by a lease of type t.
func LegacyAllowed(t protocol.SlotType, name *string) bool {
	p := LegacyPattern(t)
	return name != nil && p != nil && p.MatchString(*name)
}

// LegacyRefusal is AdoptNotAllowed when entry's adopt names anything else.
func LegacyRefusal(entry protocol.LeaseEntry) (string, bool) {
	a := entry.Adopt
	if a == nil || (LegacyAllowed(entry.SlotType, a.Container) && LegacyAllowed(entry.SlotType, a.Volume)) {
		return "", false
	}
	return AdoptNotAllowed, true
}

// LegacyPurgeable reports whether a purges entry may name volume as a retired runner's.
func LegacyPurgeable(volume string) bool {
	return LegacyWorkspace.MatchString(volume) || LegacyDesk.MatchString(volume)
}

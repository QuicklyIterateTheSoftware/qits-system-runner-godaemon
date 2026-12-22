package slots

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"
)

// Java: UserNamespaceProfileTest.

func TestWritesTheDriversProfileAndRewritesAnyOther(t *testing.T) {
	state, sys := t.TempDir(), t.TempDir()
	profile := NewUserNamespaceProfileAt(state, filepath.Join(sys, "absent"))
	file := filepath.Join(state, ProfileFile)
	nested, err := profile.Get(1001)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, file, nested.SeccompProfilePath)
	eq(t, 1001, nested.GID)
	eq(t, "", nested.AppArmorProfile)
	b, _ := os.ReadFile(file)
	eq(t, docker.SeccompProfile, string(b))
	os.WriteFile(file, []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`), 0o644)
	profile.Get(1001)
	b, _ = os.ReadFile(file)
	eq(t, docker.SeccompProfile, string(b), "never another profile")
	left, _ := os.ReadDir(state)
	eq(t, 1, len(left), "no temporary file stays")
}

func TestAnAppArmorHostRunsTheBuilderUnconfined(t *testing.T) {
	state, sys := t.TempDir(), t.TempDir()
	enabled := filepath.Join(sys, "enabled")
	os.WriteFile(enabled, []byte("Y\n"), 0o644)
	profile := NewUserNamespaceProfileAt(state, enabled)
	u, _ := profile.Get(1001)
	eq(t, "unconfined", u.AppArmorProfile)
	os.WriteFile(enabled, []byte("N\n"), 0o644)
	u, _ = profile.Get(1001)
	eq(t, "", u.AppArmorProfile, "the module there but off")
}

func TestAnUnreadableAppArmorStateCountsAsOn(t *testing.T) {
	sys := t.TempDir()
	dir := filepath.Join(sys, "enabled")
	os.Mkdir(dir, 0o755)
	u, _ := NewUserNamespaceProfileAt(t.TempDir(), dir).Get(1001)
	eq(t, "unconfined", u.AppArmorProfile)
}

// Java: LegacyAdoptionTest.

const (
	uuid    = "dc112edc-4360-4a3b-858b-e75d372e708f"
	oldWS   = "qits-workspaces-runner-ws-17-8d45fd1d"
	oldDesk = "qits-projects-desk-runner-desk-" + uuid + "-1a2b3c4d"
)

func adoptEntry(t protocol.SlotType, container, volume *string) protocol.LeaseEntry {
	s := specU(registry+"workspace:1", map[string]string{}, "1000")
	return protocol.LeaseEntry{LeaseID: "l1", SlotType: t, Desired: protocol.DesiredRunning, Spec: &s, SpecHash: ptr("h1"),
		WorkVolume: ptr("ws-1"), Adopt: &protocol.Adopt{Container: container, Volume: volume}}
}

func TestThePatternsAreTheDossiersExactly(t *testing.T) {
	eq(t, "^qits-workspaces-runner-ws-[0-9]+-[0-9a-f]{8}$", LegacyWorkspace.String())
	eq(t, "^qits-projects-desk-runner-desk-[0-9a-f-]{36}-[0-9a-f]{8}$", LegacyDesk.String())
}

func TestARetiredRunnersOwnNamesAreAllowedForTheirKindOnly(t *testing.T) {
	if !LegacyAllowed(protocol.SlotWorkspace, ptr(oldWS)) || !LegacyAllowed(protocol.SlotDesk, ptr(oldDesk)) ||
		LegacyAllowed(protocol.SlotWorkspace, ptr(oldDesk)) || LegacyAllowed(protocol.SlotDesk, ptr(oldWS)) {
		t.Fatal("kinds")
	}
	if _, r := LegacyRefusal(adoptEntry(protocol.SlotWorkspace, ptr(oldWS), ptr(oldWS))); r {
		t.Fatal("ws")
	}
	if _, r := LegacyRefusal(adoptEntry(protocol.SlotDesk, ptr(oldDesk), ptr(oldDesk))); r {
		t.Fatal("desk")
	}
	plain := adoptEntry(protocol.SlotDesk, nil, nil)
	plain.Adopt = nil
	if _, r := LegacyRefusal(plain); r {
		t.Fatal("no adopt, nothing to refuse")
	}
}

func TestEverythingElseIsRefusedAsAdoptNameNotAllowed(t *testing.T) {
	for _, name := range []string{"qits_shared_dot_claude", "qits-system-runner-work-ws-42-1a2b3c4d",
		"qits-workspaces-runner-dot-claude-1a2b3c4d", "qits-workspaces-runner-state-1a2b3c4d",
		"qits-workspaces-runner-ws-" + uuid + "-1a2b3c4d", "qits-workspaces-runner-ws-17-8d45fd1d-x",
		"qits-workspaces-runner-ws-17-8D45FD1D", "qits-workspaces-runner-ws--8d45fd1d", "x-qits-workspaces-runner-ws-17-8d45fd1d",
		"qits-projects-desk-runner-dot-claude-1a2b3c4d", "qits-projects-desk-runner-desk-" + strings.ToUpper(uuid) + "-1a2b3c4d",
		"postgres", ""} {
		if LegacyAllowed(protocol.SlotWorkspace, ptr(name)) || LegacyAllowed(protocol.SlotDesk, ptr(name)) {
			t.Fatal(name)
		}
		for _, e := range []protocol.LeaseEntry{adoptEntry(protocol.SlotWorkspace, ptr(name), ptr(oldWS)), adoptEntry(protocol.SlotWorkspace, ptr(oldWS), ptr(name))} {
			if why, r := LegacyRefusal(e); !r || why != "adopt name not allowed" {
				t.Fatal(name)
			}
		}
	}
	if why, _ := LegacyRefusal(adoptEntry(protocol.SlotWorkspace, nil, ptr(oldWS))); why != AdoptNotAllowed {
		t.Fatal("nil container")
	}
	for _, typ := range []protocol.SlotType{protocol.SlotRelease, protocol.SlotImageBuild} {
		if _, r := LegacyRefusal(adoptEntry(typ, ptr(oldWS), ptr(oldWS))); !r {
			t.Fatal(typ, "has nothing to adopt")
		}
	}
}

func TestOnlyARetiredRunnersVolumeOrOneOfTheseRunnersOwnMayBePurged(t *testing.T) {
	if !LegacyPurgeable(oldWS) || !LegacyPurgeable(oldDesk) || LegacyPurgeable("qits_shared_dot_claude") ||
		LegacyPurgeable("qits-workspaces-runner-dot-claude-1a2b3c4d") || LegacyPurgeable("") {
		t.Fatal("purgeable")
	}
}

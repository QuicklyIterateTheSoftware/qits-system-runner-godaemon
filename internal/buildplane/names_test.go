package buildplane_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/buildplane"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// The area serves the leases area's BuildPlane port.
var _ leases.BuildPlane = (*buildplane.Area)(nil)

// Java: BuildPlaneNamesTest.

const namesTarget = "1a2b3c4d-5e6f-4a1b-8c2d-3e4f5a6b7c8d"

func mustNames(t *testing.T, target string) buildplane.Names {
	t.Helper()
	n, err := buildplane.NamesOf(target)
	if err != nil {
		t.Fatalf("NamesOf(%s): %v", target, err)
	}
	return n
}

func TestTheBuilderNetworkAndStateVolumeAreTheTargetsOwn(t *testing.T) {
	n := mustNames(t, namesTarget)
	for _, c := range [][2]string{
		{"qits-system-runner-buildkitd-1a2b3c4d", n.Builder},
		{"qits-system-runner-build-1a2b3c4d", n.Network},
		{"qits-system-runner-buildkitd-state-1a2b3c4d", n.StateVolume},
		{"tcp://qits-system-runner-buildkitd-1a2b3c4d:1234", n.Address()},
	} {
		if c[0] != c[1] {
			t.Errorf("want %s, got %s", c[0], c[1])
		}
	}
}

func TestTheTeardownIsTheBuilderThenItsNetworkThenItsVolume(t *testing.T) {
	want := []runner.TeardownItem{
		{Kind: runner.TeardownContainer, Name: "qits-system-runner-buildkitd-1a2b3c4d"},
		{Kind: runner.TeardownNetwork, Name: "qits-system-runner-build-1a2b3c4d"},
		{Kind: runner.TeardownVolume, Name: "qits-system-runner-buildkitd-state-1a2b3c4d"},
	}
	if got := mustNames(t, namesTarget).Teardown(); !reflect.DeepEqual(want, got) {
		t.Fatalf("want %v, got %v", want, got)
	}
}

func randomUUID(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func TestNoTargetEverNamesThePlatformsBuilderOrItsVolume(t *testing.T) {
	for i := 0; i < 200; i++ {
		n := mustNames(t, randomUUID(t))
		for _, name := range []string{n.Builder, n.Network, n.StateVolume} {
			if strings.HasPrefix(name, "qits-buildkitd") {
				t.Errorf("%s names the platform's builder", name)
			}
			if !strings.HasPrefix(name, "qits-system-runner-") {
				t.Errorf("%s is not the runner's", name)
			}
			// Java: IDENTITY.ownsName(name)
			if !strings.HasPrefix(name, identity.NamePrefix+"-") {
				t.Errorf("%s is not owned by the runner's identity", name)
			}
		}
		for _, item := range n.Teardown() {
			if strings.HasPrefix(item.Name, "qits-buildkitd") {
				t.Errorf("teardown %v names the platform's builder", item)
			}
		}
	}
}

func TestTheBuildersArgvNeverMentionsThePlatformsBuilder(t *testing.T) {
	ctx := context.Background()
	p, err := buildplane.NewPlane(namesTarget, fakedocker.New().Docker(5*time.Second), nil,
		settings.Buildkit{Image: settings.DefaultBuildkitImage}, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	stamp := p.ConfiguredStamp(ctx)
	argv, err := p.RunArgv(stamp, p.Resolvers(ctx))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range argv {
		if e == "qits-buildkitd" || strings.HasPrefix(e, "qits-buildkitd-state") || strings.HasPrefix(e, "qits-buildkitd:") {
			t.Fatalf("argv mentions the platform's builder: %v", argv)
		}
	}
	want := []string{
		"docker", "run", "-d",
		"--name", "qits-system-runner-buildkitd-1a2b3c4d",
		"--network", "qits-system-runner-build-1a2b3c4d",
		"--label", "qits.system.runner.buildkitd=" + stamp,
		"--privileged",
		"--restart", "unless-stopped",
		"--memory", "8589934592",
		"-v", "qits-system-runner-buildkitd-state-1a2b3c4d:/var/lib/buildkit",
		"-e", "BUILDKITD_TOML=" + p.Toml(),
		"--entrypoint", "/bin/sh",
		"moby/buildkit:v0.33.0",
		"-c", buildplane.Bootstrap,
	}
	if !reflect.DeepEqual(want, argv) {
		t.Fatalf("want %q\n got %q", want, argv)
	}
	if slices.Contains(argv, "qits.system.runner="+namesTarget) {
		t.Fatal("never the owner label: the reconcile would remove the builder")
	}
}

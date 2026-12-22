package nodemirror_test

import (
	"log/slog"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/buildplane"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

var (
	_ nodemirror.Plane      = (*buildplane.Area)(nil)
	_ buildplane.ImageCache = (*nodemirror.Area)(nil)
	_ leases.BuildPlane     = (*buildplane.Area)(nil)
	_ leases.Mirror         = (*nodemirror.Area)(nil)
	_ nodemirror.NodeMirror = (*nodemirror.Area)(nil)
	_ buildplane.BuildPlane = (*buildplane.Area)(nil)
)

// The two areas as wiring builds them: each serves its leases port through DepsOf.
func TestTheAreasServeTheLeasesPortsThroughDepsOf(t *testing.T) {
	env := runner.Env{Settings: settings.Settings{RunnerID: "r1", StateDir: t.TempDir(), Slots: 1},
		Docker: fakedocker.New().Docker(time.Second), Log: slog.New(slog.DiscardHandler)}
	bp, err := buildplane.New(env, nil)
	if err != nil {
		t.Fatal(err)
	}
	nm, err := nodemirror.New(env, nodemirror.Options{Plane: bp, LookEvery: -1})
	if err != nil {
		t.Fatal(err)
	}
	bp.UseImageCache(nm)
	var asPlane buildplane.BuildPlane = bp
	var asMirror nodemirror.NodeMirror = nm
	d := leases.DepsOf(asPlane, asMirror)
	if d.BuildPlane == nil || d.Mirror == nil {
		t.Fatalf("DepsOf found BuildPlane %v, Mirror %v", d.BuildPlane, d.Mirror)
	}
}

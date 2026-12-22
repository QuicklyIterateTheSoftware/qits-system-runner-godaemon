package leases

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/pulls"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

func (fx *fixture) successor() *Domain {
	fx.t.Helper()
	next, err := NewWith(runner.Env{Settings: fx.d.env.Settings, Docker: fx.d.env.Docker, Log: fx.d.env.Log, Now: fx.clock.Now,
		Kick: func(...runner.LeaseID) {}}, Deps{OwnImage: fx.d.deps.OwnImage},
		Seams{Room: pulls.NewRoom(nil, nil, settings.Reserve{}, nil), NoTicker: true})
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.t.Cleanup(next.Close)
	return next
}

// marks is the lease ids the state file marks, one a line; markLines is the
// file's lines whole, each with the container that goes (second review, N1).
func (fx *fixture) marks() string {
	var ids []string
	for _, line := range strings.Fields(fx.markLines()) {
		id, _, _ := strings.Cut(line, "@")
		ids = append(ids, id)
	}
	return strings.Join(ids, "\n")
}

func (fx *fixture) markLines() string {
	b, err := os.ReadFile(filepath.Join(fx.d.env.Settings.StateDir, ReplacingFile))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// qits-4383: a replacement docker did not finish is kept in the state
// directory: the next runner neither reports the stopped container as the
// lease's exit, nor keeps it when the estate's entry is its own again.
func TestAReplacementCutOffIsFinishedByTheNextRunner(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	fx.look()
	fx.node.script("rm", 1, "", "Error response from daemon: driver failed removing container")
	if o := fx.converge(workspace(l1, h2)); o.Running {
		t.Fatalf("%+v", o)
	}
	eq(t, l1, fx.marks())
	fx.node.unscript("rm")
	next := fx.successor()
	if err := next.Estate(context.Background(), protocol.Estate{Leases: []protocol.LeaseEntry{workspace(l1, h1)}}); err != nil {
		t.Fatal(err)
	}
	l, err := next.Look(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if l.Leases[0].State != protocol.LeaseStarting {
		t.Fatalf("%+v", l.Leases[0])
	}
	if o := next.Converge(context.Background(), workspace(l1, h1), fx.images); !o.Running {
		t.Fatalf("%+v", o)
	}
	if !fx.touched("rm", lease(l1)) || len(fx.runsOf(lease(l1))) != 1 {
		t.Fatal(fx.fake.Joined())
	}
	eq(t, "", fx.marks())
}

// A replacement that went through leaves no mark behind.
func TestAFinishedReplacementLeavesNoMark(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	if o := fx.converge(workspace(l1, h2)); !o.Running {
		t.Fatalf("%+v", o)
	}
	eq(t, "", fx.marks())
	if _, err := os.Stat(filepath.Join(fx.d.env.Settings.StateDir, ReplacingFile)); err == nil {
		t.Fatal("an empty file is kept")
	}
}

// A Java runner stopped it to replace it, or one that left no mark: the estate's entry says so.
func TestAnExitedContainerOfAnotherSpecThanTheEstatesIsNoExit(t *testing.T) {
	fx := newFixture(t)
	fx.node.seen(l1, "exited", 143, "WORKSPACE", h1, mounts(work("ws-42")))
	ctx := context.Background()
	_ = fx.d.Estate(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{workspace(l1, h2)}})
	eq(t, protocol.LeaseStarting, fx.look()[l1].State)
	_ = fx.d.Estate(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{workspace(l1, h1)}})
	eq(t, protocol.LeaseExited, fx.look()[l1].State)
	ended := workspace(l1, h2)
	ended.Desired = protocol.DesiredEnded
	_ = fx.d.Estate(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{ended}})
	eq(t, protocol.LeaseExited, fx.look()[l1].State)
}

package leases

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"
)

// Second review, N1: a mark names the container that goes, by its id.
func TestAMarkNamesTheContainerThatGoes(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	fx.node.script("rm", 1, "", "Error response from daemon: driver failed removing container")
	fx.converge(workspace(l1, h2))
	eq(t, l1+"@c-"+l1, fx.markLines())
}

func (fx *fixture) writeMarks(text string) {
	fx.t.Helper()
	if err := os.WriteFile(filepath.Join(fx.d.env.Settings.StateDir, ReplacingFile), []byte(text+"\n"), 0o644); err != nil {
		fx.t.Fatal(err)
	}
}

// Second review, N1: the file of a runner before this fix holds lease ids
// alone. Such a mark names no container: it is dropped, and removes nothing,
// neither a running container nor a stopped one of the estate's own spec.
func TestAMarkOfTheOldFormatRemovesNothingAndIsDropped(t *testing.T) {
	for _, status := range []string{"running", "exited"} {
		t.Run(status, func(t *testing.T) {
			fx := newFixture(t)
			fx.node.image(wsImage)
			fx.node.seen(l1, status, 0, "WORKSPACE", h2, mounts(work("ws-42")))
			fx.writeMarks(l1)
			next := fx.successor()
			eq(t, "", fx.markLines())
			_ = next.Estate(context.Background(), protocol.Estate{Leases: []protocol.LeaseEntry{workspace(l1, h2)}})
			l, err := next.Look(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if status == "exited" && l.Leases[0].State != protocol.LeaseExited {
				t.Fatalf("an old mark hid an exit: %+v", l.Leases[0])
			}
			next.Converge(context.Background(), workspace(l1, h2), fx.images)
			if fx.touched("stop", lease(l1)) || fx.touched("rm", lease(l1)) {
				t.Fatalf("removed for a mark of the old format: %v", fx.fake.Joined())
			}
		})
	}
}

// Second review, N1: a mark of another container than the lease's now is
// dropped at the lease's convergence, and the container stays; a mark of the
// container there now is honoured, even when the entry is its own again.
func TestAMarkHoldsForItsOwnContainerAlone(t *testing.T) {
	t.Run("another", func(t *testing.T) {
		fx := newFixture(t)
		fx.node.image(wsImage)
		fx.node.seen(l1, "exited", 143, "WORKSPACE", h2, mounts(work("ws-42")))
		fx.writeMarks(l1 + "@0123456789abcdef0123")
		next := fx.successor()
		_ = next.Estate(context.Background(), protocol.Estate{Leases: []protocol.LeaseEntry{workspace(l1, h2)}})
		l, _ := next.Look(context.Background())
		eq(t, protocol.LeaseExited, l.Leases[0].State)
		next.Converge(context.Background(), workspace(l1, h2), fx.images)
		if fx.touched("rm", lease(l1)) {
			t.Fatal(fx.fake.Joined())
		}
		eq(t, "", fx.markLines())
	})
	t.Run("its own", func(t *testing.T) {
		fx := newFixture(t)
		fx.node.image(wsImage)
		fx.node.seen(l1, "exited", 143, "WORKSPACE", h2, mounts(work("ws-42")))
		fx.writeMarks(l1 + "@c-" + l1)
		next := fx.successor()
		_ = next.Estate(context.Background(), protocol.Estate{Leases: []protocol.LeaseEntry{workspace(l1, h2)}})
		l, _ := next.Look(context.Background())
		eq(t, protocol.LeaseStarting, l.Leases[0].State)
		if o := next.Converge(context.Background(), workspace(l1, h2), fx.images); !o.Running {
			t.Fatalf("%+v", o)
		}
		if !fx.touched("rm", lease(l1)) {
			t.Fatal(fx.fake.Joined())
		}
		eq(t, "", fx.markLines())
	})
}

// A listing's id is docker's short form of the inspect's.
func TestSameContainer(t *testing.T) {
	full := "0123456789abcdef0123456789abcdef"
	for _, c := range []struct {
		a, b string
		same bool
	}{{full, full, true}, {full[:12], full, true}, {full, full[:12], true}, {full[:11], full, false},
		{"", "", false}, {full, "fedcba9876543210", false}} {
		if sameContainer(c.a, c.b) != c.same {
			t.Errorf("%q %q", c.a, c.b)
		}
	}
}

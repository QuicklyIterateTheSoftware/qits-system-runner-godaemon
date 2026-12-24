package leases

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/execs"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
)

// qits-5199: what the end of the node mirror waits for, read in the containers.

func (fx *fixture) busy() string { return fx.d.Busy(context.Background()) }

// cutIn is the containers whose commands were marked.
func (fx *fixture) cutIn() []string {
	var out []string
	for _, c := range fx.fake.CallsOf("exec") {
		if slices.Contains(c, execs.Runs) && c[len(c)-1] == "cut" {
			out = append(out, c[1])
		}
	}
	return out
}

func TestTheMirrorWaitsForACommandThatRunsAfterARunnerRestartToo(t *testing.T) {
	fx := newFixture(t) // it started none of what runs
	fx.node.seen(l1, "running", 0, "RELEASE", h1, "")
	eq(t, "", fx.busy())
	fx.node.shrinkLook("runs e1\ndone\n")
	eq(t, "exec e1 runs in lease "+l1, fx.busy())
	fx.node.shrinkLook("done\n")
	eq(t, "", fx.busy())
	eq(t, []string(nil), fx.cutIn())
}

func TestTheMirrorWaitsForNoWorkspaceAndForAnImageBuild(t *testing.T) {
	fx := newFixture(t)
	fx.node.shrinkLook("runs e1\ndone\n")
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, "")
	fx.node.seen("exited", "exited", 0, "RELEASE", h1, "")
	eq(t, "", fx.busy())
	eq(t, 0, len(fx.fake.CallsOf("exec")))
	fx.d.Cut(context.Background())
	eq(t, []string(nil), fx.cutIn())

	fx.node.seen(l2, "running", 0, "IMAGE_BUILD", h1, "")
	eq(t, "image build "+l2+" runs", fx.busy())
}

func TestWhatDockerDoesNotSayCountsAsRunning(t *testing.T) {
	fx := newFixture(t, withSeams(func(s *Seams) {
		s.Execs = func(d *execs.Deps) { d.LookDeadline = 50 * time.Millisecond }
	}))
	fx.node.seen(l1, "running", 0, "RELEASE", h1, "")
	fx.fake.Hang("exec", time.Minute)
	if why := fx.busy(); !strings.HasPrefix(why, "it is not known what runs in lease "+l1) {
		t.Fatal(why)
	}
	fx.fake.Hang("exec", 0)
	fx.node.script("ps", 1, "", "Cannot connect to the Docker daemon")
	if why := fx.busy(); !strings.Contains(why, "could not list the lease containers") {
		t.Fatal(why)
	}
}

func TestEveryReleaseContainersCommandsAreMarkedThoughOneDoesNotAnswer(t *testing.T) {
	fx := newFixture(t)
	a := fx.node.seen(l1, "running", 0, "RELEASE", h1, "").id
	b := fx.node.seen(l2, "running", 0, "RELEASE", h1, "").id
	fx.node.shrinkLook("runs e1\ndone\n")
	fx.fake.Func(func(argv []string) (fakedocker.Answer, bool) {
		return fakedocker.Answer{Code: 1, Err: "docker broke"}, argv[0] == "exec" && argv[1] == a
	})
	fx.d.Cut(context.Background())
	got := fx.cutIn()
	slices.Sort(got)
	want := []string{a, b}
	slices.Sort(want)
	eq(t, want, got)
	for _, said := range []string{"stops its node mirror under exec e1 of lease " + l2, "may not have marked the commands of lease " + l1} {
		if !strings.Contains(fx.logs.String(), said) {
			t.Fatal(said, fx.logs)
		}
	}
}

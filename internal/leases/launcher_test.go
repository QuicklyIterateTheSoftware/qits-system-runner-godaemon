package leases

import (
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
)

// Ports of EstateReconcileTest's lease cases (leases and the dispatcher's
// part of them), against the suite's node.

func TestAnEstateStartsAnAbsentWorkspaceLeaseUnderItsPolicyWithItsVolumesMadeLabelledFirst(t *testing.T) {
	fx := newFixture(t)
	o := fx.converge(workspace(l1, h1))
	if o.State != protocol.LeaseStarting {
		t.Fatalf("pulling first: %+v %s", o, detail(o))
	}
	fx.awaitPulled(wsImage)
	o = fx.converge(workspace(l1, h1))
	if !o.Running {
		t.Fatalf("%+v %s\n%s", o, detail(o), fx.logs)
	}
	runs := fx.runsOf(lease(l1))
	eq(t, [][]string{{"create", "--init", "--name", lease(l1), "--network", leaseNet, "--user", "1000", "--shm-size", "1g",
		"--label", "qits.system.runner=r1", "--label", "qits.system.runner.lease=" + l1,
		"--label", "qits.system.runner.mounts=" + mounts(work("ws-42")),
		"--label", "qits.system.runner.slot-type=WORKSPACE", "--label", "qits.system.runner.spec-hash=" + h1,
		"--memory", "4g", "--memory-swap", "4g", "--pids-limit", "512", "--cpus", "2", "--oom-score-adj", "800",
		"-v", work("ws-42") + ":/workspace", "-v", dotClaude + ":/claude-home", "-v", m2 + ":/caches/m2",
		"-v", pnpm + ":/caches/pnpm", "-v", nodeGit + ":/run/qits-node",
		"-e", "CLAUDE_CONFIG_DIR=/claude-home/.claude", "-e", "QITS_TOKEN=qits_tok_LEASE", "-e", "TZ=UTC", wsImage}}, runs)
	calls := fx.fake.Joined()
	pull := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "pull ") })
	create := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "create ") })
	start := slices.Index(calls, "start "+lease(l1))
	if pull < 0 || pull > create || create > start {
		t.Fatalf("pulled, made, then started: %v", calls)
	}
	vols := fx.fake.Volumes()
	eq(t, map[string]string{"qits.system.runner": target, "qits.system.runner.work-key": "ws-42"}, vols[work("ws-42")])
	for _, n := range []string{dotClaude, m2, pnpm, nodeGit} {
		eq(t, map[string]string{"qits.system.runner": target}, vols[n])
	}
	if c := fx.node.get(lease(l1)); c.status != "running" {
		t.Fatalf("%+v", c)
	}
	if got := fx.look()[l1]; got.State != protocol.LeaseRunning || deref(got.SpecHash) != h1 {
		t.Fatalf("%+v", got)
	}
	_ = identity.OwnerLabel
}

// A dropped lease goes with every container of this runner carrying its
// label, whatever its name, a running one stopped first; another runner's
// container of the same lease, and another lease's, stay. Java:
// SystemRunnerDomain.removeOutside.
func TestARemovedLeaseTakesEveryContainerCarryingItsLabel(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	if o := fx.converge(workspace(l1, h1)); !o.Running {
		t.Fatalf("%+v", o)
	}
	odd := fx.node.put(&ctr{name: "qits-system-runner-lease-" + l1 + "-old", id: "0dd0dd0dd0dd0000", status: "running",
		image: wsImage, labels: map[string]string{identity.OwnerLabel(): target, identity.WorkLabel(): l1}})
	foreign := fx.node.put(&ctr{name: "someone-elses", id: "f0f0f0f0f0f00000", status: "running", image: wsImage,
		labels: map[string]string{identity.OwnerLabel(): "r2", identity.WorkLabel(): l1}})
	other := fx.node.put(&ctr{name: "other-lease", id: "0e0e0e0e0e0e0000", status: "running", image: wsImage,
		labels: map[string]string{identity.OwnerLabel(): target, identity.WorkLabel(): l2}})

	if o := fx.d.Remove(t.Context(), l1); o.State != protocol.LeaseEnded {
		t.Fatalf("%+v", o)
	}
	if fx.node.get(lease(l1)) != nil || fx.node.find(odd.id) != nil {
		t.Fatal("a container of the removed lease is left")
	}
	if !fx.stoppedBeforeRemoved(odd.id) {
		t.Fatalf("the running container was not stopped first: %v", fx.fake.Calls())
	}
	if fx.node.find(foreign.id) == nil || fx.node.find(other.id) == nil {
		t.Fatal("another runner's or another lease's container went")
	}
}

// stoppedBeforeRemoved reports a stop of id before its rm.
func (fx *fixture) stoppedBeforeRemoved(id string) bool {
	stopped := false
	for _, c := range fx.fake.Calls() {
		c = fakedocker.WithoutConfig(c)
		if len(c) == 0 || c[len(c)-1] != id {
			continue
		}
		switch c[0] {
		case "stop":
			stopped = true
		case "rm":
			return stopped
		}
	}
	return false
}

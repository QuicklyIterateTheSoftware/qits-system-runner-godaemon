package leases

import (
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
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
	eq(t, [][]string{{"create", "--init", "--name", lease(l1), "--network", leaseNet, "--user", "1000",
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

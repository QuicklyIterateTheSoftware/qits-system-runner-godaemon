package dispatch

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
)

// Second review, N2: which lanes a hand-over waits for. A lane key nobody
// classified counts: it is waited for until it is known to read only.
func TestAHandOverWaitsForTheLanesThatChangeTheNode(t *testing.T) {
	for key, counts := range map[string]bool{
		LeaseLane("a"): true, ExecLane("a"): true, "docker/r1": true,
		laneConverge: true, laneWorkVolumes: true, lanePurge: true,
		laneMirror: true, laneBuildPlane: true, laneSignIn: true,
		laneReport: false, laneUsage: false, laneHealth: false, laneWarm: false,
		"node/added-later": true, "added-later": true,
	} {
		if changesNode(key) != counts {
			t.Errorf("%s: counts %v, want %v", key, changesNode(key), counts)
		}
	}
}

// Second review, N2: a lease's convergence under way keeps the runner from
// handing over, a report under way does not.
func TestAConvergenceUnderWayIsNotQuiescent(t *testing.T) {
	in, out := make(chan struct{}), make(chan struct{})
	l := &rvLeases{converge: func(context.Context, protocol.LeaseEntry) leases.Outcome {
		close(in)
		<-out
		return leases.Outcome{State: protocol.LeaseRunning, Running: true}
	}}
	d, s, ctx := start(t, l)
	waitFor(t, "quiescent after the ack", d.Quiescent)
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("a", nil)}}, s)
	<-in
	if d.Quiescent() {
		t.Fatalf("quiescent while lease a is converged: %v", d.lanes.Running())
	}
	close(out)
	waitFor(t, "quiescent once it is done", d.Quiescent)
}

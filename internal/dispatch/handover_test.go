package dispatch

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
)

// qits-4383: the runner before this one may have stopped a container to
// replace it; before the first estate no exit is reported, as qits-system
// takes one as final.
func TestNoExitIsReportedBeforeTheFirstEstate(t *testing.T) {
	code := 143
	exited := protocol.LeaseReport{LeaseID: "a", State: protocol.LeaseExited, ExitCode: &code}
	l := &rvLeases{converge: func(context.Context, protocol.LeaseEntry) leases.Outcome {
		return leases.Outcome{State: protocol.LeaseRunning, Running: true}
	}, look: func() leases.Look { return leases.Look{Leases: []protocol.LeaseReport{exited}} }}
	d, s, ctx := start(t, l)
	inv, _ := d.Inventory(ctx)
	if r := inv.Leases[0]; r.State != protocol.LeaseStarting || r.ExitCode != nil || r.Detail == nil {
		t.Fatalf("%+v", r)
	}
	d.OnFrame(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{entry("a", nil)}}, s)
	inv, _ = d.Inventory(ctx)
	if r := inv.Leases[0]; r.State != protocol.LeaseExited || *r.ExitCode != 143 {
		t.Fatalf("%+v", r)
	}
}

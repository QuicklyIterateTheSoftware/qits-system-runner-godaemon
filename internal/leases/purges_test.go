package leases

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"
)

// qits-4383: a purge asks the newest estate again before each volume goes.
func TestAVolumeIsPurgedOnlyWhileTheNewestEstatePurgesItAndHoldsItNoMore(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	eq(t, false, fx.d.StillPurged(work("ws-2")))
	_ = fx.d.Estate(ctx, protocol.Estate{Purges: []string{work("ws-2")}, WorkVolumes: []string{"ws-3"}})
	eq(t, true, fx.d.StillPurged(work("ws-2")))
	eq(t, false, fx.d.StillPurged(work("ws-3")))
	_ = fx.d.Estate(ctx, protocol.Estate{Purges: []string{work("ws-2")}, WorkVolumes: []string{"ws-2"}})
	eq(t, false, fx.d.StillPurged(work("ws-2")))
}

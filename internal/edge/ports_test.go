package edge_test

import (
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/dispatch"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/edge"
)

// The dispatcher takes the node off the private network last on a
// decommission when the edge value is a NetworkLeaver (qits-4390).
var _ dispatch.NetworkLeaver = (*edge.Area)(nil)

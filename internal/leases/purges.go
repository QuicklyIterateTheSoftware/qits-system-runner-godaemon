package leases

import (
	"context"
	"strings"

	"qits.wohlben.eu/qits-system-golib/protocol"
)

// The leases half of a purge (Java: SystemRunnerDomain.purge), for the
// housekeeping area's housekeeping.WorkVolumes.

// WorkVolumeOf is the work volume a lease of entry mounts; false when its work
// key names none.
func (d *Domain) WorkVolumeOf(entry protocol.LeaseEntry) (string, bool) {
	v, err := d.launcher.WorkVolumeOf(entry)
	if err != nil || v == "" {
		return "", false
	}
	return v, true
}

// ReleaseWorkPurged removes a RELEASE request's bound git volume and its
// directory in the release work volume once its volume was purged
// (qits-3510, qits-3601). Any other work key is left alone.
func (d *Domain) ReleaseWorkPurged(ctx context.Context, workKey string) {
	if !strings.HasPrefix(workKey, protocol.ReleaseWorkKeyPrefix) {
		return
	}
	d.releaseWork.Remove(ctx, d.env.Docker.Driver, workKey, d.env.Docker.Deadline)
}

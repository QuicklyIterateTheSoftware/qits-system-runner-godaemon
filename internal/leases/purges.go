package leases

import (
	"context"
	"slices"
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

// StillPurged reports whether the newest estate still purges volume and holds
// its work key no more (qits-4383): the purge's list is an older estate's.
func (d *Domain) StillPurged(volume string) bool {
	e := d.latest()
	if e == nil || !slices.Contains(e.Purges, volume) {
		return false
	}
	for _, key := range e.WorkVolumes {
		if held, err := d.volumes.Work(key); err == nil && held == volume {
			return false
		}
	}
	return true
}

// ReleaseWorkPurging is said before a request's volume is removed (qits-4383).
func (d *Domain) ReleaseWorkPurging(workKey string) {
	if strings.HasPrefix(workKey, protocol.ReleaseWorkKeyPrefix) {
		d.releaseWork.Purging(workKey)
	}
}

// ReleaseWorkKept is said when docker refused to remove a request's volume.
func (d *Domain) ReleaseWorkKept(workKey string) {
	if strings.HasPrefix(workKey, protocol.ReleaseWorkKeyPrefix) {
		d.releaseWork.Kept(workKey)
	}
}

package housekeeping

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// WorkVolumes is what the purges need of the leases area: which work volume a
// lease mounts (SlotPolicy, adoption and the release preparer decide it), and
// the release work directory's cleanup after its volume went (ReleaseWork).
type WorkVolumes interface {
	// WorkVolumeOf is the work volume a lease of entry mounts; false when none.
	WorkVolumeOf(entry protocol.LeaseEntry) (string, bool)
	// ReleaseWorkPurged removes what is left of a RELEASE request's work key
	// (its bound git volume, its directory in the release work volume) once its
	// volume was purged. Never fails; a failure is the leases area's log line.
	ReleaseWorkPurged(ctx context.Context, workKey string)
}

// PurgeGuard is what the leases area also answers of a purge (qits-4383);
// optional, so the purges of a WorkVolumes without it are as before.
type PurgeGuard interface {
	// StillPurged reports whether the newest estate still purges volume and
	// holds its work key no more: a purge list is the estate's of when the
	// purge was ready, and a later one may hold the key again.
	StillPurged(volume string) bool
	// ReleaseWorkPurging is said before a RELEASE request's volume is removed:
	// nothing of it is taken as there from now on, and a hold after this
	// moment wins over the purge.
	ReleaseWorkPurging(workKey string)
	// ReleaseWorkKept is said when docker refused that removal clearly.
	ReleaseWorkKept(workKey string)
}

// ErrNoWorkVolumes is Purge without the leases area's WorkVolumes: nothing is purged.
var ErrNoWorkVolumes = errors.New("the purges are not wired to the leases area's work volumes: nothing is purged")

// Purger removes the estate's purges. Java: SystemRunnerDomain.purge.
//
// Each purge is a work volume of this runner, or a retired runner's
// (LegacyAdoption.purgeable); anything else is refused and logged; and never
// one a RUNNING lease of the estate mounts. Already gone counts as gone;
// docker's own refusal to remove a volume a container mounts is the last belt.
// It runs on the purge lane, after every lease of the estate converged.
type Purger struct {
	runnerID string
	docker   *runner.Docker
	volumes  WorkVolumes
	log      *slog.Logger
}

var (
	workKey          = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,99}$`)
	legacyWorkspace  = regexp.MustCompile(`^qits-workspaces-runner-ws-[0-9]+-[0-9a-f]{8}$`)
	legacyDesk       = regexp.MustCompile(`^qits-projects-desk-runner-desk-[0-9a-f-]{36}-[0-9a-f]{8}$`)
	workVolumePrefix = identity.NamePrefix + "-work-"
)

const gitSuffix = "-git"

// IsWorkVolume is qits-system-runner-work-<key>-<id8> for a key a name holds,
// not a release request's git store. Java: TargetNames.isWorkVolume.
func IsWorkVolume(runnerID, name string) bool {
	_, ok := WorkKeyOf(runnerID, name)
	return ok
}

// WorkKeyOf is the work key a work volume's name carries. Java: TargetNames.workKeyOf.
func WorkKeyOf(runnerID, name string) (string, bool) {
	suffix := "-" + identity.ID8(runnerID)
	if !strings.HasPrefix(name, workVolumePrefix) || !strings.HasSuffix(name, suffix) ||
		len(name) <= len(workVolumePrefix)+len(suffix) {
		return "", false
	}
	key := name[len(workVolumePrefix) : len(name)-len(suffix)]
	if !workKey.MatchString(key) ||
		(strings.HasPrefix(key, protocol.ReleaseWorkKeyPrefix) && strings.HasSuffix(key, gitSuffix)) {
		return "", false
	}
	return key, true
}

// Purgeable is a retired runner's volume a purges entry may name. Java: LegacyAdoption.purgeable.
func Purgeable(volume string) bool {
	return legacyWorkspace.MatchString(volume) || legacyDesk.MatchString(volume)
}

// Purge removes e's purges.
func (p *Purger) Purge(ctx context.Context, e protocol.Estate) error {
	if len(e.Purges) == 0 {
		return nil
	}
	if p.volumes == nil {
		return ErrNoWorkVolumes
	}
	mounted := map[string]bool{}
	for _, entry := range e.Leases {
		if entry.Desired != protocol.DesiredRunning {
			continue
		}
		if work, ok := p.volumes.WorkVolumeOf(entry); ok && work != "" {
			mounted[work] = true
		}
	}
	guard, _ := p.volumes.(PurgeGuard)
	for _, volume := range e.Purges {
		key, work := WorkKeyOf(p.runnerID, volume)
		if !work && !Purgeable(volume) {
			p.log.Warn(fmt.Sprintf("system-runner refused to purge %s: not a work volume it may remove", volume))
			continue
		}
		if mounted[volume] {
			p.log.Warn(fmt.Sprintf("system-runner kept %s: a running lease of the estate mounts it", volume))
			continue
		}
		argv, err := p.docker.Argv.VolumeRm(volume)
		if err != nil {
			p.log.Warn(fmt.Sprintf("system-runner refused to purge %s: %v", volume, err))
			continue
		}
		if guard != nil && !guard.StillPurged(volume) {
			p.log.Info(fmt.Sprintf("system-runner keeps %s: the newest estate holds it again", volume))
			continue
		}
		request := work && strings.HasPrefix(key, protocol.ReleaseWorkKeyPrefix)
		if request && guard != nil {
			guard.ReleaseWorkPurging(key) // before docker is asked: it may remove it after its deadline
		}
		gone := p.docker.Run(ctx, argv)
		if gone.OK() {
			p.log.Info("system-runner purged " + volume)
		} else if !runner.Absent(gone.Detail()) {
			p.log.Warn(fmt.Sprintf("system-runner could not purge %s: %s", volume, gone.Detail()))
			if request && guard != nil && !runner.DockerUnsettled(gone.Detail()) {
				guard.ReleaseWorkKept(key) // else docker may still remove it
			}
			continue
		}
		// qits-3601, qits-3510: a release request's data is its directory in
		// the release work volume, and its bound git volume goes first.
		if request {
			p.volumes.ReleaseWorkPurged(ctx, key)
		}
	}
	return nil
}

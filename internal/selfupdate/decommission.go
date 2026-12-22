package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/session"
)

// Decommission is the runner process's half of a deleted runner removing
// itself (Java: Decommission.leave), after the dispatcher's OnDecommission:
//
//	client.json deleted        -> a restart of anything under this volume cannot dial
//	docker update --restart=no -> the exit that follows is its last
//	docker run -d the helper   -> the runner's own image, in helper mode, with the docker socket
//
// Only the platform's explicit word starts it (a DELETED Retire, a 1008
// RUNNER_DELETED close); a revoked credential only Leaves. A container cannot
// remove the volume it has mounted, hence the helper. Never panics; every
// failure is logged and the process exits regardless.
func (u *Updater) Decommission(ctx context.Context, teardown []runner.TeardownItem) {
	// The session's ctx: on a RUNNER_DELETED close its socket is going away as
	// this runs. Every docker call is under its own deadline.
	ctx = context.WithoutCancel(ctx)
	who := identity.LogName
	stateDir := u.env.Settings.StateDir
	if err := os.Remove(filepath.Join(stateDir, session.ClientFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		u.log.Warn(fmt.Sprintf("%s could not delete its revoked client: %s", who, err.Error()))
	}
	if u.self == "" {
		u.log.Warn(fmt.Sprintf("%s is not running in a docker container, so there is no container to remove; stop whatever supervises this process", who))
		return
	}
	if argv, err := NoRestart(u.docker.Argv, u.self); err == nil {
		if stayDown := u.docker.Run(ctx, argv); !stayDown.OK() {
			u.log.Warn(fmt.Sprintf("%s could not take its own restart policy away: %s", who, stayDown.Detail()))
		}
	}
	inspectArgv, err := InspectSelf(u.docker.Argv, u.self)
	if err != nil {
		u.log.Warn(fmt.Sprintf("%s could not read its own container: %s; remove it by hand", who, err))
		return
	}
	inspected := u.docker.Run(ctx, inspectArgv)
	if !inspected.OK() || inspected.StdoutTruncated {
		u.log.Warn(fmt.Sprintf("%s could not inspect its own container, so it cannot start the helper that removes it: %s; remove %s by hand",
			who, inspected.Detail(), u.self))
		return
	}
	image, err := ImageIDOf(inspected.Stdout)
	var volume string
	if err == nil {
		volume, err = StateVolume(inspected.Stdout, stateDir)
	}
	if err != nil {
		u.log.Warn(fmt.Sprintf("%s could not read its own container: %s; remove it by hand", who, err))
		return
	}
	if volume == "" {
		u.log.Info(fmt.Sprintf("%s's state %s is no named volume; it is left where it is", who, stateDir))
	}
	// The first of two belts: an item not under this runner's prefix never
	// reaches the helper's environment. The helper checks again.
	var owned []runner.TeardownItem
	for _, item := range teardown {
		if OwnsName(item.Name) {
			owned = append(owned, item)
		} else {
			u.log.Warn(fmt.Sprintf("%s refused its domain's teardown %s %s: it does not start with %s-, so it is not this runner's to remove",
				who, strings.ToLower(string(item.Kind)), item.Name, identity.NamePrefix))
		}
	}
	argv, err := RunDecommissioner(u.docker.Argv, u.runnerID, image, volume, owned)
	if err != nil {
		u.log.Warn(fmt.Sprintf("%s cannot start its decommission helper: %s", who, err))
		return
	}
	started := u.docker.Run(ctx, argv)
	if !started.OK() {
		u.log.Warn(fmt.Sprintf("%s could not start its decommission helper (%s); its container stays, exited, and never restarts",
			who, started.Detail()))
		return
	}
	name, _ := HelperName(u.runnerID)
	also := ""
	if volume != "" {
		also = " and the volume " + volume
	}
	u.log.Info(fmt.Sprintf("%s started %s to remove its container%s", who, name, also))
}

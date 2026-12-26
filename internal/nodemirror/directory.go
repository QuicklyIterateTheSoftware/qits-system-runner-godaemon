package nodemirror

import (
	"context"
	"fmt"
	"strings"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
)

// The mirror's git repositories are a directory of the host below /srv/qits (qits-5400), beside those of
// the workspaces: a container that mounts /srv/qits can hard-link the one into the other, which no two
// docker volumes allow. The mirror and its readers mount the directory by a volume that names it, so a
// release's view and the question who mounts it stay docker's.

const (
	// HostRoot is the directory of the platform on the host.
	HostRoot = "/srv/qits"
	// GitDirectory holds the repositories, <project id>/<name>.git.
	GitDirectory = HostRoot + "/mirror/githost"
	// PrepareArg0 and EmptyArg0 name the helpers' scripts.
	PrepareArg0 = "qits-node-git-prepare"
	EmptyArg0   = "qits-node-git-empty"
	// OldTarget is where the volume of before is copied from.
	OldTarget = "/old"
	// CopyDeadline bounds the one copy, about 2 GB from disk to disk.
	CopyDeadline = 10 * time.Minute

	noRoom, copyFailed = "no room", "the copy failed"

	// lockScript has one helper work on the directory at a time: one whose runner ended, or which was given up
	// after its deadline, may still run.
	lockScript = `set -eu
umask 022
cd ` + HostRoot + `
mkdir -p mirror workspaces
chmod 0700 mirror workspaces
exec 9> mirror/.lock
flock 9
`
	// PrepareScript makes the directories, and fills the mirror's from the volume of before, whole or not at
	// all: a copy that has no room or fails leaves an empty one, which the mirror fills from the githost. 10001
	// is the mirror's user.
	PrepareScript = lockScript + `rm -rf mirror/.githost.gone
[ ! -d mirror/githost ] || exit 0
rm -rf mirror/.githost.part
if [ -d ` + OldTarget + ` ]; then
  need=$(du -sk ` + OldTarget + ` | cut -f1)
  free=$(df -Pk mirror | awk 'NR == 2 { print $4 }')
  if [ $((need + 5000000)) -ge "$free" ]; then # and 5 GB for everybody else on the node
    echo "` + noRoom + ` to copy $need KB, $free KB are free: the mirror starts empty"
  elif ! cp -a ` + OldTarget + ` mirror/.githost.part; then
    echo '` + copyFailed + `: the mirror starts empty'
    rm -rf mirror/.githost.part
  fi
fi
mkdir -p mirror/.githost.part
chown 10001:10001 mirror/.githost.part
chmod 0755 mirror/.githost.part
sync -f mirror/.githost.part
mv -T mirror/.githost.part mirror/githost
`
	// EmptyScript ends the repositories, at once for whoever looks. What a workspace links stays with it.
	EmptyScript = lockScript + `rm -rf mirror/.githost.gone
[ ! -d mirror/githost ] || mv -T mirror/githost mirror/.githost.gone
rm -rf mirror/.githost.gone mirror/.githost.part
`
)

// prepareDirectory has GitDirectory exist before the mirror mounts it; false when it could not be made.
func (a *Area) prepareDirectory(ctx context.Context) bool {
	image := a.helper(ctx)
	if image == "" {
		return false // the helper has said why
	}
	old, err := volumes.Exists(ctx, a.docker, a.oldVolume, a.askDeadline())
	if err != nil {
		a.log.Warn("system-runner runs no node mirror yet: docker did not say whether " + a.oldVolume + " is there")
		return false
	}
	run := a.helpers.Removed(image, a.helpers.Name(a.writer)).Network("none").Volume(HostRoot + ":" + HostRoot)
	if old && !a.copyFailed {
		run = run.Volume(a.oldVolume + ":" + OldTarget + ":ro")
	}
	within := a.copyWithin
	if within <= 0 {
		within = CopyDeadline
	}
	made := a.helpFor(ctx, run.Entrypoint("/bin/sh").Args("-c", PrepareScript, PrepareArg0).Build(), "", within)
	if !made.OK() {
		a.copyFailed = old && made.TimedOut // the next try starts empty rather than have the node wait for another copy
		a.log.Warn(fmt.Sprintf("system-runner runs no node mirror: %s could not be made: %s", GitDirectory, names.Brief(made.Detail())))
		return false
	}
	if said := names.Brief(made.Stdout); said != "" {
		a.log.Warn("system-runner made " + GitDirectory + ": " + said)
		// The mirror needs the room of the old volume to fill itself.
		a.noRoom = strings.HasPrefix(said, noRoom)
	}
	return true
}

// emptyDirectory removes GitDirectory: "" when done, else why not.
func (a *Area) emptyDirectory(ctx context.Context) string {
	image := a.helper(ctx)
	if image == "" {
		return "no image is known to empty " + GitDirectory + " with"
	}
	gone := a.helpFor(ctx, a.helpers.Removed(image, a.helpers.Name(a.writer)).Network("none").Volume(HostRoot+":"+HostRoot).
		Entrypoint("/bin/sh").Args("-c", EmptyScript, EmptyArg0).Build(), "", CopyDeadline)
	if !gone.OK() {
		return GitDirectory + " could not be emptied: " + names.Brief(gone.Detail())
	}
	return ""
}

// servedVolume is the volume that holds the repositories now: that of before until the mirror was made anew,
// "" when neither is there. It is asked before every mount: docker makes a volume it does not know, and this
// one would then be a volume of its own instead of the directory.
func (a *Area) servedVolume(ctx context.Context) (string, error) {
	for _, volume := range []string{a.stateVolume, a.oldVolume} {
		there, err := volumes.Exists(ctx, a.docker, volume, a.askDeadline())
		if err != nil {
			return "", err
		}
		if there {
			return volume, nil
		}
	}
	return "", nil
}

// namesDirectory tells whether the git volume, which exists, is GitDirectory: docker answers a create with the
// volume of that name it has, whatever that one is. known is false when docker did not say.
func (a *Area) namesDirectory(ctx context.Context) (is, known bool) {
	argv, err := a.docker.Argv.VolumeInspectFormat(a.stateVolume, `{{index .Options "device"}}`)
	got := a.run(ctx, argv, err)
	return got.OK() && strings.TrimSpace(got.Stdout) == GitDirectory, got.OK()
}

// dropOldVolume removes the volume of before once the mirror on the directory answers that its git is ready
// (healthy only says that it runs), or at once when there was no room to copy it, and nothing mounts it any more: a release that began before still reads it.
func (a *Area) dropOldVolume(ctx context.Context, built Desired) {
	a.mu.Lock()
	ready := a.gitReach.last == "reached" && a.gitReach.reachedFor == built.Stamp+"@"+built.Gateway
	a.mu.Unlock()
	if a.oldGone || !ready && !a.noRoom {
		return
	}
	there, err := volumes.Exists(ctx, a.docker, a.oldVolume, a.askDeadline())
	if err != nil {
		return
	}
	if there {
		if a.heldBy(ctx, a.oldVolume) != "" || a.removeVolume(ctx, a.oldVolume) != "" {
			return
		}
		a.log.Info("system-runner removed " + a.oldVolume + ": its node mirror's repositories are in " + GitDirectory)
	}
	a.oldGone = true
}

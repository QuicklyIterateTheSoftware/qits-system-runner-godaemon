package volumes

import (
	"context"
	"regexp"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/containers"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// The release work keeper (qits-5028): one standing container per target,
// from the runner's own image, with the release work volume at Root, in which
// every mkdir and rm of a request's directory runs by `docker exec`. On a node
// whose docker sits on ZFS every container's exit unmounts its overlay and
// syncs the upper filesystem, 0.4-53 s on ws-proof, and serialises dockerd's
// other syncs; the short helpers that did this work were three such exits on
// the critical path of every release lease. An exec mounts and unmounts
// nothing.
//
// It is a standing container as the builder and the node mirror are: a fixed
// name, --restart unless-stopped, no network. It carries the owner label, so
// a decommission removes it with the runner's other containers, and the
// keeper label and no lease label, so the leftover sweep never takes it for a
// stuck helper. It is made again when it is missing, does not run, or runs
// another image than the runner's own; never while an rm of a purge runs in
// it.

// KeeperPurpose names the keeper: qits-system-runner-release-work-keeper-<id8>.
const KeeperPurpose = ReleaseWorkPurpose + "-keeper"

// Keep is the keeper's entrypoint script: it sleeps, and ends at once on
// docker stop's TERM. The image is Alpine's busybox, whose sleep needs a number.
const Keep = `trap "exit 0" TERM; while :; do sleep 3600 & wait; done`

// KeeperFresh is how long a keeper seen running from the runner's own image
// is believed without asking docker again. An exec that finds it gone asks at once.
const KeeperFresh = 30 * time.Second

// KillDeadline bounds the background kill of a timed-out exec.
const KillDeadline = 30 * time.Second

// KeeperFormat is the keeper's inspect: <status>|<image>|<owner>|<keeper label>.
var KeeperFormat = `{{.State.Status}}|{{.Config.Image}}|{{index .Config.Labels "` + identity.OwnerLabel() +
	`"}}|{{index .Config.Labels "` + identity.KeeperLabel() + `"}}`

// Keeper is qits-system-runner-release-work-keeper-<id8>.
func (w *ReleaseWork) Keeper() string { return identity.MustNodeName(w.targetID, KeeperPurpose) }

// KeeperSpec is the keeper's run -d from image.
func (w *ReleaseWork) KeeperSpec(image string) docker.HostRunSpec {
	return docker.HostRunDetachedSpec(w.Keeper(), image).
		Label(identity.OwnerLabel(), w.targetID).
		Label(identity.KeeperLabel(), ReleaseWorkPurpose).
		Network("none").
		Restart("unless-stopped").
		Volume(w.Volume()+":"+Root).
		Entrypoint("/bin/sh").Args("-c", Keep).Build()
}

type keeperSeen struct {
	absent                      bool
	status, image, owner, label string
}

func (w *ReleaseWork) inspectDeadline() time.Duration {
	d := containers.InspectDeadline
	if w.docker.Deadline > 0 && w.docker.Deadline < d {
		d = w.docker.Deadline
	}
	return d
}

func (w *ReleaseWork) inspectKeeper(ctx context.Context) (keeperSeen, string) {
	argv, err := w.docker.Argv.InspectTypeContainerFormat(w.Keeper(), KeeperFormat)
	if err != nil {
		return keeperSeen{}, err.Error()
	}
	r := w.docker.RunWithin(ctx, argv, w.inspectDeadline())
	if !r.OK() {
		if !r.TimedOut && names.Absent(r.Detail()) {
			return keeperSeen{absent: true}, ""
		}
		return keeperSeen{}, "docker could not say whether the release work keeper " + w.Keeper() + " runs: " + names.Brief(r.Detail())
	}
	f := strings.Split(strings.TrimSpace(r.Stdout), "|")
	if len(f) != 4 || f[0] == "" {
		return keeperSeen{}, "docker could not say whether the release work keeper " + w.Keeper() + " runs: " + names.Brief(r.Stdout)
	}
	return keeperSeen{status: f[0], image: f[1], owner: f[2], label: f[3]}, ""
}

// forgetKeeper makes the next use ask docker again.
func (w *ReleaseWork) forgetKeeper() {
	w.keeperMu.Lock()
	w.keeperImage = ""
	w.keeperMu.Unlock()
}

// ensureKeeper is "" when the keeper runs from image, else why not. Behind
// one mutex, so concurrent callers make it once; a keeper seen running from
// image is believed for KeeperFresh.
func (w *ReleaseWork) ensureKeeper(ctx context.Context, image string, deadline time.Duration) string {
	w.keeperMu.Lock()
	defer w.keeperMu.Unlock()
	if w.keeperImage == image && w.now().Sub(w.keeperAt) < KeeperFresh {
		return ""
	}
	w.keeperImage = ""
	seen, why := w.inspectKeeper(ctx)
	if why != "" {
		return why
	}
	if !seen.absent {
		if seen.owner != w.targetID || seen.label != ReleaseWorkPurpose {
			return "a container named " + w.Keeper() + " is not this runner's release work keeper; it was left alone"
		}
		if seen.status == "running" && seen.image == image {
			w.keeperImage, w.keeperAt = image, w.now()
			return ""
		}
		if why := w.replaceKeeper(ctx, seen, deadline); why != "" {
			return why
		}
	}
	return w.startKeeper(ctx, image, deadline)
}

// replaceKeeper removes a keeper that does not run, or runs another image;
// never one an rm of a purge runs in (qits-4383).
func (w *ReleaseWork) replaceKeeper(ctx context.Context, seen keeperSeen, deadline time.Duration) string {
	if seen.status == "running" || seen.status == "restarting" || seen.status == "paused" {
		key, why := w.purgeInKeeper(ctx, "")
		if why != "" {
			return why
		}
		if key != "" {
			return "the release work keeper " + w.Keeper() + " still purges the release work directory " + key +
				", so it is not replaced yet"
		}
	}
	w.log.Info("system-runner replaces its release work keeper " + w.Keeper() + ": it is " + seen.status +
		" from " + seen.image + ", its own image is " + w.ownImage())
	argv, err := w.docker.Argv.Rm(w.Keeper())
	if err != nil {
		return err.Error()
	}
	gone := w.docker.RunWithin(ctx, argv, deadline)
	if !gone.OK() && (gone.TimedOut || !names.Absent(gone.Detail())) {
		return "docker could not remove the release work keeper " + w.Keeper() + ": " + names.Brief(gone.Detail())
	}
	return ""
}

func (w *ReleaseWork) startKeeper(ctx context.Context, image string, deadline time.Duration) string {
	argv, err := w.docker.Argv.HostRun(w.KeeperSpec(image))
	if err != nil {
		return err.Error()
	}
	if r := w.docker.RunWithin(ctx, argv, deadline); !r.OK() {
		return "docker could not start the release work keeper " + w.Keeper() + ": " + names.Brief(r.Detail())
	}
	w.keeperImage, w.keeperAt = image, w.now()
	w.log.Info("system-runner started its release work keeper " + w.Keeper() + " from " + image)
	return ""
}

// keeperGone is docker's word for an exec into a keeper that is not there or does not run.
func keeperGone(detail string) bool {
	d := strings.ToLower(detail)
	return names.Absent(d) || strings.Contains(d, "is not running") || strings.Contains(d, "is restarting") ||
		strings.Contains(d, "is paused")
}

// inKeeper is `docker exec <keeper> /bin/sh -c <script> sh <args...>` under
// deadline, the keeper made first. One that finds the keeper gone makes it
// again and runs once more. One that times out has its process killed in the
// keeper in the background, which never blocks the caller.
func (w *ReleaseWork) inKeeper(ctx context.Context, image, script string, deadline time.Duration, args ...string) runner.DockerResult {
	for attempt := 0; ; attempt++ {
		if why := w.ensureKeeper(ctx, image, deadline); why != "" {
			return runner.DockerResult{ExitCode: -1, Stderr: why}
		}
		argv, err := w.docker.Argv.Exec(w.Keeper(), append([]string{"/bin/sh", "-c", script, "sh"}, args...))
		if err != nil {
			return runner.DockerResult{ExitCode: -1, Stderr: err.Error()}
		}
		r := w.docker.RunWithin(ctx, argv, deadline)
		if r.TimedOut {
			w.killLater(KillPattern(script, args...))
			return r
		}
		if !r.OK() && attempt == 0 && keeperGone(r.Detail()) {
			w.forgetKeeper()
			continue
		}
		return r
	}
}

// KillPattern is pkill -f's pattern for one exec of script with args: its
// shell, `... sh <args>`, and for Remove the rm the shell may have become.
// The keeper runs nothing else of the key at once: its work is serialised by
// the key's lock.
func KillPattern(script string, args ...string) string {
	p := " sh " + regexp.QuoteMeta(strings.Join(args, " ")) + "[[:space:]]*$"
	if script == Remove && len(args) > 0 {
		p = "(" + p + "|^rm -rf -- " + regexp.QuoteMeta(Root+"/"+args[0]) + "[[:space:]]*$)"
	}
	return p
}

// killLater kills what matches pattern in the keeper (qits-5028; it was the
// helper's background rm -f, qits-4386). pkill finding nothing is the exec
// having ended by itself.
func (w *ReleaseWork) killLater(pattern string) {
	argv, err := w.docker.Argv.Exec(w.Keeper(), []string{"pkill", "-KILL", "-f", "--", pattern})
	if err != nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), w.KillDeadline+time.Second)
		defer cancel()
		r := w.docker.RunWithin(ctx, argv, w.KillDeadline)
		if !r.OK() && !(r.ExitCode == 1 && r.Detail() == "") && !keeperGone(r.Detail()) {
			w.log.Warn("system-runner could not end what did not answer in time in its release work keeper " +
				w.Keeper() + ": " + names.Brief(r.Detail()))
		}
		if w.killed != nil {
			w.killed(pattern, r)
		}
	}()
}

// PsLook is how the keeper's processes are read: `docker exec <keeper> ps -o
// pid,args`, the image's own busybox ps. Never `docker top`, which runs the
// docker host's ps with those options, and a host ps that rejects -o (busybox,
// no procps) would fail every release lease of the target.
var PsLook = []string{"ps", "-o", "pid,args"}

// purgeInKeeper is the key an rm of a purge runs for in the keeper (workKey's
// alone when given), "" when none; why not when docker cannot say. A keeper
// that is not there or does not run purges nothing. The look is itself an
// exec, and no purge.
func (w *ReleaseWork) purgeInKeeper(ctx context.Context, workKey string) (string, string) {
	argv, err := w.docker.Argv.Exec(w.Keeper(), PsLook)
	if err != nil {
		return "", err.Error()
	}
	r := w.docker.RunWithin(ctx, argv, w.inspectDeadline())
	if !r.OK() {
		if !r.TimedOut && keeperGone(r.Detail()) {
			return "", ""
		}
		return "", "docker could not say whether the release work keeper " + w.Keeper() + " still purges: " + names.Brief(r.Detail())
	}
	for i, line := range strings.Split(r.Stdout, "\n") {
		words := strings.Fields(line)
		if i == 0 || len(words) < 2 {
			continue // the header, PID COMMAND
		}
		if key := PurgeKey(words[1:]); key != "" && (workKey == "" || key == workKey) {
			return key, ""
		}
	}
	return "", ""
}

// PurgeKey is the key an rm of Remove is for, given one process's command
// line in words: the shell `/bin/sh -c rm -rf -- "<Root>/$1" sh <key>`, its
// newline printed as '?' or a space, or the rm the shell became,
// `rm -rf -- <Root>/<key>`. "" for any other process.
func PurgeKey(words []string) string {
	n := len(words)
	if n == 4 && words[0] == "rm" && words[1] == "-rf" && words[2] == "--" && strings.HasPrefix(words[3], Root+"/") {
		return strings.TrimPrefix(words[3], Root+"/")
	}
	if n >= 5 && words[n-2] == "sh" && strings.Contains(strings.Join(words, " "), "rm -rf -- ") {
		return words[n-1]
	}
	return ""
}

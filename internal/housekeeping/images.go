package housekeeping

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// RunnerImages is the runner's own images, <registry>/qits/qits-system-runner:<version>:
// one is pulled per rollover and nothing else removes the one it replaced.
// Java: RunnerImages.
//
// Never the running image, three belts: the image id this process's container
// runs is skipped by id; an image some container uses is skipped by `docker ps
// --filter ancestor=`; and `docker image rm` without -f refuses one a
// container uses. A process that cannot tell which image is its own removes
// nothing at all.
type RunnerImages struct {
	docker *runner.Docker
	self   string
	log    *slog.Logger
}

// NewRunnerImages is the sweep for the process in container self ("" is not in one).
func NewRunnerImages(d *runner.Docker, self string, log *slog.Logger) *RunnerImages {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &RunnerImages{docker: d, self: self, log: log}
}

// Remove removes ref when no container uses it and it is not this process's
// own; true when it went. The successor's sweep of its predecessor's image.
func (r *RunnerImages) Remove(ctx context.Context, ref, why string) bool {
	own, ok := r.OwnImageID(ctx)
	if !ok {
		return false
	}
	return r.remove(ctx, ref, own, why)
}

// SweepLeftovers removes every image of the runner's repository that is
// neither this process's own nor used by a container; how many went.
func (r *RunnerImages) SweepLeftovers(ctx context.Context) int {
	own, ok := r.OwnImageID(ctx)
	if !ok {
		return 0
	}
	listed := r.docker.Run(ctx, r.docker.Argv.ImageLsFormat("{{.Repository}}:{{.Tag}}|{{.ID}}"))
	if !listed.OK() || listed.StdoutTruncated {
		r.log.Warn(fmt.Sprintf("%s could not list the node's images: %s", identity.LogName, listed.Detail()))
		return 0
	}
	removed := 0
	for _, line := range strings.Split(listed.Stdout, "\n") {
		fields := strings.Split(strings.TrimSpace(line), "|")
		if len(fields) < 2 {
			continue
		}
		ref, id := strings.TrimSpace(fields[0]), strings.TrimSpace(fields[1])
		colon := strings.LastIndexByte(ref, ':')
		if colon <= 0 || !IsRunnerRepository(ref[:colon]) {
			continue
		}
		if strings.HasSuffix(ref, ":<none>") || SameImage(id, own) {
			// Untagged is dangling, the prune's; the running image is never touched.
			continue
		}
		if r.remove(ctx, ref, own, "a leftover runner image") {
			removed++
		}
	}
	if removed > 0 {
		r.log.Info(fmt.Sprintf("%s removed %d leftover runner image(s)", identity.LogName, removed))
	}
	return removed
}

// IsRunnerRepository is <registry>/qits/qits-system-runner-go (this runner's own, identity.ImageRepository), or the bare repository; never the Java runner's qits/qits-system-runner.
func IsRunnerRepository(repository string) bool {
	return repository == identity.ImageRepository || strings.HasSuffix(repository, "/"+identity.ImageRepository)
}

func (r *RunnerImages) remove(ctx context.Context, ref, own, why string) bool {
	who := identity.LogName
	inspectArgv, err := r.docker.Argv.ImageInspectFormat(ref, "{{.Id}}")
	if err != nil {
		r.log.Warn(fmt.Sprintf("%s ignored an image reference: %v", who, err))
		return false
	}
	inspected := r.docker.Run(ctx, inspectArgv)
	if !inspected.OK() {
		return false // already gone: by hand, or by another runner on the node
	}
	id := strings.TrimSpace(inspected.Stdout)
	if id == "" || SameImage(id, own) {
		return false
	}
	usersArgv, err := r.docker.Argv.PsAncestor(id)
	if err != nil {
		r.log.Warn(fmt.Sprintf("%s ignored an image reference: %v", who, err))
		return false
	}
	users := r.docker.Run(ctx, usersArgv)
	if !users.OK() {
		r.log.Warn(fmt.Sprintf("%s left %s: could not ask which containers use it: %s", who, ref, users.Detail()))
		return false
	}
	if strings.TrimSpace(users.Stdout) != "" {
		r.log.Info(fmt.Sprintf("%s left %s: a container still uses it", who, ref))
		return false
	}
	rmArgv, err := r.docker.Argv.ImageRmRefs([]string{ref})
	if err != nil {
		r.log.Warn(fmt.Sprintf("%s ignored an image reference: %v", who, err))
		return false
	}
	if gone := r.docker.Run(ctx, rmArgv); !gone.OK() {
		r.log.Warn(fmt.Sprintf("%s could not remove %s (%s): %s", who, ref, why, gone.Detail()))
		return false
	}
	r.log.Info(fmt.Sprintf("%s removed %s (%s)", who, ref, why))
	return true
}

// OwnImageID is the full id of the image this process's container runs; false when it cannot be told.
func (r *RunnerImages) OwnImageID(ctx context.Context) (string, bool) {
	if r.self == "" || !safeName(r.self) {
		return "", false
	}
	answered := r.docker.Run(ctx, r.docker.Argv.SwarmContainerInspect(r.self, "{{.Image}}"))
	id := ""
	if answered.OK() {
		id = strings.TrimSpace(answered.Stdout)
	}
	if id == "" {
		why := answered.Detail()
		if answered.OK() {
			why = "docker answered nothing"
		}
		r.log.Warn(fmt.Sprintf("%s cannot tell which image it runs (%s); it removes no runner image", identity.LogName, why))
		return "", false
	}
	return id, true
}

// SameImage is two image ids, either possibly without sha256: or truncated.
func SameImage(a, b string) bool {
	x, y := strings.TrimPrefix(a, "sha256:"), strings.TrimPrefix(b, "sha256:")
	if x == "" || y == "" {
		return false
	}
	return strings.HasPrefix(x, y) || strings.HasPrefix(y, x)
}

// --- which container this process runs in (Java: the toolkit's SelfContainer) -----------------

var (
	mountedID = regexp.MustCompile(`/containers/([0-9a-f]{64})/(?:hostname|hosts|resolv\.conf)\s`)
	shortID   = regexp.MustCompile(`^[0-9a-f]{12,64}$`)
)

// DetectSelf is this process's container id from /proc/self/mountinfo, then
// HOSTNAME when it looks like an id; "" when it is not in a docker container.
func DetectSelf() string {
	mountinfo, _ := os.ReadFile("/proc/self/mountinfo")
	return SelfFrom(string(mountinfo), os.Getenv("HOSTNAME"))
}

// SelfFrom is DetectSelf's pure half.
func SelfFrom(mountinfo, hostname string) string {
	if m := mountedID.FindStringSubmatch(mountinfo); m != nil {
		return m[1]
	}
	if h := strings.TrimSpace(hostname); shortID.MatchString(h) {
		return h
	}
	return ""
}

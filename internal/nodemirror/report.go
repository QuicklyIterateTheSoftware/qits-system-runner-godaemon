package nodemirror

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Checks is "nodeMirror": read-only, one docker inspect and no container
// (qits-4386 part 3), always ok. Java: TargetHealthChecks.nodeMirror.
func (a *Area) Checks() []runner.HealthCheck {
	return []runner.HealthCheck{runner.HealthCheckFunc{CheckName: "nodeMirror", Fn: func(ctx context.Context) runner.CheckResult {
		return a.Check(ctx, a.current())
	}}}
}

// Check is the nodeMirror check for cfg.
func (a *Area) Check(ctx context.Context, cfg *protocol.NodeMirror) runner.CheckResult {
	data := a.Report(ctx, cfg)
	option := "off"
	if data["option"] == true {
		option = "on"
	}
	detail := "node mirror " + option + ", " + data["container"].(string) + " " + data["state"].(string) +
		", git routed to " + data["routing"].(string)
	if arts := data["artifacts"].(map[string]any); arts["on"] == true {
		if arts["routed"] == true {
			detail += ", artifacts routed to the mirror"
		} else {
			detail += ", artifacts not routed"
		}
	}
	if images := data["images"].(map[string]any); images["on"] == true {
		if images["ready"] == true {
			detail += ", images ready"
		} else {
			detail += ", images not ready"
		}
		if images["builder"] == true {
			detail += ", the builder pulls through it"
		} else {
			detail += ", not in the builder's toml"
		}
	}
	if hold, ok := data["hold"].(map[string]any); ok {
		detail += fmt.Sprintf(", to be stopped since %s, no release command starts while %s", hold["since"], hold["waits"])
	}
	return runner.CheckResult{OK: true, Detail: detail, Data: data}
}

// Report is the check's data: {option, container, state, health, stamp,
// configuredStamp, gateway, routing, artifacts, images, resets}, plus probe
// {git, artifacts}: the last probe of each part, reached, unreachable or
// unknown (timed out). routing is mirror, githost, unreachable, unwritten, or
// unknown (timed out) while the last git probe timed out and the file names
// no mirror. While release commands wait for the mirror's end there is hold
// {since, waits}: since when, and what for.
func (a *Area) Report(ctx context.Context, cfg *protocol.NodeMirror) map[string]any {
	seen := a.Mirror(ctx)
	wanted := off()
	if cfg != nil {
		wanted = *cfg
	}
	applied := a.Applied()
	gateway := a.ImageCacheGateway(&wanted)
	a.mu.Lock()
	defer a.mu.Unlock()
	last := a.built
	data := map[string]any{
		"option":    wanted.Git,
		"container": a.container,
		"state":     seen.State(),
		"health":    nilIfEmpty(seen.Health),
		"stamp":     nilIfEmpty(seen.Stamp),
	}
	data["configuredStamp"], data["gateway"] = nil, nil
	if last != nil {
		data["configuredStamp"], data["gateway"] = last.Stamp, last.Gateway
	}
	switch {
	case a.written == nil && a.gitReach.last != unknownTimedOut:
		data["routing"] = "unwritten"
	case a.written != nil && *a.written != "":
		data["routing"] = "mirror"
	case a.gitReach.last == unknownTimedOut:
		data["routing"] = unknownTimedOut
	case a.gitReach.unreachable:
		data["routing"] = "unreachable"
	default:
		data["routing"] = "githost"
	}
	key := ""
	runs := a.ofLocked(seen.Stamp) // the kept mirror while the wanted one's image is not here (qits-5049)
	if runs != nil {
		key = runs.Stamp + "@" + runs.Gateway
	}
	current := runs != nil && runs.Stamp == seen.Stamp && seen.Healthy()
	data["artifacts"] = map[string]any{
		"on":     wanted.Artifacts,
		"ready":  wanted.Artifacts && current && key == a.artifactsReach.reachedFor,
		"routed": a.writtenArts != nil && *a.writtenArts != "",
	}
	var buildGateway any
	if last != nil && last.BuildGateway != "" {
		buildGateway = last.BuildGateway
	}
	data["images"] = map[string]any{
		"on":           wanted.Images,
		"ready":        wanted.Images && current && runs.BuildGateway != "",
		"buildGateway": buildGateway,
		"volume":       a.imagesVolume,
		"builder":      gateway != "" && wanted.Images,
	}
	data["probe"] = map[string]any{"git": nilIfEmpty(a.gitReach.last), "artifacts": nilIfEmpty(a.artifactsReach.last)}
	data["resets"] = map[string]any{"git": applied.Git, "artifacts": applied.Artifacts, "images": applied.Images}
	if a.holdingLocked() {
		data["hold"] = map[string]any{"since": a.hold.since.UTC().Format(time.RFC3339), "waits": a.hold.waits}
	}
	return data
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// --- NodeImages, the runner's own image ----------------------------------------------------------

// ensureImage is "" when image is here (already, or pulled now), else why not.
// Never a pull of an image that is already here. Java: NodeImages.ensure.
func (a *Area) ensureImage(ctx context.Context, image string) string {
	if a.Present(ctx, image) {
		return ""
	}
	return a.pullImage(ctx, image)
}

// pulling is the pull of a replacement's image, on a goroutine of its own.
type pulling struct {
	image  string
	cancel context.CancelFunc
	// done is closed when the pull ended; why, read after it, is "" for one that worked.
	done chan struct{}
	why  string
	// said is the causes logged for this image.
	said map[string]bool
}

// clientPort is the runner's own port in a network error, another one at every attempt.
var clientPort = regexp.MustCompile(`:[0-9]+->`)

// replacementHere is whether cfg's image is on the node, asked before the old
// mirror is touched (qits-5049). While it is not, one pull of it runs beside
// the passes, started again by the first pass after it failed; a pull of an
// image no longer wanted ends. Never waits for a pull.
func (a *Area) replacementHere(ctx context.Context, cfg protocol.NodeMirror) bool {
	image, last := str(cfg.Image), a.pulling
	if last != nil && last.image != image {
		last.cancel()
		a.pulling, last = nil, nil
	}
	if a.Present(ctx, image) {
		if last != nil && len(last.said) > 0 {
			a.log.Info(fmt.Sprintf("system-runner has its node mirror's image %s now", image))
		}
		return true
	}
	said := map[string]bool{}
	if last == nil {
		a.log.Info(fmt.Sprintf("system-runner pulls its node mirror's image %s; the old mirror stays until it is here", image))
	} else {
		select {
		case <-last.done:
		default:
			return false
		}
		said = last.said
		why := last.why
		if why == "" {
			why = "docker does not have it after its pull"
		}
		why = names.Brief(redact(why, cfg))
		if cause := clientPort.ReplaceAllString(why, "->"); !said[cause] {
			said[cause] = true
			a.log.Warn(fmt.Sprintf("system-runner could not pull its node mirror's image %s, so the old mirror stays"+
				" and it tries again at every look: %s", image, why))
		}
	}
	a.pulling = a.startPull(image, said)
	return false
}

func (a *Area) startPull(image string, said map[string]bool) *pulling {
	ctx, cancel := context.WithCancel(context.Background())
	p := &pulling{image: image, cancel: cancel, done: make(chan struct{}), said: said}
	go func() {
		select {
		case <-a.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	go func() {
		defer cancel()
		defer close(p.done)
		defer func() {
			if r := recover(); r != nil {
				p.why = fmt.Sprintf("the pull failed: %v", r)
			}
		}()
		p.why = a.pullImage(ctx, image)
	}()
	return p
}

// pullImage pulls image under the pull deadline: "" when it did, else why not.
func (a *Area) pullImage(ctx context.Context, image string) string {
	if a.registry != nil {
		return a.registry.PullImage(ctx, image)
	}
	argv, err := a.docker.Argv.Pull(image)
	if err != nil {
		return err.Error()
	}
	if pulled := a.docker.RunWithin(ctx, argv, a.docker.PullDeadline); !pulled.OK() {
		return pulled.Detail()
	}
	return ""
}

// Present is whether image is on this node; a reference the belt refuses is not.
// Java: NodeImages.present.
func (a *Area) Present(ctx context.Context, image string) bool {
	argv, err := a.docker.Argv.ImageInspectFormat(image, "{{.Id}}")
	return err == nil && a.docker.Run(ctx, argv).OK()
}

func ownerLabel() string { return identity.OwnerLabel() }

var (
	mountedID = regexp.MustCompile(`/containers/([0-9a-f]{64})/(?:hostname|hosts|resolv\.conf)\s`)
	shortID   = regexp.MustCompile(`^[0-9a-f]{12,64}$`)
)

// ownImage is the image this process's container runs, read once docker
// answered and kept; "" off a container or while docker cannot say. Java:
// NodeMirrorPlane.ownImage.
type ownImage struct {
	docker *runner.Docker
	mu     sync.Mutex
	image  string
}

func (o *ownImage) get(ctx context.Context) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.image != "" {
		return o.image
	}
	self := selfContainer()
	if self == "" {
		return ""
	}
	argv, err := o.docker.Argv.InspectTypeContainerFormat(self, "{{.Config.Image}}")
	if err != nil {
		return ""
	}
	r := o.docker.Run(ctx, argv)
	if image := strings.TrimSpace(r.Stdout); r.OK() && image != "" {
		o.image = image
	}
	return o.image
}

func selfContainer() string {
	mountinfo, _ := os.ReadFile("/proc/self/mountinfo")
	if m := mountedID.FindStringSubmatch(string(mountinfo)); m != nil {
		return m[1]
	}
	if h := strings.TrimSpace(os.Getenv("HOSTNAME")); shortID.MatchString(h) {
		return h
	}
	return ""
}

// OwnImage is the image this runner's container runs, "" while it cannot be
// told: the leases area's Deps.OwnImage may take it.
func (a *Area) OwnImage(ctx context.Context) string { return a.helper(ctx) }

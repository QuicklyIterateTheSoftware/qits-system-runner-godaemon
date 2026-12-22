package nodemirror

import (
	"context"
	"os"
	"regexp"
	"strings"
	"sync"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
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
	return runner.CheckResult{OK: true, Detail: detail, Data: data}
}

// Report is the check's data: {option, container, state, health, stamp,
// configuredStamp, gateway, routing, artifacts, images, resets}, plus probe
// {git, artifacts}: the last probe of each part, reached, unreachable or
// unknown (timed out). routing is mirror, githost, unreachable, unwritten, or
// unknown (timed out) while the last git probe timed out and the file names
// no mirror.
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
	if last != nil {
		key = last.Stamp + "@" + last.Gateway
	}
	current := last != nil && last.Stamp == seen.Stamp && seen.Healthy()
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
		"ready":        wanted.Images && current && last.BuildGateway != "",
		"buildGateway": buildGateway,
		"volume":       a.imagesVolume,
		"builder":      gateway != "" && wanted.Images,
	}
	data["probe"] = map[string]any{"git": nilIfEmpty(a.gitReach.last), "artifacts": nilIfEmpty(a.artifactsReach.last)}
	data["resets"] = map[string]any{"git": applied.Git, "artifacts": applied.Artifacts, "images": applied.Images}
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

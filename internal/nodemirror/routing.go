package nodemirror

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Routing is the git routing file's content for a githost git base: fetches
// through the mirror, pushes never redirected. Java: NodeMirrorPlane.routing.
func Routing(gateway, githost string) string {
	root := Root(githost)
	return "[url \"http://" + gateway + ":" + strconv.Itoa(Port) + "/git/\"]\n\tinsteadOf = " + trimSlash(githost) +
		"/\n[url \"" + root + "\"]\n\tpushInsteadOf = " + root + "\n"
}

// Root is https://host[:port]/ of a git base.
func Root(base string) string {
	u, err := url.Parse(trimSlash(base))
	if err != nil {
		return trimSlash(base) + "/"
	}
	return u.Scheme + "://" + u.Host + "/"
}

// NodeArtifacts is each artifacts variable as the mirror at gateway serves it,
// in ARTIFACTS_VARIABLES' order (the keys of names.ArtifactsVariables).
func NodeArtifacts(gateway string) []KV {
	registry := "http://" + gateway + ":" + strconv.Itoa(Port) + "/artifacts/registry"
	return []KV{
		{"QITS_MAVEN_REPOSITORY_URL", registry + "/artifacts/maven/maven"},
		{"QITS_MAVEN_CENTRAL_URL", registry + "/artifacts/maven/central"},
		{"QITS_MAVEN_GOOGLE_URL", registry + "/artifacts/maven/google"},
		{"QITS_NPM_REGISTRY_URL", registry + "/artifacts/npm/npm/"},
		{"QITS_NPM_PROXY_URL", registry + "/artifacts/npm/npmjs/"},
		{"GOPROXY", registry + "/artifacts/go/go," + registry + "/artifacts/go/golang,off"},
	}
}

// ArtifactsEnvText is artifacts.env for gateway: one QITS_NODE_<variable>=<url> line each.
func ArtifactsEnvText(gateway string) string {
	var out strings.Builder
	for _, kv := range NodeArtifacts(gateway) {
		out.WriteString(NodeName(kv.Key) + "=" + kv.Value + "\n")
	}
	return out.String()
}

// NodeGitURL is http://<gateway>:47380/git/.
func NodeGitURL(gateway string) string {
	return "http://" + gateway + ":" + strconv.Itoa(Port) + "/git/"
}

// HTTPProbe asks url from this process (qits-4386: no container), at most
// ProbeTimeout: ok on a 2xx, TimedOut when it did not answer in time.
func HTTPProbe(ctx context.Context, target string) ProbeAnswer {
	ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return ProbeAnswer{Detail: err.Error()}
	}
	client := &http.Client{Timeout: ProbeTimeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		var ne net.Error
		timedOut := errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
		return ProbeAnswer{TimedOut: timedOut, Detail: err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return ProbeAnswer{Detail: target + " answered " + resp.Status}
	}
	return ProbeAnswer{OK: true}
}

// route brings both routing files and the RELEASE values to what the mirror
// can serve now: one inspect when the mirror should run, none when not.
func (a *Area) route(ctx context.Context, cfg protocol.NodeMirror) {
	a.mu.Lock()
	now := a.built
	a.mu.Unlock()
	var seen *Seen
	if cfg.Any() && Refusal(cfg) == "" && now != nil {
		s := a.Mirror(ctx)
		seen = &s
		a.mu.Lock()
		now = a.ofLocked(s.Stamp)
		a.mu.Unlock()
	}
	if seen != nil && seen.Presence == "UNKNOWN" {
		// qits-4386: docker did not answer, which says nothing about the mirror: the routing stays
		a.log.Warn("system-runner does not know how its node mirror is: " + seen.Detail)
		return
	}
	serving := a.serving(cfg, now, seen)
	git := a.desiredRouting(ctx, cfg, now, serving)
	artifacts := a.desiredArtifacts(ctx, cfg, now, serving)
	if git != "" {
		a.openState(ctx) // before a RELEASE lease is told the git base
	} else {
		a.publishReleaseGit("") // withdrawn from new RELEASE leases before the file goes empty
	}
	gitRouted := a.writeIfChanged(ctx, GitRouting, git) && git != ""
	if gitRouted {
		a.publishReleaseGit(NodeGitURL(now.Gateway))
	} else {
		a.publishReleaseGit("")
	}
	if artifacts == "" {
		a.publishRelease(nil)
	}
	artsRouted := a.writeIfChanged(ctx, ArtifactsRouting, artifacts) && artifacts != ""
	if artsRouted {
		a.publishRelease(NodeArtifacts(now.Gateway))
	} else {
		a.publishRelease(nil)
	}
}

func (a *Area) serving(cfg protocol.NodeMirror, now *Desired, seen *Seen) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !cfg.Any() || Refusal(cfg) != "" || now == nil || seen == nil || !seen.Healthy() || now.Stamp != seen.Stamp {
		a.gitReach.forget()
		a.artifactsReach.forget()
		return false
	}
	return true
}

func (a *Area) desiredRouting(ctx context.Context, cfg protocol.NodeMirror, now *Desired, serving bool) string {
	if !serving || !cfg.Git {
		a.mu.Lock()
		a.gitReach.forget()
		a.mu.Unlock()
		return ""
	}
	path := Ready
	if cfg.Artifacts {
		path = ReadyGit
	}
	if a.reachable(ctx, &a.gitReach, path, now) {
		return Routing(now.Gateway, now.githost(cfg))
	}
	return ""
}

// githost is the git base the mirror was made with: a kept one may have
// another than cfg, whose own is taken when the mirror's is not known.
func (d *Desired) githost(cfg protocol.NodeMirror) string {
	for _, kv := range d.Env {
		if kv.Key == EnvGithostURL {
			return kv.Value
		}
	}
	return str(cfg.GithostURL)
}

func (a *Area) desiredArtifacts(ctx context.Context, cfg protocol.NodeMirror, now *Desired, serving bool) string {
	if !serving || !cfg.Artifacts {
		a.mu.Lock()
		a.artifactsReach.forget()
		a.mu.Unlock()
		return ""
	}
	if a.reachable(ctx, &a.artifactsReach, ReadyArtifacts, now) {
		return ArtifactsEnvText(now.Gateway)
	}
	return ""
}

// reachable is whether the mirror's path answers, asked from this process
// over the network (qits-4386 part 3: no container). A success is kept for
// this build and gateway. A probe that timed out says nothing about the
// mirror, whose own health check said healthy: it is taken as reached unless
// the last real answer for this build and gateway was a refusal.
func (a *Area) reachable(ctx context.Context, r *reach, path string, now *Desired) bool {
	key := now.Stamp + "@" + now.Gateway
	a.mu.Lock()
	if key == r.reachedFor {
		a.mu.Unlock()
		return true
	}
	a.mu.Unlock()
	target := "http://" + now.Gateway + ":" + strconv.Itoa(Port) + path
	probed := a.probe(ctx, target)
	a.mu.Lock()
	defer a.mu.Unlock()
	if probed.TimedOut {
		r.last = unknownTimedOut
		refused := key == r.refusedFor
		how := "and goes on as its health check says healthy"
		if refused {
			how = "and goes on as it was refused before"
		}
		a.log.Warn(fmt.Sprintf("system-runner does not know whether its healthy node mirror's %s is reachable at %s,"+
			" %s: %s", r.what, target, how, names.Brief(probed.Detail)))
		if refused {
			return false
		}
		r.reachedFor = key
		return true
	}
	if !probed.OK {
		if !r.unreachable {
			a.log.Warn(fmt.Sprintf("system-runner's node mirror is healthy but its %s is not reachable at %s: %s",
				r.what, target, names.Brief(probed.Detail)))
		}
		r.unreachable, r.refusedFor, r.last = true, key, "unreachable"
		return false
	}
	r.unreachable, r.refusedFor, r.reachedFor, r.last = false, "", key, "reached"
	return true
}

// openState makes the git state volume's root 0755 once per mirror container
// and process (qits-3986), by a helper container of a unique name.
func (a *Area) openState(ctx context.Context) {
	a.mu.Lock()
	open := a.stateOpen
	a.mu.Unlock()
	if open {
		return
	}
	image := a.helper(ctx)
	if image == "" {
		return
	}
	volume, err := a.servedVolume(ctx)
	if err != nil || volume == "" {
		return // asked again at the next look
	}
	spec := a.helpers.Removed(image, a.helpers.Name(a.writer)).Network("none").
		Volume(volume+":"+OpenerTarget).Entrypoint("/bin/sh").Args("-c", OpenScript, OpenerArg0).Build()
	opened := a.help(ctx, spec, "")
	if !opened.OK() {
		a.log.Warn(fmt.Sprintf("system-runner could not make %s readable for its release leases, so their checkouts"+
			" borrow no objects from it: %s", volume, names.Brief(opened.Detail())))
		return
	}
	a.mu.Lock()
	a.stateOpen = true
	a.mu.Unlock()
	a.log.Info(fmt.Sprintf("system-runner made %s readable for its release leases", volume))
}

// help runs one helper (qits-4386 part 4): a unique name, the owner label, and
// on a timeout its container removed in the background; file is what it
// writes ("" none), written again at the next look.
func (a *Area) help(ctx context.Context, spec docker.HostRunSpec, file string) runner.DockerResult {
	return a.helpFor(ctx, spec, file, a.docker.Deadline)
}

func (a *Area) helpFor(ctx context.Context, spec docker.HostRunSpec, file string, deadline time.Duration) runner.DockerResult {
	r := a.helpers.Run(ctx, spec, deadline)
	if r.TimedOut {
		a.mu.Lock()
		a.timedOutHelpers[spec.Name] = true
		if file != "" {
			a.writeAgain[file] = LeftHelperLooks
		}
		a.mu.Unlock()
	}
	return r
}

// WriterSpec is the writer's docker run --rm of name: --network none, the
// routing volume at /node-git, the content in its env, /bin/sh -c <script> <arg0>.
func (a *Area) WriterSpec(name string, f RoutingFile, image, content string) docker.HostRunSpec {
	return a.helpers.Removed(image, name).Network("none").Volume(a.nodeGitVolume+":"+WriterTarget).
		Env(f.ContentEnv, content).Entrypoint("/bin/sh").Args("-c", f.Script, f.Arg0).Build()
}

func (a *Area) writtenOf(f RoutingFile) *string {
	if f.File == File {
		return a.written
	}
	return a.writtenArts
}

// writeIfChanged writes content unless this process already wrote exactly
// that and nothing may have written over it. True when the file holds content
// afterwards; also when only a second write of the same content failed.
func (a *Area) writeIfChanged(ctx context.Context, f RoutingFile, content string) bool {
	a.mu.Lock()
	w := a.writtenOf(f)
	same := w != nil && *w == content
	again := a.writeAgain[f.File] > 0
	a.mu.Unlock()
	if same && !again {
		return true
	}
	if a.helper(ctx) == "" {
		a.log.Debug(fmt.Sprintf("system-runner writes no %s: it has no image of its own to write with", f.File))
		return same
	}
	failed := a.write(ctx, f, content)
	if failed != "" {
		a.log.Warn(failed)
	} else {
		a.mu.Lock()
		if a.writeAgain[f.File]--; a.writeAgain[f.File] <= 0 {
			delete(a.writeAgain, f.File)
		}
		a.mu.Unlock()
	}
	return same || failed == ""
}

// write writes content to f: "" when it did, else why not.
func (a *Area) write(ctx context.Context, f RoutingFile, content string) string {
	image := a.helper(ctx)
	if image == "" {
		return "the runner has no image of its own to write it with"
	}
	argv, err := a.docker.Argv.VolumeCreate(a.docker.Namespace, docker.VolumeSpec{Name: a.nodeGitVolume},
		map[string]string{ownerLabel(): a.targetID})
	if volume := a.run(ctx, argv, err); !volume.OK() {
		return "system-runner could not create " + a.nodeGitVolume + ": " + volume.Detail()
	}
	wrote := a.help(ctx, a.WriterSpec(a.helpers.Name(a.writer), f, image, content), f.File)
	if !wrote.OK() {
		return "system-runner could not write " + a.nodeGitVolume + "/" + f.File + ": " + names.Brief(wrote.Detail())
	}
	a.mu.Lock()
	before := a.writtenOf(f)
	c := content
	if f.File == File {
		a.written = &c
	} else {
		a.writtenArts = &c
	}
	a.mu.Unlock()
	first := strings.SplitN(content, "\n", 2)[0]
	switch {
	case f.File == File && content == "":
		a.log.Info("system-runner routes its leases' git to githost" + ifBefore(before, ": the node mirror is off or not healthy"))
	case f.File == File:
		a.log.Info("system-runner routes its leases' git reads to the node mirror: " + first)
	case content == "":
		a.log.Info("system-runner routes its leases' artifacts to the platform" +
			ifBefore(before, ": the node mirror's artifacts part is off or not ready"))
	default:
		a.log.Info("system-runner routes its leases' artifacts through the node mirror: " + first)
	}
	return ""
}

func ifBefore(before *string, text string) string {
	if before == nil {
		return ""
	}
	return text
}

func (a *Area) publishReleaseGit(u string) {
	a.mu.Lock()
	if u == a.leaseGit {
		a.mu.Unlock()
		return
	}
	a.leaseGit = u
	a.mu.Unlock()
	if u == "" {
		a.log.Info("system-runner's new RELEASE leases fetch git from the githost alone")
	} else {
		a.log.Info("system-runner's new RELEASE leases fetch git through the node mirror first: " + u)
	}
}

func (a *Area) publishRelease(values []KV) {
	m := map[string]string{}
	for _, kv := range values {
		m[kv.Key] = kv.Value
	}
	a.mu.Lock()
	if equalMaps(m, a.leaseArtifacts) {
		a.mu.Unlock()
		return
	}
	a.leaseArtifacts = m
	a.mu.Unlock()
	if len(m) == 0 {
		a.log.Info("system-runner's new RELEASE leases resolve artifacts from the platform")
	} else {
		a.log.Info("system-runner's new RELEASE leases resolve artifacts through the node mirror: " + m["QITS_MAVEN_REPOSITORY_URL"])
	}
}

// --- what leases read ------------------------------------------------------------------------

// ReleaseWaitsFor is why a RELEASE command must not start now under cfg
// (qits-3986): the parts it runs that are not routed yet; "" when none.
func (a *Area) ReleaseWaitsFor(cfg *protocol.NodeMirror) string {
	if cfg == nil || !cfg.Any() || Refusal(*cfg) != "" {
		return ""
	}
	a.mu.Lock()
	arts, git := len(a.leaseArtifacts), a.leaseGit
	a.mu.Unlock()
	var parts []string
	if cfg.Artifacts && arts == 0 {
		parts = append(parts, "artifacts")
	}
	if cfg.Git && git == "" {
		parts = append(parts, "git")
	}
	if cfg.Images && a.ImageCacheGateway(cfg) == "" {
		parts = append(parts, "image cache")
	}
	if len(parts) == 0 {
		return ""
	}
	return "the node mirror does not serve its " + strings.Join(parts, ", ") +
		" yet; a release command reads through it only, so it waits"
}

// GitWaitsFor is why a release container that sees the git mirror's objects
// is not made now (qits-4030); "" while git is routed, off or refused.
func (a *Area) GitWaitsFor(cfg *protocol.NodeMirror) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.gitWaitsLocked(cfg)
}

func (a *Area) gitWaitsLocked(cfg *protocol.NodeMirror) string {
	if cfg == nil || !cfg.Git || Refusal(*cfg) != "" || a.leaseGit != "" {
		return ""
	}
	return "the node mirror does not serve its git yet; a release container that reads its objects is made once it does"
}

// ImageCacheGateway is the build network's gateway the image part binds for
// cfg while images is on, cfg runs and the last convergence read it; ""
// otherwise. The build plane's ImageCache (qits-3005).
func (a *Area) ImageCacheGateway(cfg *protocol.NodeMirror) string {
	if cfg == nil || !cfg.Images || Refusal(*cfg) != "" {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.built == nil {
		return ""
	}
	return a.built.BuildGateway
}

// Artifacts is the leases port: the values a lease of kind gets now.
func (a *Area) Artifacts(kind names.NodeArtifacts) map[string]string {
	if !kind.InEnvironment() {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	values := copyMap(a.leaseArtifacts)
	if a.leaseGit != "" {
		values[names.NodeGitURL] = a.leaseGit
	}
	return values
}

// ReleaseWaits is the leases port: why a release command waits for the mirror now.
func (a *Area) ReleaseWaits() string {
	if a.holding() {
		return HoldWaits
	}
	return a.ReleaseWaitsFor(a.current())
}

func (a *Area) current() *protocol.NodeMirror {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.config == nil {
		return nil
	}
	c := *a.config
	return &c
}

func equalMaps(x, y map[string]string) bool {
	if len(x) != len(y) {
		return false
	}
	for k, v := range x {
		if w, ok := y[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

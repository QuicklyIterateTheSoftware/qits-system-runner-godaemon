package buildplane

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// The target's own buildkitd, which every image build lease dials as
// BUILDKIT_HOST. Java: BuildPlane (its class comment is the specification):
//
//   - builder qits-system-runner-buildkitd-<id8>, also its address on the
//     build network (tcp://qits-system-runner-buildkitd-<id8>:1234);
//   - network qits-system-runner-build-<id8>, a bridge every image build lease joins;
//   - state volume qits-system-runner-buildkitd-state-<id8>, its content store.
//
// Never qits-buildkitd or qits-buildkitd-state (qits-containers' platform
// builder). Started on the first image build lease, not at boot. Ownership is
// the stamp label qits.system.runner.buildkitd, never the owner label. One
// fixed privileged docker run, no join after it (qits-2270). Under a memory
// cap (qits-2503, qits-3957), raised in place, never lowered under a running
// build. Never replaced under a running build (qits-2260). Through the node's
// image cache first (qits-3005).

const (
	// Builder is the builder's purpose. Java: BuildPlane.BUILDER.
	Builder = "buildkitd"
	// NetworkPurpose is the build network's purpose. Java: BuildPlane.NETWORK.
	NetworkPurpose = "build"
	// State is the state volume's purpose. Java: BuildPlane.STATE.
	State = "buildkitd-state"
	// Port is the port buildkitd listens on for the leases.
	Port = 1234
	// StampLabelSuffix is the stamp label below the namespace: qits.system.runner.buildkitd.
	StampLabelSuffix = "buildkitd"
	// ExecNameserver is docker's embedded DNS, the toml's [dns].
	ExecNameserver = "127.0.0.11"
	// ImagesPort is the node mirror's image cache port (NodeMirrorPlane.IMAGES_PORT).
	ImagesPort = 47381
)

// Bootstrap is qits-containers' BUILDKITD_BOOTSTRAP, verbatim. Java: BuildPlane.BOOTSTRAP.
const Bootstrap = `set -e
mkdir -p /etc/buildkit
printf '%s' "$BUILDKITD_TOML" > /etc/buildkit/buildkitd.toml
exec buildkitd --addr unix:///run/buildkit/buildkitd.sock --addr tcp://0.0.0.0:1234
`

// workerToml is the CI runner's worker table verbatim. Java: BuildPlane.WORKER_TOML.
const workerToml = `[worker.oci]
  networkMode = "host"
  gc = true
  max-parallelism = %d
[[worker.oci.gcpolicy]]
  keepDuration = "72h"
[[worker.oci.gcpolicy]]
  maxUsedSpace = "20GB"
[[worker.oci.gcpolicy]]
  all = true
  maxUsedSpace = "20GB"
`

// PlatformNames are qits-containers' platform builder and its volume: never
// created, used or removed here.
var PlatformNames = map[string]bool{"qits-buildkitd": true, "qits-buildkitd-state": true}

var (
	ipv4     = regexp.MustCompile(`^(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])(\.(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])){3}$`)
	registry = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}(:[0-9]{1,5})?$`)
	fullID   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// IPv4 reports whether s is an IPv4 address literal. Java: NodeMirrorPlane.IPV4.
func IPv4(s string) bool { return ipv4.MatchString(s) }

// Names are the three names of one target's build plane. Java: BuildPlane.Names.
type Names struct {
	Builder, Network, StateVolume string
}

// NamesOf derives them; an error if a derivation ever spelled a platform name.
func NamesOf(targetID string) (Names, error) {
	var n Names
	var err error
	if n.Builder, err = identity.NodeName(targetID, Builder); err != nil {
		return n, err
	}
	if n.Network, err = identity.NodeName(targetID, NetworkPurpose); err != nil {
		return n, err
	}
	if n.StateVolume, err = identity.NodeName(targetID, State); err != nil {
		return n, err
	}
	for _, name := range []string{n.Builder, n.Network, n.StateVolume} {
		if PlatformNames[name] || !strings.HasPrefix(name, identity.NamePrefix+"-") {
			return n, fmt.Errorf("%s is not this runner's to create", name)
		}
	}
	return n, nil
}

// Address is what an image build lease is handed as BUILDKIT_HOST.
func (n Names) Address() string { return "tcp://" + n.Builder + ":" + strconv.Itoa(Port) }

// Teardown is the container, then its network, then its volume.
func (n Names) Teardown() []runner.TeardownItem {
	return []runner.TeardownItem{
		{Kind: runner.TeardownContainer, Name: n.Builder},
		{Kind: runner.TeardownNetwork, Name: n.Network},
		{Kind: runner.TeardownVolume, Name: n.StateVolume},
	}
}

// StampLabel is qits.system.runner.buildkitd.
func StampLabel() string { return identity.DriverNamespace() + StampLabelSuffix }

// NodeCache is the node's image cache (qits-3005): the node mirror's images
// listener at the build network's gateway. Java: BuildPlane.NodeCache.
type NodeCache struct {
	Gateway, RegistryHost, ImageMirrorHost string
}

// NodeCacheOf is the cache for these Ack urls at gateway; nil when the gateway
// is not IPv4 or neither url names a host.
func NodeCacheOf(gateway string, registryURL, imageMirrorURL *string) *NodeCache {
	if !IPv4(gateway) {
		return nil
	}
	r, m := HostOf(registryURL), HostOf(imageMirrorURL)
	if r == "" && m == "" {
		return nil
	}
	return &NodeCache{Gateway: gateway, RegistryHost: r, ImageMirrorHost: m}
}

// HostOf is host[:port] of a url, the scheme and any path stripped; "" unless in charset.
func HostOf(url *string) string {
	if url == nil {
		return ""
	}
	rest := strings.TrimSpace(*url)
	if i := strings.Index(rest, "://"); i >= 0 {
		rest = rest[i+3:]
	}
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[:i]
	}
	if registry.MatchString(rest) {
		return rest
	}
	return ""
}

// Address is <gw>:47381.
func (c NodeCache) Address() string { return c.Gateway + ":" + strconv.Itoa(ImagesPort) }

// HTTPRegistries is http with the cache's address added, once.
func (c NodeCache) HTTPRegistries(http []string) []string {
	out := uniq(http)
	for _, h := range out {
		if h == c.Address() {
			return out
		}
	}
	return append(out, c.Address())
}

// Mirrors is merged (from=to pairs) with the cache's entries before every
// entry of each host they serve. Java: NodeCache.mirrors.
func (c NodeCache) Mirrors(merged []string) []string {
	var hosts []string
	byHost := map[string][]string{}
	add := func(host string) {
		if _, ok := byHost[host]; !ok {
			hosts = append(hosts, host)
			byHost[host] = nil
		}
	}
	for _, pair := range merged {
		split := strings.IndexByte(pair, '=')
		host := pair[:split]
		add(host)
		byHost[host] = append(byHost[host], pair[split+1:])
	}
	if c.RegistryHost != "" {
		add(c.RegistryHost)
	}
	if c.ImageMirrorHost != "" {
		add(c.ImageMirrorHost)
	}
	var out []string
	for _, host := range hosts {
		targets := byHost[host]
		var first []string
		put := func(t string) {
			for _, f := range first {
				if f == t {
					return
				}
			}
			first = append(first, t)
		}
		if host == c.RegistryHost {
			put(c.Address() + "/r")
		}
		if host == c.ImageMirrorHost && c.ImageMirrorHost != c.RegistryHost {
			put(c.Address() + "/r")
		}
		for _, t := range targets {
			if c.RegistryHost != "" {
				if t == c.RegistryHost {
					put(c.Address() + "/r")
				} else if strings.HasPrefix(t, c.RegistryHost+"/") {
					put(c.Address() + "/r/" + t[len(c.RegistryHost)+1:])
				}
			}
			if c.ImageMirrorHost != "" && c.ImageMirrorHost != c.RegistryHost {
				if t == c.ImageMirrorHost {
					put(c.Address() + "/r")
				} else if strings.HasPrefix(t, c.ImageMirrorHost+"/") {
					put(c.Address() + "/r/" + t[len(c.ImageMirrorHost)+1:])
				}
			}
		}
		for _, t := range first {
			out = append(out, host+"="+t)
		}
	outer:
		for _, t := range targets {
			for _, f := range first {
				if f == t {
					continue outer
				}
			}
			out = append(out, host+"="+t)
		}
	}
	return out
}

// Presence is whether docker has the object a read-only look asked about.
type Presence string

const (
	Absent  Presence = "ABSENT"
	Present Presence = "PRESENT"
	Foreign Presence = "FOREIGN"
	Unknown Presence = "UNKNOWN"
)

// BuilderSeen is the builder as docker sees it now.
type BuilderSeen struct {
	Presence              Presence
	Stamp, Status, Detail string
}

// NetworkSeen is the build network as docker sees it now.
type NetworkSeen struct {
	Presence       Presence
	Driver, Detail string
}

// Plane is one build plane under its inputs: an immutable value, each With*
// answers a new one (or the same when nothing changed). The mutable state of
// Ensure (its lock, the once-only deferral log) is the plane's Shared, which
// every plane derived from one base carries. Java: BuildPlane.
type Plane struct {
	targetID        string
	docker          *runner.Docker
	log             *slog.Logger
	settings        settings.Buildkit
	slots           int
	registryMirrors []string
	nodeCache       *NodeCache
	releaseMemoryMB *int
	budget          Budget
	names           Names
	toml            string
	registryToml    string
	resolvers       func(ctx context.Context) []string
	shared          *shared
}

// NewPlane is the plane under the environment's settings alone. slots is the
// runner's own; resolvers nil is no --dns.
func NewPlane(targetID string, d *runner.Docker, log *slog.Logger, s settings.Buildkit, slots int,
	resolvers func(ctx context.Context) []string) (*Plane, error) {
	names, err := NamesOf(targetID)
	if err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if s.Image == "" {
		s.Image = settings.DefaultBuildkitImage
	}
	p := &Plane{targetID: targetID, docker: d, log: log, settings: s, names: names, resolvers: resolvers,
		shared: &shared{flight: make(chan struct{}, 1)}}
	return p.rebuild(slots, s.RegistryMirrors, nil, nil), nil
}

func (p *Plane) rebuild(slots int, mirrors []string, cache *NodeCache, releaseMB *int) *Plane {
	n := *p
	n.slots = max(1, slots)
	n.registryMirrors = append([]string(nil), mirrors...)
	n.nodeCache = cache
	n.releaseMemoryMB = releaseMB
	n.budget = BudgetOf(n.settings.ConcurrentBuilds, releaseMB)
	if cache == nil {
		n.registryToml = RenderRegistries(n.settings.HTTPRegistries, n.registryMirrors)
	} else {
		n.registryToml = RenderRegistries(cache.HTTPRegistries(n.settings.HTTPRegistries), cache.Mirrors(n.registryMirrors))
	}
	n.toml = header(n.maxParallelism()) + n.registryToml
	return &n
}

func (p *Plane) maxParallelism() int {
	if p.settings.MaxParallelism > 0 {
		return p.settings.MaxParallelism
	}
	return p.slots
}

// WithRegistryMirrors merges the Ack's mirrors over the environment's, the
// Ack's winning per source host. Always called on the environment's plane.
// nil is "the host sent none".
func (p *Plane) WithRegistryMirrors(ack map[string]string) *Plane {
	if ack == nil {
		return p
	}
	var merged []string
	for _, pair := range p.settings.RegistryMirrors {
		if _, ok := ack[pair[:strings.IndexByte(pair, '=')]]; !ok {
			merged = append(merged, pair)
		}
	}
	for _, from := range sortedKeys(ack) {
		pair := from + "=" + ack[from]
		if settings.Mirror(pair) {
			merged = append(merged, pair)
		} else {
			p.log.Warn(fmt.Sprintf("system-runner ignored the Ack's registry mirror %s: not from=to", pair))
		}
	}
	return p.rebuild(p.slots, merged, p.nodeCache, p.releaseMemoryMB)
}

// WithNodeCache replaces the cache; nil takes it away; the same plane when unchanged.
func (p *Plane) WithNodeCache(c *NodeCache) *Plane {
	if equalCache(c, p.nodeCache) {
		return p
	}
	return p.rebuild(p.slots, p.registryMirrors, c, p.releaseMemoryMB)
}

func equalCache(a, b *NodeCache) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// NodeCache is the cache this plane's toml puts first; nil while none.
func (p *Plane) NodeCache() *NodeCache { return p.nodeCache }

// WithSlots replaces the environment's slots by the Ack's; only a positive figure.
func (p *Plane) WithSlots(ackSlots int) *Plane {
	if ackSlots <= 0 {
		return p
	}
	return p.rebuild(ackSlots, p.registryMirrors, p.nodeCache, p.releaseMemoryMB)
}

// WithReleaseMemory follows the node's release memory in MB (qits-3957); nil
// or not positive is the environment's builder; the same plane when unchanged.
func (p *Plane) WithReleaseMemory(mb *int) *Plane {
	var figure *int
	if mb != nil && *mb > 0 {
		v := *mb
		figure = &v
	}
	if (figure == nil) == (p.releaseMemoryMB == nil) && (figure == nil || *figure == *p.releaseMemoryMB) {
		return p
	}
	return p.rebuild(p.slots, p.registryMirrors, p.nodeCache, figure)
}

// RenderToml is buildkitd.toml: the worker table, the DNS override, one merged table per host.
func RenderToml(httpRegistries, registryMirrors []string, maxParallelism int) string {
	return header(maxParallelism) + RenderRegistries(httpRegistries, registryMirrors)
}

func header(maxParallelism int) string {
	return fmt.Sprintf(workerToml, maxParallelism) + "[dns]\n  nameservers = [\"" + ExecNameserver + "\"]\n"
}

// RenderRegistries is one merged [registry."<host>"] table per host, the
// mirror hosts first in their order and then the http registries no mirror named.
func RenderRegistries(httpRegistries, registryMirrors []string) string {
	mirrors := map[string][]string{}
	var hosts []string
	seen := map[string]bool{}
	for _, pair := range registryMirrors {
		split := strings.IndexByte(pair, '=')
		from := pair[:split]
		mirrors[from] = append(mirrors[from], pair[split+1:])
		if !seen[from] {
			seen[from] = true
			hosts = append(hosts, from)
		}
	}
	http := map[string]bool{}
	for _, h := range httpRegistries {
		http[h] = true
		if !seen[h] {
			seen[h] = true
			hosts = append(hosts, h)
		}
	}
	var out strings.Builder
	for _, host := range hosts {
		out.WriteString("[registry.\"" + host + "\"]\n")
		if targets, ok := mirrors[host]; ok {
			out.WriteString("  mirrors = [")
			for i, t := range targets {
				if i > 0 {
					out.WriteString(", ")
				}
				out.WriteString("\"" + t + "\"")
			}
			out.WriteString("]\n")
		}
		if http[host] {
			out.WriteString("  http = true\n")
		}
	}
	return out.String()
}

// Names is the plane's names.
func (p *Plane) Names() Names { return p.names }

// Image is the builder's image.
func (p *Plane) Image() string { return p.settings.Image }

// ConcurrentBuilds is the builder's gate width (qits-3957).
func (p *Plane) ConcurrentBuilds() int { return p.budget.Width }

// MemoryCapBytes is the builder's --memory (qits-2503, qits-3957).
func (p *Plane) MemoryCapBytes() int64 { return p.budget.MemoryBytes }

// Toml is the rendered buildkitd.toml.
func (p *Plane) Toml() string { return p.toml }

// RegistryToml is the registry tables of Toml alone (qits-3959).
func (p *Plane) RegistryToml() string { return p.registryToml }

// Resolvers is the builder's resolvers now: the seam's answer, empty when it
// panics or answers nil. Asked once per Ensure.
func (p *Plane) Resolvers(ctx context.Context) (out []string) {
	if p.resolvers == nil {
		return []string{}
	}
	defer func() {
		if r := recover(); r != nil {
			p.log.Warn(fmt.Sprintf("system-runner starts its builder off the node tunnel: %v", r))
			out = []string{}
		}
	}()
	answer := p.resolvers(ctx)
	if answer == nil {
		return []string{}
	}
	return append([]string{}, answer...)
}

// ConfiguredStamp is the stamp Ensure starts the builder under now.
func (p *Plane) ConfiguredStamp(ctx context.Context) string { return p.StampWith(p.Resolvers(ctx)) }

// StampWith is the stamp over the image, the toml, the bootstrap, the state
// volume, the resolvers (only when there are any) and the memory cap.
func (p *Plane) StampWith(dns []string) string {
	return p.stamp(p.Image(), p.toml, dns, p.MemoryCapBytes())
}

func (p *Plane) stamp(image, toml string, dns []string, memory int64) string {
	material := image + "\n" + toml + "\n" + Bootstrap + "\n" + p.names.StateVolume
	if len(dns) > 0 {
		material += "\n" + strings.Join(dns, ",")
	}
	if memory > 0 {
		material += "\nmemory=" + strconv.FormatInt(memory, 10)
	}
	sum := sha256.Sum256([]byte(material))
	return hex.EncodeToString(sum[:])[:16]
}

// run is argv, or the belt's refusal as a failed result.
func (p *Plane) run(ctx context.Context, argv []string, err error) runner.DockerResult {
	if err != nil {
		return runner.DockerResult{ExitCode: -1, Stderr: err.Error()}
	}
	return p.docker.Run(ctx, argv)
}

// EnsureNetwork makes the build network when docker says it is absent; "" when
// it is there, else why not. Ensure's first step, and the node mirror's (qits-3005).
func (p *Plane) EnsureNetwork(ctx context.Context) string {
	n := p.Network(ctx)
	if n.Presence == Unknown {
		return "docker could not say whether " + p.names.Network + " exists: " + n.Detail
	}
	if n.Presence == Absent {
		argv, err := p.docker.Argv.BridgeNetworkCreate([]docker.KeyValue{{Key: identity.OwnerLabel(), Value: p.targetID}},
			nil, p.names.Network)
		created := p.run(ctx, argv, err)
		if !created.OK() && !strings.Contains(created.Detail(), "already exists") {
			return "could not create the build network " + p.names.Network + ": " + created.Detail()
		}
	}
	return ""
}

// Ensure brings the network, the state volume and the builder up under the
// configured stamp: "" when an image build lease may start, else why not. One
// at a time per base plane (a second caller waits, as Java's synchronized,
// but gives up when its ctx ends). A stale builder is replaced only when no
// image build lease is on the build network (qits-2260).
func (p *Plane) Ensure(ctx context.Context) string {
	select {
	case p.shared.flight <- struct{}{}:
	case <-ctx.Done():
		return "docker did not answer: " + ctx.Err().Error()
	}
	defer func() { <-p.shared.flight }()
	return p.ensure(ctx)
}

func (p *Plane) ensure(ctx context.Context) string {
	if why := p.EnsureNetwork(ctx); why != "" {
		return why
	}
	argv, err := p.docker.Argv.VolumeCreate(p.docker.Namespace, docker.VolumeSpec{Name: p.names.StateVolume},
		map[string]string{StampLabel(): "state"})
	if volume := p.run(ctx, argv, err); !volume.OK() {
		return "could not create " + p.names.StateVolume + ": " + volume.Detail()
	}
	dns := p.Resolvers(ctx)
	stamp := p.StampWith(dns)
	b := p.Builder(ctx)
	sh := p.shared
	switch b.Presence {
	case Unknown:
		return "docker did not answer an inspect of " + p.names.Builder + ": " + b.Detail
	case Foreign:
		return "a container named " + p.names.Builder + " exists and is not this runner's builder; it was left alone"
	case Present:
		if stamp == b.Stamp {
			if b.Status != "running" {
				argv, err := p.docker.Argv.StartByReference(p.names.Builder)
				if started := p.run(ctx, argv, err); !started.OK() {
					return "could not start " + p.names.Builder + ": " + started.Detail()
				}
			}
			return ""
		}
		if b.Status == "running" {
			users, known := p.Users(ctx)
			if !known || len(users) > 0 {
				pair := b.Stamp + ">" + stamp
				if pair == sh.deferred && pair == sh.capInPlace {
					return ""
				}
				r := p.Running(ctx)
				if pair != sh.deferred {
					sh.deferred = pair
					who := "docker cannot say which image build leases use it"
					if known {
						who = "image build leases use it [" + strings.Join(users, ", ") + "]"
					}
					p.log.Info(fmt.Sprintf("system-runner keeps its stale builder while %s: stamp %s, configured %s,"+
						" changed %s; it is replaced once no image build lease is on %s",
						who, b.Stamp, stamp, p.Changes(b.Stamp, dns, r), p.names.Network))
				}
				if p.RaiseInPlace(ctx, r) {
					sh.capInPlace = pair
				}
				return ""
			}
		}
		sh.deferred, sh.capInPlace = "", ""
		p.log.Info(fmt.Sprintf("system-runner replaces its builder: stamp %s, configured %s, changed %s",
			b.Stamp, stamp, p.Changes(b.Stamp, dns, p.Running(ctx))))
		argv, err := p.docker.Argv.Rm(p.names.Builder)
		if gone := p.run(ctx, argv, err); !gone.OK() && !runner.Absent(gone.Detail()) {
			return "could not replace " + p.names.Builder + ": " + gone.Detail()
		}
	case Absent:
	}
	// the belt for an image removed since: the pull is the leases' to start off the lane
	if !p.ImagePresent(ctx) {
		if why := p.PullImage(ctx); why != "" {
			return why
		}
	}
	run, err := p.RunArgv(stamp, dns)
	if err != nil {
		return "could not run the builder: " + err.Error()
	}
	if started := p.docker.Run(ctx, run); !started.OK() {
		return "could not run the builder: " + started.Detail()
	}
	if len(dns) > 0 {
		p.log.Info(fmt.Sprintf("system-runner starts its builder via the node tunnel, resolvers [%s]", strings.Join(dns, ", ")))
	}
	p.log.Info(fmt.Sprintf("system-runner's builder %s is up on %s", p.names.Builder, p.Image()))
	return ""
}

// shared is the state every plane of one base carries: Ensure's one-at-a-time
// slot and the stale pairs logged or raised in place.
type shared struct {
	flight     chan struct{}
	deferred   string
	capInPlace string
}

// Users is the running containers on the build network besides the builder;
// known false when docker does not answer (the builder is then in use).
func (p *Plane) Users(ctx context.Context) ([]string, bool) {
	argv, err := p.docker.Argv.PsFormatFirst(false, "{{.Names}}", []string{"network=" + p.names.Network})
	listed := p.run(ctx, argv, err)
	if !listed.OK() {
		p.log.Warn(fmt.Sprintf("system-runner cannot list the containers on %s: %s", p.names.Network, listed.Detail()))
		return nil, false
	}
	users := []string{}
	for _, line := range strings.Split(listed.Stdout, "\n") {
		if name := strings.TrimSpace(line); name != "" && name != p.names.Builder {
			users = append(users, name)
		}
	}
	return users, true
}

// RunningBuilder is the running builder's stamp inputs as one inspect reads
// them back. Memory 0 is none, -1 unreadable; MemorySwap nil when unreadable;
// Toml nil when absent; Detail set when docker did not answer.
type RunningBuilder struct {
	Image      string
	Memory     int64
	MemorySwap *int64
	DNS        []string
	Toml       *string
	Detail     string
}

// Running is the one inspect behind Changes and RaiseInPlace.
func (p *Plane) Running(ctx context.Context) RunningBuilder {
	argv, err := p.docker.Argv.ContainerInspect(p.names.Builder, `{{.Config.Image}}{{"\n"}}`+
		`{{.HostConfig.Memory}} {{.HostConfig.MemorySwap}}{{"\n"}}`+
		`{{range .HostConfig.Dns}}{{.}} {{end}}{{"\n"}}`+
		`{{range .Config.Env}}{{json .}}{{"\n"}}{{end}}`)
	inspected := p.run(ctx, argv, err)
	if !inspected.OK() {
		return RunningBuilder{Memory: -1, DNS: []string{}, Detail: inspected.Detail()}
	}
	lines := strings.Split(inspected.Stdout, "\n")
	r := RunningBuilder{DNS: []string{}}
	if len(lines) > 0 {
		r.Image = strings.TrimSpace(lines[0])
	}
	if len(lines) > 1 {
		limits := strings.Split(strings.TrimSpace(lines[1]), " ")
		if m, err := strconv.ParseInt(limits[0], 10, 64); err == nil {
			r.Memory = m
		} else {
			r.Memory = -1
		}
		if len(limits) > 1 {
			if s, err := strconv.ParseInt(limits[1], 10, 64); err == nil {
				r.MemorySwap = &s
			}
		}
	}
	if len(lines) > 2 {
		for _, server := range strings.Split(strings.TrimSpace(lines[2]), " ") {
			if server != "" {
				r.DNS = append(r.DNS, server)
			}
		}
	}
	for i := 3; i < len(lines); i++ {
		if env, ok := Unquote(strings.TrimSpace(lines[i])); ok && strings.HasPrefix(env, "BUILDKITD_TOML=") {
			t := env[len("BUILDKITD_TOML="):]
			r.Toml = &t
		}
	}
	return r
}

// Changes names which of the stamp's inputs differ between the running
// builder and the configured one, for the log. Never fails the caller.
func (p *Plane) Changes(runningStamp string, dns []string, r RunningBuilder) string {
	if r.Detail != "" {
		return "unknown: " + r.Detail
	}
	var changed []string
	if r.Image != p.Image() {
		changed = append(changed, "image "+r.Image+" -> "+p.Image())
	}
	memory := p.MemoryCapBytes()
	if r.Memory >= 0 && r.Memory != memory {
		changed = append(changed, fmt.Sprintf("memory %d -> %d", r.Memory, memory))
	}
	if !equalStrings(r.DNS, dns) {
		changed = append(changed, "resolvers ["+strings.Join(r.DNS, ", ")+"] -> ["+strings.Join(dns, ", ")+"]")
	}
	if r.Toml == nil || *r.Toml != p.toml {
		changed = append(changed, "toml")
	}
	if r.Toml != nil && r.Memory >= 0 && p.stamp(r.Image, *r.Toml, r.DNS, r.Memory) != runningStamp {
		if r.Memory == memory {
			changed = append(changed, "bootstrap, state volume or a memory cap raised in place")
		} else {
			changed = append(changed, "bootstrap or state volume")
		}
	}
	if len(changed) == 0 {
		return "nothing readable"
	}
	return strings.Join(changed, ", ")
}

// RaiseInPlace raises a kept stale builder's cap to the configured one in
// place (qits-2503), only ever up. True when the builder now runs at or above it.
func (p *Plane) RaiseInPlace(ctx context.Context, r RunningBuilder) bool {
	limit := p.MemoryCapBytes()
	if r.Detail != "" || r.Memory < 0 {
		return false
	}
	if r.Memory == 0 || r.Memory >= limit {
		return true
	}
	swap := MemorySwapFor(r.Memory, r.MemorySwap, limit)
	argv, err := p.docker.Argv.UpdateMemory(p.names.Builder, limit, swap)
	if updated := p.run(ctx, argv, err); !updated.OK() {
		p.log.Warn(fmt.Sprintf("system-runner could not raise its stale builder's memory cap in place %d -> %d: %s",
			r.Memory, limit, updated.Detail()))
		return false
	}
	before := "unknown"
	if r.MemorySwap != nil {
		before = strconv.FormatInt(*r.MemorySwap, 10)
	}
	p.log.Info(fmt.Sprintf("system-runner raised its stale builder's memory cap in place: %d -> %d (memory-swap %s ->"+
		" %d); the builder is still replaced once no image build lease is on %s", r.Memory, limit, before, swap, p.names.Network))
	return true
}

// MemorySwapFor is the --memory-swap that goes with a raised limit: docker's
// ratio kept. Java: BuildPlane.memorySwapFor.
func MemorySwapFor(memory int64, memorySwap *int64, limit int64) int64 {
	if memorySwap == nil || *memorySwap == 2*memory {
		return 2 * limit
	}
	if *memorySwap == -1 {
		return -1
	}
	return max(*memorySwap, limit)
}

// Unquote is a JSON string literal's value; ok false when json is not one.
func Unquote(json string) (string, bool) {
	if len(json) < 2 || json[0] != '"' || json[len(json)-1] != '"' {
		return "", false
	}
	r := []rune(json)
	var out strings.Builder
	for i := 1; i < len(r)-1; i++ {
		c := r[i]
		if c != '\\' {
			out.WriteRune(c)
			continue
		}
		i++
		if i >= len(r)-1 {
			return "", false
		}
		switch r[i] {
		case 'n':
			out.WriteByte('\n')
		case 't':
			out.WriteByte('\t')
		case 'r':
			out.WriteByte('\r')
		case 'b':
			out.WriteByte('\b')
		case 'f':
			out.WriteByte('\f')
		case 'u':
			if i+4 >= len(r)-1 {
				return "", false
			}
			v, err := strconv.ParseUint(string(r[i+1:i+5]), 16, 16)
			if err != nil {
				return "", false
			}
			out.WriteRune(rune(v))
			i += 4
		default:
			out.WriteRune(r[i])
		}
	}
	return out.String(), true
}

// ImagePresent is whether the builder image is on this node: one image inspect.
func (p *Plane) ImagePresent(ctx context.Context) bool {
	argv, err := p.docker.Argv.ImageInspectFormat(p.Image(), "{{.Id}}")
	return p.run(ctx, argv, err).OK()
}

// PullImage pulls the builder image under the pull deadline: "" or why not.
func (p *Plane) PullImage(ctx context.Context) string {
	argv, err := p.docker.Argv.Pull(p.Image())
	var pulled runner.DockerResult
	if err != nil {
		pulled = runner.DockerResult{ExitCode: -1, Stderr: err.Error()}
	} else {
		pulled = p.docker.RunWithin(ctx, argv, p.docker.PullDeadline)
	}
	if !pulled.OK() {
		return "could not pull the builder image " + p.Image() + ": " + pulled.Detail()
	}
	return ""
}

// RunArgv is the one privileged docker run, a fixed shape: one --dns per
// resolver right after --network, under --memory, no --memory-swap.
func (p *Plane) RunArgv(stamp string, dns []string) ([]string, error) {
	run := docker.HostRunDetachedSpec(p.names.Builder, p.Image()).Network(p.names.Network)
	for _, server := range dns {
		run.DNS(server)
	}
	return p.docker.Argv.HostRun(run.Label(StampLabel(), stamp).
		Privileged().
		Restart("unless-stopped").
		Memory(strconv.FormatInt(p.MemoryCapBytes(), 10)).
		Volume(p.names.StateVolume+":/var/lib/buildkit").
		Env("BUILDKITD_TOML", p.toml).
		Entrypoint("/bin/sh").
		Args("-c", Bootstrap).
		Build())
}

// Connect joins a lease container to the build network; "already exists" is joined.
func (p *Plane) Connect(ctx context.Context, container string) string {
	argv, err := p.docker.Argv.NetworkConnect(p.names.Network, container)
	joined := p.run(ctx, argv, err)
	if !joined.OK() && !strings.Contains(joined.Detail(), "already exists") {
		return "could not connect " + container + " to " + p.names.Network + ": " + joined.Detail()
	}
	return ""
}

// Builder is the builder's presence, stamp and state: read-only, one inspect,
// never under Ensure's slot.
func (p *Plane) Builder(ctx context.Context) BuilderSeen {
	argv, err := p.docker.Argv.InspectTypeContainerFormat(p.names.Builder,
		`{{index .Config.Labels "`+StampLabel()+`"}}|{{.State.Status}}`)
	inspected := p.run(ctx, argv, err)
	if !inspected.OK() {
		if Gone(inspected) {
			return BuilderSeen{Presence: Absent}
		}
		return BuilderSeen{Presence: Unknown, Detail: inspected.Detail()}
	}
	line := strings.TrimSpace(inspected.Stdout)
	if line == "" {
		return BuilderSeen{Presence: Absent}
	}
	stamp, status, _ := strings.Cut(line, "|")
	if stamp == "" || stamp == "<no value>" {
		return BuilderSeen{Presence: Foreign, Status: status}
	}
	return BuilderSeen{Presence: Present, Stamp: stamp, Status: status}
}

// InspectDeadline is min(10 s, the docker deadline) (qits-4383): the report waits for it.
func (p *Plane) InspectDeadline() time.Duration {
	if p.docker.Deadline > 0 && p.docker.Deadline < 10*time.Second {
		return p.docker.Deadline
	}
	return 10 * time.Second
}

// BuilderID is the builder's full id when it is this runner's (qits-3739);
// "" otherwise. Under InspectDeadline (cb3d718).
func (p *Plane) BuilderID(ctx context.Context) string {
	argv, err := p.docker.Argv.InspectTypeContainerFormat(p.names.Builder,
		`{{index .Config.Labels "`+StampLabel()+`"}}|{{.Id}}`)
	if err != nil {
		return ""
	}
	inspected := p.docker.RunWithin(ctx, argv, p.InspectDeadline())
	if !inspected.OK() {
		return ""
	}
	stamp, id, ok := strings.Cut(strings.TrimSpace(inspected.Stdout), "|")
	if !ok || stamp == "" || stamp == "<no value>" || !fullID.MatchString(id) {
		return ""
	}
	return id
}

// Network is the build network's presence and driver: one network inspect.
func (p *Plane) Network(ctx context.Context) NetworkSeen {
	inspected := p.docker.Run(ctx, p.docker.Argv.SwarmNetworkInspect(p.names.Network, "{{.Driver}}"))
	if !inspected.OK() {
		if Gone(inspected) {
			return NetworkSeen{Presence: Absent}
		}
		return NetworkSeen{Presence: Unknown, Detail: inspected.Detail()}
	}
	return NetworkSeen{Presence: Present, Driver: strings.TrimSpace(inspected.Stdout)}
}

// Gone is whether a failed read-only look said "no such object", never a
// timeout. Java: BuildPlane.absent.
func Gone(r runner.DockerResult) bool {
	d := strings.ToLower(r.Detail())
	return !r.TimedOut && (strings.Contains(d, "no such object") || strings.Contains(d, "no such container") ||
		strings.Contains(d, "no such network") || strings.Contains(d, "not found"))
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

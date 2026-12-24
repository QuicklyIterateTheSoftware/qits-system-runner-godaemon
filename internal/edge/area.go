package edge

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Area is the ported edge: PlatformDns, NodeTunnel, NodeTunnelFile,
// NodeTunnelUpdate, NodeResolvers, SteadyResolvers and UdpConntrackSweep
// behind the Edge interface. Beyond it, it serves:
//
//   - LeaveNetwork (dispatch.NetworkLeaver, qits-4390);
//   - ApplyNetworking, the leases area's Networking port: PlatformDns.apply
//     then NodeTunnel.apply at a lease's create (on its lease lane);
//   - BuilderResolvers, the build plane's resolvers (SteadyResolvers over
//     NodeTunnel.resolvers, qits-2260).
//
// NodesAgent beside them follows nodes-agent (qits-5018).
//
// The update rounds, the conntrack sweep and the resolver choice run
// on the area's own goroutines; no method that a node lane calls waits on
// docker or the probe, except ApplyNetworking (a lease's own create, as in
// Java), SuccessorNetworking (the self-update's goroutine), BuilderResolvers
// (the build plane's lane) and LeaveNetwork (the decommission's end).
type Area struct {
	env      runner.Env
	log      *slog.Logger
	platform *PlatformDNS
	tunnel   *NodeTunnel
	steady   *SteadyResolvers
	node     *NodeResolvers
	update   *TunnelUpdate
	agent    *NodesAgent
	sweep    *ConntrackSweep
	checks   []runner.HealthCheck

	ctx        context.Context
	cancel     context.CancelFunc
	refreshing atomic.Bool
	refreshes  sync.WaitGroup
}

// Options are the area's seams; every zero field has its production value.
type Options struct {
	// ResolvConf is the runner's own resolv.conf: /etc/resolv.conf.
	ResolvConf string
	// Probe asks the tunnel's DNS: UDPAnswers.
	Probe Probe
	// Fetch is the download from network-access: HTTPFetch.
	Fetch func(accept string) Fetch
	// OwnImage is the image this runner's container runs, "" while it cannot be told.
	OwnImage func(ctx context.Context) string
	// TunnelHost replaces the helpers on the node (tests).
	TunnelHost interface {
		TunnelHost
		FileHost
	}
	// AgentHost replaces the helpers for nodes-agent, and AgentService its control service (tests).
	AgentHost    AgentHost
	AgentService AgentService
	// Conntrack are the sweep's seams.
	Conntrack ConntrackOptions
}

var _ Edge = (*Area)(nil)

// New is the edge area over env.
func New(env runner.Env, o Options) *Area {
	log := env.Logger(area)
	if o.ResolvConf == "" {
		o.ResolvConf = ResolvConf
	}
	if o.Fetch == nil {
		o.Fetch = HTTPFetch
	}
	if o.OwnImage == nil {
		own := &ownImage{docker: env.Docker, self: selfContainer, log: log}
		o.OwnImage = own.get
	}
	s := env.Settings
	probeHost := HostOf(s.URL)
	a := &Area{env: env, log: log}
	a.ctx, a.cancel = context.WithCancel(context.Background())
	a.platform = NewPlatformDNS(env.Docker, o.ResolvConf, log)
	a.tunnel = NewNodeTunnel(o.Probe, probeHost, o.ResolvConf, log)
	a.steady = NewSteadyResolvers(a.tunnel.Resolvers, env.Clock, SteadyHold, log)
	a.node = NewNodeResolvers(a.platform.Choice, a.steady.Get, env.Clock, log)
	var host nodeHost = o.TunnelHost
	if host == nil {
		host = &dockerTunnelHost{docker: env.Docker, runnerID: s.RunnerID, image: o.OwnImage, log: log}
	}
	bearer := func(ctx context.Context) (string, error) {
		if env.Session == nil {
			return "", runner.ErrNotConnected
		}
		return env.Session.Bearer(ctx)
	}
	turn := &hostTurn{}
	host = tunnelTurn{nodeHost: host, turn: turn, now: env.Clock}
	if o.AgentHost == nil {
		o.AgentHost = &dockerAgentHost{docker: env.Docker, runnerID: s.RunnerID, image: o.OwnImage, log: log}
	}
	if base := NodesURL(s.URL); o.AgentService == nil && base != "" {
		o.AgentService = NewHTTPAgentService(base, bearer)
	}
	// Not sure counts as the platform host, which is updated last.
	platformHost := func(ctx context.Context) bool { return a.platform.lookupSafely(ctx).Overlay }
	a.agent = NewNodesAgent(s.RunnerID, "linux-"+runtime.GOARCH, s.StateDir, o.AgentHost, o.AgentService, platformHost, turn, env.Clock, nil, log)
	networkAccess := NetworkAccessURL(s.URL)
	a.update = NewTunnelUpdate(networkAccess, s.StateDir, host, o.Fetch("application/octet-stream"), bearer, log).
		WithFile(NewTunnelFile(networkAccess, s.RunnerID, s.StateDir, host, o.Fetch("application/json"), bearer,
			o.Probe, probeHost, nil, log))
	a.sweep = NewConntrackSweep(env.Docker, o.OwnImage, s.RunnerID, o.Conntrack, log)
	a.checks = []runner.HealthCheck{NetworkCheck(env.Docker, s.RunnerID), ResolversCheck(o.ResolvConf)}
	return a
}

// Start runs the tunnel update and the conntrack sweep after an Ack; once per
// process, later calls change nothing.
func (a *Area) Start(context.Context) {
	a.update.Start()
	a.agent.Start()
	a.sweep.Start()
	a.refresh()
}

// Stop ends the area's goroutines; a tunnel round under way finishes, and so does an
// installation of nodes-agent.
func (a *Area) Stop() {
	a.agent.Close()
	a.update.Close()
	a.sweep.Close()
	a.cancel()
}

// LeaveNetwork takes the node off the private network when the target is
// deleted (qits-4390): the dispatcher calls it last on decommission. The
// decommission may have ended ctx already; the leave is bounded by LeaveWait
// and docker's deadlines instead, and returns within about a minute plus them.
func (a *Area) LeaveNetwork(ctx context.Context) {
	a.agent.Close() // a round of the tunnel may wait for its turn; nodes-agent itself stays on the node
	a.update.Leave(context.WithoutCancel(ctx))
}

// SuccessorNetworking is how a successor runner container is networked
// (qits-2775): on the platform host qits-private with qits-dns's list; the
// overlay without a list, none (an ERROR); otherwise the node tunnel's
// resolvers and no network.
func (a *Area) SuccessorNetworking(ctx context.Context) runner.SuccessorNetworking {
	platform := a.platform.SuccessorResolvers(ctx)
	if platform.Found() {
		a.log.Info(fmt.Sprintf("system-runner starts its successor on %s, resolvers %s", PrivateNetwork, javaList(platform.DNS())))
		return runner.SuccessorNetworking{DNS: platform.DNS(), Networks: []string{PrivateNetwork}}
	}
	if platform.Overlay {
		return runner.SuccessorNetworking{None: true}
	}
	dns := a.tunnel.Resolvers()
	if len(dns) == 0 {
		return runner.SuccessorNetworking{None: true}
	}
	a.log.Info("system-runner starts its successor via the node tunnel, resolvers " + javaList(dns))
	return runner.SuccessorNetworking{DNS: dns}
}

// Resolvers is the node's resolver choice: the list a lease container created
// now gets (qits-dns's on the platform host, else the node tunnel's held by
// SteadyResolvers), empty for docker's default; its first address is what a
// lease's resolvers are stale against. It never waits: it answers the last
// choice and, once that is CacheFor old, asks the node again on its own goroutine.
func (a *Area) Resolvers(context.Context) []string {
	a.refresh()
	return a.node.Last()
}

func (a *Area) refresh() {
	if a.ctx.Err() != nil || !a.node.Due() || !a.refreshing.CompareAndSwap(false, true) {
		return
	}
	a.refreshes.Add(1)
	go func() {
		defer a.refreshes.Done()
		defer a.refreshing.Store(false)
		a.node.Choice(a.ctx)
	}()
}

// ApplyNetworking is a lease container's networking at its create:
// PlatformDns, then the node tunnel. refusal non-empty: the lease cannot be
// made now. It asks docker and the probe, on the lease's own lane.
func (a *Area) ApplyNetworking(ctx context.Context, spec docker.ContainerSpec, name string) (docker.ContainerSpec, string) {
	platform, refusal := a.platform.Apply(ctx, spec, name)
	if refusal != "" {
		return spec, refusal
	}
	return a.tunnel.Apply(platform, name), ""
}

// BuilderResolvers is the resolvers the builder is started with now
// (SteadyResolvers over the node tunnel's, qits-2260). It may wait out the
// probe's second.
func (a *Area) BuilderResolvers(context.Context) []string { return a.steady.Get() }

// Checks is "network", "resolvers".
func (a *Area) Checks() []runner.HealthCheck { return a.checks }

// --- the runner's own image ---------------------------------------------------------------------

var (
	mountedID = regexp.MustCompile(`/containers/([0-9a-f]{64})/(?:hostname|hosts|resolv\.conf)\s`)
	shortID   = regexp.MustCompile(`^[0-9a-f]{12,64}$`)
)

// selfContainer is this process's container id from /proc/self/mountinfo,
// then HOSTNAME when it looks like an id; "" outside a container. Java: SelfContainer.detect.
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

// ownImage is the image this process's container runs, read once docker
// answered and kept. Java: NodeTunnelUpdate.dockerHost's image().
type ownImage struct {
	docker *runner.Docker
	self   func() string
	log    *slog.Logger
	mu     sync.Mutex
	image  string
}

func (o *ownImage) get(ctx context.Context) string {
	o.mu.Lock()
	known := o.image
	o.mu.Unlock()
	if known != "" {
		return known
	}
	self := o.self()
	if self == "" {
		o.log.Debug("system-runner is not in a container; it does not follow qits-node-tunnel")
		return ""
	}
	argv, err := o.docker.Argv.InspectTypeContainerFormat(self, "{{.Config.Image}}")
	if err != nil {
		return ""
	}
	r := o.docker.Run(ctx, argv)
	image := strings.TrimSpace(r.Stdout)
	if !r.OK() || image == "" {
		o.log.Warn("system-runner could not read its own image: " + r.Detail())
		return ""
	}
	o.mu.Lock()
	o.image = image
	o.mu.Unlock()
	return image
}

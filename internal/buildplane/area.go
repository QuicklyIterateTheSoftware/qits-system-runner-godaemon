package buildplane

import (
	"context"
	"sync"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/pulls"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

const area = "buildplane"

// ImageCache is what the plane takes of the node mirror (qits-3005): the build
// network's gateway its image part binds for m, "" while none (images off,
// refused, or the gateway not read yet). nodemirror.Area implements it.
type ImageCache interface {
	ImageCacheGateway(m *protocol.NodeMirror) string
}

// BuilderResolvers is the edge's resolvers for the builder (SteadyResolvers
// over the node tunnel's, qits-2260). edge.Area implements it.
type BuilderResolvers interface {
	BuilderResolvers(ctx context.Context) []string
}

// Area is the ported build plane: the BuildPlane interface, the leases
// area's BuildPlane port (LeaseNetwork, BuilderImage, BuilderImagePresent,
// PullBuilderImage, EnsureBuilder, ConnectBuilder, RegistryToml), and the
// node mirror's view of it (BuildNetwork, EnsureNetwork, Recache).
//
// OnAck and Recache only compute the plane (no docker call), so the
// node/buildplane lane never waits. The builder comes up from an image build
// lease's create (EnsureBuilder, on that lease's lane), never from here; the
// checks read without Ensure's slot.
type Area struct {
	env    runner.Env
	base   *Plane
	keeper *Keeper

	mu        sync.Mutex
	plane     *Plane
	ack       protocol.Ack
	planSlots int
	cache     ImageCache
}

var _ BuildPlane = (*Area)(nil)

// New is the plane of env's target under env.Runner.Buildkit; resolvers may be
// nil (no --dns: the edge's BuilderResolvers in production, see ResolversOf).
func New(env runner.Env, resolvers func(ctx context.Context) []string) (*Area, error) {
	base, err := NewPlane(env.Settings.RunnerID, env.Docker, env.Logger(area), env.Runner.Buildkit,
		env.Settings.Slots, resolvers)
	if err != nil {
		return nil, err
	}
	a := &Area{env: env, base: base, plane: base}
	a.keeper = NewKeeper(env.Docker, a.Plane, env.Settings.StateDir, pulls.DiskUnder(env.Settings.StateDir),
		env.Runner.PullReserve.Bytes, env.Clock, env.Logger(area))
	return a, nil
}

// ResolversOf is v's BuilderResolvers when it has them, else nil.
func ResolversOf(v any) func(ctx context.Context) []string {
	if r, ok := v.(BuilderResolvers); ok && r != nil {
		return r.BuilderResolvers
	}
	return nil
}

// UseImageCache names the node mirror whose image cache the builder pulls
// through first (qits-3005), and replans with it.
func (a *Area) UseImageCache(c ImageCache) {
	a.mu.Lock()
	a.cache = c
	a.mu.Unlock()
	a.Recache()
}

// OnAck replans from the environment's plane: the Ack's registry mirrors, its
// slot total (a positive one; the last positive one is kept), its builder
// memory, then the node cache. Java: SystemRunnerDomain.replan.
func (a *Area) OnAck(_ context.Context, ack protocol.Ack) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ack = ack
	if ack.Slots > 0 {
		a.planSlots = ack.Slots
	}
	a.plane = a.base.WithRegistryMirrors(ack.RegistryMirrors).WithSlots(a.planSlots).
		WithReleaseMemory(ack.BuilderMemory).WithNodeCache(a.cacheLocked(ack.NodeMirror))
}

// Recache is the current plane with the node cache the mirror names now,
// after each mirror convergence; the same plane when it did not change.
func (a *Area) Recache() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.plane = a.plane.WithNodeCache(a.cacheLocked(a.ack.NodeMirror))
}

func (a *Area) cacheLocked(m *protocol.NodeMirror) *NodeCache {
	if a.cache == nil || m == nil || !m.Images {
		return nil
	}
	gw := a.cache.ImageCacheGateway(m)
	if gw == "" {
		return nil
	}
	return NodeCacheOf(gw, m.RegistryURL, m.ImageMirrorURL)
}

// Plane is the build plane now.
func (a *Area) Plane() *Plane {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.plane
}

// Checks is "buildkit".
func (a *Area) Checks() []runner.HealthCheck {
	return []runner.HealthCheck{runner.HealthCheckFunc{CheckName: "buildkit", Fn: func(ctx context.Context) runner.CheckResult {
		return Buildkit(ctx, a.Plane())
	}}}
}

// Teardown is the builder, its network and its state volume, in that order.
func (a *Area) Teardown() []runner.TeardownItem { return a.base.Names().Teardown() }

// Stop ends nothing: the area has no goroutine.
func (a *Area) Stop() {}

// --- the leases area's BuildPlane port --------------------------------------------------------

// LeaseNetwork is the build network and the builder's address.
func (a *Area) LeaseNetwork() (network, address string) {
	n := a.base.Names()
	return n.Network, n.Address()
}

// BuilderImage is the builder's image.
func (a *Area) BuilderImage() string { return a.Plane().Image() }

// BuilderImagePresent is whether the builder's image is on the node.
func (a *Area) BuilderImagePresent(ctx context.Context) bool { return a.Plane().ImagePresent(ctx) }

// PullBuilderImage pulls it under the pull deadline; "" or docker's words.
func (a *Area) PullBuilderImage(ctx context.Context) string { return a.Plane().PullImage(ctx) }

// EnsureBuilder brings the builder up under the current plane; "" or why not.
func (a *Area) EnsureBuilder(ctx context.Context) string { return a.Plane().Ensure(ctx) }

// ConnectBuilder joins a lease container to the build network.
func (a *Area) ConnectBuilder(ctx context.Context, container string) string {
	return a.Plane().Connect(ctx, container)
}

// SharedBuilds is the image builds of release requests on the builder (qits-5447).
func (a *Area) SharedBuilds() *Keeper { return a.keeper }

// RegistryToml is the builder's registry tables now (qits-3959).
func (a *Area) RegistryToml() string { return a.Plane().RegistryToml() }

// --- the node mirror's and the facts' view --------------------------------------------------

// BuildNetwork is the build network's name, whose gateway the mirror's image part binds.
func (a *Area) BuildNetwork() string { return a.base.Names().Network }

// EnsureNetwork makes the build network when absent; "" or why not.
func (a *Area) EnsureNetwork(ctx context.Context) string { return a.base.EnsureNetwork(ctx) }

// Budget is the current builder's memory and gate width (qits-3957), what the
// node reports as builderMemoryBytes and builderConcurrentBuilds.
func (a *Area) Budget() Budget {
	p := a.Plane()
	return Budget{MemoryBytes: p.MemoryCapBytes(), Width: p.ConcurrentBuilds()}
}

// BuilderID is the builder's full container id when it is this runner's, ""
// otherwise (qits-3739), under min(10 s, docker deadline).
func (a *Area) BuilderID(ctx context.Context) string { return a.Plane().BuilderID(ctx) }

package buildplane_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/buildplane"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// Java: BuildPlaneTest (all but the settings parsing, which internal/settings
// tests, and the network and resolvers checks, which are internal/edge's).

const (
	target  = "r1"
	builder = "qits-system-runner-buildkitd-r1"
	network = "qits-system-runner-build-r1"
	state   = "qits-system-runner-buildkitd-state-r1"
	gib     = int64(1024 * 1024 * 1024)
)

var tunnel = []string{"100.96.0.1", "192.168.188.1"}

// recorder is a slog handler that keeps every message, at any level.
type recorder struct {
	mu    *sync.Mutex
	lines *[]string
}

func (r recorder) Enabled(context.Context, slog.Level) bool { return true }
func (r recorder) Handle(_ context.Context, rec slog.Record) error {
	r.mu.Lock()
	*r.lines = append(*r.lines, rec.Message)
	r.mu.Unlock()
	return nil
}
func (r recorder) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r recorder) WithGroup(string) slog.Handler      { return r }

func (r recorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), *r.lines...)
}

func (r recorder) containing(s string) []string {
	var out []string
	for _, l := range r.all() {
		if strings.Contains(l, s) {
			out = append(out, l)
		}
	}
	return out
}

type fixture struct {
	t      *testing.T
	ctx    context.Context
	docker *fakedocker.Fake
	log    recorder
	plane  *buildplane.Plane
}

func newFixture(t *testing.T) *fixture {
	f := &fixture{t: t, ctx: context.Background(), docker: fakedocker.New(),
		log: recorder{mu: &sync.Mutex{}, lines: &[]string{}}}
	f.plane = f.planeOf(settings.Buildkit{Image: settings.DefaultBuildkitImage}, 1, nil)
	return f
}

func (f *fixture) planeOf(s settings.Buildkit, slots int, resolvers func(context.Context) []string) *buildplane.Plane {
	f.t.Helper()
	p, err := buildplane.NewPlane(target, f.docker.Docker(10*time.Second), slog.New(f.log), s, slots, resolvers)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f *fixture) planeWith(resolvers func(context.Context) []string) *buildplane.Plane {
	return f.planeOf(settings.Buildkit{Image: settings.DefaultBuildkitImage}, 1, resolvers)
}

func (f *fixture) base(http, envMirrors []string) *buildplane.Plane {
	return f.planeOf(settings.Buildkit{Image: "moby/buildkit:v0.33.0", MaxParallelism: 1,
		HTTPRegistries: http, RegistryMirrors: envMirrors}, 1, nil)
}

func answers(list []string) func(context.Context) []string {
	return func(context.Context) []string { return list }
}

func (f *fixture) has(call ...string) bool {
	for _, c := range f.docker.Calls() {
		if slices.Equal(fakedocker.WithoutConfig(c), call) {
			return true
		}
	}
	return false
}

func (f *fixture) builderRun() []string {
	f.t.Helper()
	for _, c := range f.docker.CallsOf("run") {
		if slices.Contains(c, builder) {
			return c
		}
	}
	f.t.Fatalf("no run of the builder: %v", f.docker.Calls())
	return nil
}

func (f *fixture) noBuilderRun() bool {
	for _, c := range f.docker.CallsOf("run") {
		if slices.Contains(c, builder) {
			return false
		}
	}
	return true
}

func (f *fixture) ensureOK(p *buildplane.Plane) {
	f.t.Helper()
	if why := p.Ensure(f.ctx); why != "" {
		f.t.Fatalf("ensure refused: %s; calls %v", why, f.docker.Calls())
	}
}

func (f *fixture) noBuilderYet() {
	f.docker.AnswerFor("network-inspect", network, 0, "bridge\n", "")
	f.docker.AnswerFor("inspect", builder, 1, "", "Error: No such object: "+builder)
}

func sha(material string) string {
	sum := sha256.Sum256([]byte(material))
	return hex.EncodeToString(sum[:])[:16]
}

func stampBeforeTheCapMaterial(p *buildplane.Plane) string {
	return p.Image() + "\n" + p.Toml() + "\n" + buildplane.Bootstrap + "\n" + state
}

// stampWithoutResolvers is the stamp restated: image, toml, bootstrap, state
// volume and the default memory cap (qits-2503), no resolver line.
func stampWithoutResolvers(p *buildplane.Plane) string {
	return sha(stampBeforeTheCapMaterial(p) + "\nmemory=8589934592")
}

// stampBeforeTheCap is the stamp from before qits-2503.
func stampBeforeTheCap(p *buildplane.Plane) string { return sha(stampBeforeTheCapMaterial(p)) }

func intp(v int) *int { return &v }

func strp(s string) *string { return &s }

func valueAfter(t *testing.T, argv []string, flag string) string {
	t.Helper()
	i := slices.Index(argv, flag)
	if i < 0 || i+1 >= len(argv) {
		t.Fatalf("no %s in %v", flag, argv)
	}
	return argv[i+1]
}

func (f *fixture) runArgv(p *buildplane.Plane) []string {
	f.t.Helper()
	argv, err := p.RunArgv(p.ConfiguredStamp(f.ctx), p.Resolvers(f.ctx))
	if err != nil {
		f.t.Fatal(err)
	}
	return argv
}

// --- ensure ----------------------------------------------------------------------------------

func TestTheFirstEnsureCreatesTheNetworkTheStateVolumeAndTheBuilder(t *testing.T) {
	f := newFixture(t)
	f.docker.AnswerFor("network-inspect", network, 1, "", "Error: No such network: "+network)
	f.docker.AnswerFor("inspect", builder, 1, "", "Error: No such object: "+builder)
	f.docker.AnswerFor("image-inspect", "moby/buildkit:v0.33.0", 1, "", "Error: No such image")

	f.ensureOK(f.plane)

	if !f.has("network", "create", "--driver", "bridge", "--label", "qits.system.runner=r1", network) {
		t.Errorf("no network create: %v", f.docker.Calls())
	}
	if got := f.docker.Volumes()[state]; !reflect.DeepEqual(map[string]string{"qits.system.runner.buildkitd": "state"}, got) {
		t.Errorf("state volume labels: %v", got)
	}
	if !f.has("pull", "moby/buildkit:v0.33.0") {
		t.Errorf("no pull: %v", f.docker.Calls())
	}
	if !slices.Contains(f.builderRun(), "--privileged") {
		t.Errorf("not privileged: %v", f.builderRun())
	}
	want := map[string]string{"qits.system.runner.buildkitd": f.plane.ConfiguredStamp(f.ctx)}
	if got := f.docker.Containers()[builder]; !reflect.DeepEqual(want, got) {
		t.Errorf("builder labels: want %v, got %v", want, got)
	}
	for _, c := range f.docker.Calls() {
		for _, e := range c {
			if strings.HasPrefix(e, "qits-buildkitd") {
				t.Errorf("never the platform builder: %v", c)
			}
		}
	}
}

// qits-2270: the builder's only network is the build network; no join follows its run.
func TestTheBuilderRunsOnTheBuildNetworkAloneAndIsNeverJoinedAfterItsRun(t *testing.T) {
	f := newFixture(t)
	p := f.planeWith(answers([]string{"100.96.0.1", "10.255.255.254"}))
	f.docker.AnswerFor("network-inspect", network, 1, "", "Error: No such network: "+network)
	f.docker.AnswerFor("inspect", builder, 1, "", "Error: No such object: "+builder)

	f.ensureOK(p)

	run := f.builderRun()
	count := 0
	for _, e := range run {
		if e == "--network" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("want one --network: %v", run)
	}
	if got := valueAfter(t, run, "--network"); got != network {
		t.Errorf("network %s", got)
	}
	if !slices.Contains(run, "100.96.0.1") {
		t.Errorf("no resolver: %v", run)
	}
	for _, c := range f.docker.CallsOf("network") {
		if slices.Contains(c, "connect") {
			t.Errorf("a join after the run: %v", c)
		}
	}
}

func TestARunningBuilderOfTheConfiguredStampIsLeftAlone(t *testing.T) {
	f := newFixture(t)
	f.docker.AnswerFor("network-inspect", network, 0, "bridge\n", "")
	f.docker.AnswerFor("inspect", builder, 0, f.plane.ConfiguredStamp(f.ctx)+"|running\n", "")

	f.ensureOK(f.plane)

	if len(f.docker.CallsOf("run")) != 0 || len(f.docker.CallsOf("rm")) != 0 {
		t.Errorf("touched: %v", f.docker.Calls())
	}
	for _, c := range f.docker.CallsOf("network") {
		if slices.Contains(c, "create") {
			t.Errorf("network created: %v", c)
		}
	}
}

func TestABuilderOfAnotherStampIsReplacedAndItsVolumeKept(t *testing.T) {
	f := newFixture(t)
	f.docker.AnswerFor("network-inspect", network, 0, "bridge\n", "")
	f.docker.AnswerFor("inspect", builder, 0, "0123456789abcdef|running\n", "")
	f.docker.Volume(state, map[string]string{"qits.system.runner.buildkitd": "state"})

	f.ensureOK(f.plane)

	if !f.has("rm", "-f", builder) {
		t.Errorf("not removed: %v", f.docker.Calls())
	}
	f.builderRun()
	if _, ok := f.docker.Volumes()[state]; !ok {
		t.Error("the state volume went")
	}
}

func TestAForeignContainerUnderTheBuildersNameIsRefusedAndNotTouched(t *testing.T) {
	f := newFixture(t)
	f.docker.AnswerFor("network-inspect", network, 0, "bridge\n", "")
	f.docker.AnswerFor("inspect", builder, 0, "<no value>|running\n", "")

	refused := f.plane.Ensure(f.ctx)

	if !strings.Contains(refused, "is not this runner's builder") {
		t.Errorf("refusal: %q", refused)
	}
	if len(f.docker.CallsOf("rm")) != 0 || len(f.docker.CallsOf("run")) != 0 {
		t.Errorf("touched: %v", f.docker.Calls())
	}
}

func TestTheBuildersIdIsReadOnlyWhenItIsThisRunners(t *testing.T) {
	f := newFixture(t)
	id := "9b1d2c3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b1c"
	f.docker.AnswerFor("inspect", builder, 0, "stamp-1|"+id+"\n", "")
	if got := f.plane.BuilderID(f.ctx); got != id {
		t.Errorf("want %s, got %q", id, got)
	}
	f.docker.AnswerFor("inspect", builder, 0, "<no value>|"+id+"\n", "")
	if got := f.plane.BuilderID(f.ctx); got != "" {
		t.Errorf("somebody else's container: %q", got)
	}
	f.docker.AnswerFor("inspect", builder, 1, "", "Error: No such object: "+builder)
	if got := f.plane.BuilderID(f.ctx); got != "" {
		t.Errorf("absent: %q", got)
	}
}

func TestALeaseIsJoinedToTheBuildNetworkAndAlreadyJoinedCountsAsJoined(t *testing.T) {
	f := newFixture(t)
	lease := "qits-system-runner-lease-l1-r1"
	if why := f.plane.Connect(f.ctx, lease); why != "" {
		t.Fatal(why)
	}
	if !f.has("network", "connect", network, lease) {
		t.Errorf("no connect: %v", f.docker.Calls())
	}
	f.docker.Answer("network-connect", 1, "", "Error: endpoint with name x already exists in network")
	if why := f.plane.Connect(f.ctx, lease); why != "" {
		t.Errorf("already joined: %s", why)
	}
	f.docker.Answer("network-connect", 1, "", "Error: No such container: x")
	if why := f.plane.Connect(f.ctx, lease); why == "" {
		t.Error("a failed connect passed")
	}
}

// --- the node tunnel's resolvers (qits-2090) -----------------------------------------------------

func TestTheTunnelsResolversAreOneDnsEachRightAfterTheNetworkAndMoveTheStamp(t *testing.T) {
	f := newFixture(t)
	var asked atomic.Int32
	p := f.planeWith(func(context.Context) []string {
		asked.Add(1)
		return tunnel
	})
	f.noBuilderYet()

	f.ensureOK(p)

	if asked.Load() != 1 {
		t.Errorf("decided once per ensure, for the stamp and the run alike: asked %d", asked.Load())
	}
	stamp := p.StampWith(tunnel)
	plain, err := p.RunArgv(stamp, nil)
	if err != nil {
		t.Fatal(err)
	}
	at := slices.Index(plain, "--network")
	expected := slices.Concat(plain[:at+2], []string{"--dns", "100.96.0.1", "--dns", "192.168.188.1"}, plain[at+2:])
	withDNS, err := p.RunArgv(stamp, tunnel)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(expected, withDNS) {
		t.Errorf("want %q\n got %q", expected, withDNS)
	}
	run := f.builderRun()
	at = slices.Index(run, "--network")
	want := []string{"--network", network, "--dns", "100.96.0.1", "--dns", "192.168.188.1", "--label"}
	if !reflect.DeepEqual(want, run[at:at+7]) {
		t.Errorf("run %v", run)
	}
	if got := f.docker.Containers()[builder]; !reflect.DeepEqual(map[string]string{"qits.system.runner.buildkitd": stamp}, got) {
		t.Errorf("labels %v", got)
	}
	if p.StampWith(nil) == stamp {
		t.Error("the resolvers move the stamp")
	}
	if stampWithoutResolvers(p) == stamp {
		t.Error("the restated stamp without resolvers equals it")
	}
	if p.StampWith([]string{"100.96.0.1", "1.1.1.1"}) == stamp {
		t.Error("another upstream is another stamp")
	}
}

func TestNoResolversAddNothingToTheArgvOrTheStamp(t *testing.T) {
	f := newFixture(t)
	p := f.planeWith(answers([]string{}))
	f.noBuilderYet()

	f.ensureOK(p)

	stamp := p.StampWith([]string{})
	if stamp != stampWithoutResolvers(p) {
		t.Errorf("stamp %s, restated %s", stamp, stampWithoutResolvers(p))
	}
	if stamp == stampBeforeTheCap(p) {
		t.Error("qits-2503 moved every stamp once")
	}
	if stamp != p.ConfiguredStamp(f.ctx) {
		t.Error("configured stamp differs")
	}
	if stamp != f.plane.ConfiguredStamp(f.ctx) {
		t.Error("the plane without a seam is the same builder")
	}
	a, _ := p.RunArgv(stamp, nil)
	b, _ := p.RunArgv(stamp, []string{})
	if !reflect.DeepEqual(a, b) {
		t.Errorf("%v != %v", a, b)
	}
	run := f.builderRun()
	if slices.Contains(run, "--dns") {
		t.Errorf("a --dns: %v", run)
	}
	at := slices.Index(run, "--network")
	if !reflect.DeepEqual([]string{"--network", network, "--label"}, run[at:at+3]) {
		t.Errorf("run %v", run)
	}
	if got := f.docker.Containers()[builder]; !reflect.DeepEqual(map[string]string{"qits.system.runner.buildkitd": stamp}, got) {
		t.Errorf("labels %v", got)
	}
}

func TestAThrowingOrNullSeamIsNoResolvers(t *testing.T) {
	f := newFixture(t)
	throwing := f.planeWith(func(context.Context) []string { panic("boom") })
	if got := throwing.Resolvers(f.ctx); got == nil || len(got) != 0 {
		t.Errorf("resolvers %v", got)
	}
	if throwing.ConfiguredStamp(f.ctx) != stampWithoutResolvers(throwing) {
		t.Error("a panicking seam moved the stamp")
	}
	if got := f.planeWith(answers(nil)).Resolvers(f.ctx); got == nil || len(got) != 0 {
		t.Errorf("nil seam: %v", got)
	}
}

func TestTheTunnelArrivingReplacesTheBuilderAsAnImageBumpDoes(t *testing.T) {
	f := newFixture(t)
	p := f.planeWith(answers(tunnel))
	f.docker.AnswerFor("network-inspect", network, 0, "bridge\n", "")
	f.docker.AnswerFor("inspect", builder, 0, p.StampWith(nil)+"|running\n", "")
	f.docker.Volume(state, map[string]string{"qits.system.runner.buildkitd": "state"})

	f.ensureOK(p)

	if !f.has("rm", "-f", builder) {
		t.Errorf("not removed: %v", f.docker.Calls())
	}
	if !slices.Contains(f.builderRun(), "--dns") {
		t.Errorf("no --dns: %v", f.builderRun())
	}
	if _, ok := f.docker.Volumes()[state]; !ok {
		t.Error("the state volume rides across")
	}
}

func TestTheMirrorsMergeKeepsTheResolversSeam(t *testing.T) {
	f := newFixture(t)
	merged := f.planeWith(answers(tunnel)).WithRegistryMirrors(map[string]string{"a.example": "m:5000"})
	if got := merged.Resolvers(f.ctx); !reflect.DeepEqual(tunnel, got) {
		t.Errorf("resolvers %v", got)
	}
	if merged.StampWith(tunnel) != merged.ConfiguredStamp(f.ctx) {
		t.Error("configured stamp is not the tunnel's")
	}
}

// --- toml and mirrors ----------------------------------------------------------------------------

func TestTheTomlBoundsTheWorkerAndMergesOneTablePerHost(t *testing.T) {
	toml := buildplane.RenderToml([]string{"registry.qits:5000"},
		[]string{"registry.qits:5000=mirror:8080/hub", "docker.io=mirror:8080/dockerhub"}, 1)
	for _, s := range []string{
		"max-parallelism = 1",
		"networkMode = \"host\"",
		"nameservers = [\"127.0.0.11\"]",
		"[registry.\"registry.qits:5000\"]\n  mirrors = [\"mirror:8080/hub\"]\n  http = true\n",
		"[registry.\"docker.io\"]\n  mirrors = [\"mirror:8080/dockerhub\"]\n",
	} {
		if !strings.Contains(toml, s) {
			t.Errorf("no %q in\n%s", s, toml)
		}
	}
	if n := strings.Count(toml, "[registry.\"registry.qits:5000\"]"); n != 1 {
		t.Errorf("%d tables for registry.qits:5000", n)
	}
}

// Java's Ack map is a LinkedHashMap (a.example, c.example, bad"host); Go
// applies it in sorted key order. Every assertion is a contains, so the
// order changes none.
func TestTheAcksMirrorsWinPerSourceHostAndAlwaysMergeOverTheEnvironments(t *testing.T) {
	f := newFixture(t)
	base := f.planeOf(settings.Buildkit{Image: "moby/buildkit:v0.33.0", MaxParallelism: 1,
		RegistryMirrors: []string{"a.example=env-a:5000", "b.example=env-b:5000"}}, 1, nil)
	merged := base.WithRegistryMirrors(map[string]string{
		"a.example": "ack-a:5000", "c.example": "ack-c:5000/path", "bad\"host": "x"})
	toml := merged.Toml()
	if !strings.Contains(toml, "mirrors = [\"ack-a:5000\"]") {
		t.Errorf("no ack-a:\n%s", toml)
	}
	if strings.Contains(toml, "env-a") {
		t.Errorf("env-a kept:\n%s", toml)
	}
	if !strings.Contains(toml, "env-b:5000") || !strings.Contains(toml, "ack-c:5000/path") {
		t.Errorf("missing:\n%s", toml)
	}
	if strings.Contains(toml, "bad") {
		t.Error("a pair outside the charsets is dropped")
	}
	if base.ConfiguredStamp(f.ctx) == merged.ConfiguredStamp(f.ctx) {
		t.Error("a new map moves the stamp")
	}
	if base.ConfiguredStamp(f.ctx) != base.WithRegistryMirrors(nil).ConfiguredStamp(f.ctx) {
		t.Error("nil moved the stamp")
	}
	if base.ConfiguredStamp(f.ctx) != base.WithRegistryMirrors(map[string]string{}).ConfiguredStamp(f.ctx) {
		t.Error("an empty map keeps the environment's mirrors")
	}
}

// --- the node's image cache (qits-3005) --------------------------------------------------------

func cache() *buildplane.NodeCache {
	return buildplane.NodeCacheOf("172.31.0.1", strp("https://registry.qits.example.eu"), strp("https://mirror.qits.example.eu/"))
}

// platformMirrors is the Ack's registryMirrors as qits-system sends them.
func platformMirrors() map[string]string {
	return map[string]string{
		"docker.io":                  "mirror.qits.example.eu/hub",
		"quay.io":                    "mirror.qits.example.eu/quay",
		"registry.access.redhat.com": "mirror.qits.example.eu/redhat",
	}
}

func TestTheNodeCacheIsDerivedFromTheAcksUrlsWithTheSchemeAndPathStripped(t *testing.T) {
	c := cache()
	if c == nil || *c != (buildplane.NodeCache{Gateway: "172.31.0.1", RegistryHost: "registry.qits.example.eu",
		ImageMirrorHost: "mirror.qits.example.eu"}) {
		t.Fatalf("cache %+v", c)
	}
	if c.Address() != "172.31.0.1:47381" {
		t.Errorf("address %s", c.Address())
	}
	if buildplane.NodeCacheOf("", strp("https://r.example"), strp("https://m.example")) != nil {
		t.Error("no gateway is no cache")
	}
	if buildplane.NodeCacheOf("fd00::1", strp("https://r.example"), strp("https://m.example")) != nil {
		t.Error("an IPv6 gateway is no cache")
	}
	if buildplane.NodeCacheOf("172.31.0.1", nil, strp("https://bad\"host")) != nil {
		t.Error("no host at all")
	}
	if got := buildplane.HostOf(strp("https://r.example:5000/v2")); got != "r.example:5000" {
		t.Errorf("host %s", got)
	}
}

func containsAll(t *testing.T, s string, subs ...string) {
	t.Helper()
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			t.Errorf("no %q in\n%s", sub, s)
		}
	}
}

func TestWithTheNodeCacheTheTomlListsItBeforeEveryCurrentMirrorAndAsAnHttpRegistry(t *testing.T) {
	f := newFixture(t)
	toml := f.base(nil, nil).WithRegistryMirrors(platformMirrors()).WithNodeCache(cache()).Toml()
	containsAll(t, toml,
		"[registry.\"docker.io\"]\n  mirrors = [\"172.31.0.1:47381/r/hub\", \"mirror.qits.example.eu/hub\"]\n",
		"[registry.\"quay.io\"]\n  mirrors = [\"172.31.0.1:47381/r/quay\", \"mirror.qits.example.eu/quay\"]\n",
		"[registry.\"registry.access.redhat.com\"]\n  mirrors = [\"172.31.0.1:47381/r/redhat\", \"mirror.qits.example.eu/redhat\"]\n",
		"[registry.\"registry.qits.example.eu\"]\n  mirrors = [\"172.31.0.1:47381/r\"]\n",
		"[registry.\"mirror.qits.example.eu\"]\n  mirrors = [\"172.31.0.1:47381/r\"]\n",
		"[registry.\"172.31.0.1:47381\"]\n  http = true\n")
	if strings.Contains(toml, "[registry.\"registry.qits.example.eu\"]\n  mirrors = [\"172.31.0.1:47381/r\"]\n  http") {
		t.Error("the platform hosts stay https")
	}
}

func TestTheNodeCacheGoesBeforeAnEnvironmentsMirrorAndKeepsTheEnvironmentsHttpRegistries(t *testing.T) {
	f := newFixture(t)
	toml := f.base([]string{"registry.lan:5000"},
		[]string{"registry.qits.example.eu=registry.lan:5000/proxy", "ghcr.io=registry.lan:5000/ghcr"}).
		WithRegistryMirrors(map[string]string{}).WithNodeCache(cache()).Toml()
	containsAll(t, toml,
		"[registry.\"registry.qits.example.eu\"]\n  mirrors = [\"172.31.0.1:47381/r\", \"registry.lan:5000/proxy\"]\n",
		"[registry.\"ghcr.io\"]\n  mirrors = [\"registry.lan:5000/ghcr\"]\n",
		"[registry.\"registry.lan:5000\"]\n  http = true\n",
		"[registry.\"172.31.0.1:47381\"]\n  http = true\n")
}

func TestWithoutTheNodeCacheTheTomlAndStampAreExactlyTodays(t *testing.T) {
	f := newFixture(t)
	merged := f.base(nil, nil).WithRegistryMirrors(platformMirrors())
	cached := merged.WithNodeCache(cache())

	if merged.Toml() != merged.WithNodeCache(nil).Toml() {
		t.Error("no cache changed the toml")
	}
	if merged.ConfiguredStamp(f.ctx) != cached.WithNodeCache(nil).ConfiguredStamp(f.ctx) {
		t.Error("taking the cache away is not today's stamp")
	}
	if strings.Contains(merged.Toml(), "47381") {
		t.Errorf("cache in\n%s", merged.Toml())
	}
	if merged.ConfiguredStamp(f.ctx) == cached.ConfiguredStamp(f.ctx) {
		t.Error("the cache moves the stamp")
	}
	if cached.WithNodeCache(cache()) != cached {
		t.Error("the same cache is the same plane")
	}
	if cached.Toml() != cached.WithNodeCache(cache()).WithNodeCache(cache()).Toml() {
		t.Error("asking twice stacks a second entry")
	}
	if n := strings.Count(cached.Toml(), "172.31.0.1:47381/r/hub"); n != 1 {
		t.Errorf("%d hub entries:\n%s", n, cached.Toml())
	}
}

// qits-3959: the registry tables are the shared builder's toml after its worker and DNS tables.
func TestTheRegistryTomlIsTheBuildersRegistryTablesAndNothingElse(t *testing.T) {
	f := newFixture(t)
	cached := f.base([]string{"registry.lan:5000"}, []string{"ghcr.io=registry.lan:5000/ghcr"}).
		WithRegistryMirrors(platformMirrors()).WithNodeCache(cache())
	for _, p := range []*buildplane.Plane{cached, cached.WithNodeCache(nil), cached.WithSlots(6)} {
		registries, toml := p.RegistryToml(), p.Toml()
		if !strings.HasSuffix(toml, registries) {
			t.Errorf("toml does not end with the registries:\n%s", toml)
		}
		if !strings.HasPrefix(registries, "[registry.\"") {
			t.Errorf("registries %s", registries)
		}
		if strings.Index(toml, "[registry.") != len(toml)-len(registries) {
			t.Error("not every registry table, from the first")
		}
		for _, other := range []string{"[worker", "gc", "max-parallelism", "[dns]", "nameservers"} {
			if strings.Contains(registries, other) {
				t.Errorf("%s in %s", other, registries)
			}
		}
	}
	registries := cached.RegistryToml()
	containsAll(t, registries,
		"[registry.\"quay.io\"]\n  mirrors = [\"172.31.0.1:47381/r/quay\", \"mirror.qits.example.eu/quay\"]\n",
		"[registry.\"mirror.qits.example.eu\"]\n  mirrors = [\"172.31.0.1:47381/r\"]\n",
		"[registry.\"172.31.0.1:47381\"]\n  http = true\n",
		"[registry.\"registry.lan:5000\"]\n  http = true\n")
	if strings.Contains(cached.WithNodeCache(nil).RegistryToml(), "47381") {
		t.Error("cache without a cache")
	}
	if got := f.base(nil, nil).RegistryToml(); got != "" {
		t.Errorf("no registry, no tables: %q", got)
	}
}

func TestTheNodeCacheRidesAcrossTheSlotsAndAFreshMirrorMerge(t *testing.T) {
	f := newFixture(t)
	base := f.base(nil, nil)
	cached := base.WithRegistryMirrors(platformMirrors()).WithNodeCache(cache())
	if got := cached.WithSlots(6).NodeCache(); got == nil || *got != *cache() {
		t.Errorf("cache %+v", got)
	}
	if !strings.Contains(cached.WithSlots(6).Toml(), "172.31.0.1:47381/r/hub") {
		t.Error("the slots dropped the cache")
	}
	if base.WithRegistryMirrors(platformMirrors()).NodeCache() != nil {
		t.Error("the environment's plane has none")
	}
}

func TestUnsetParallelismRendersTheRunnersSlotTotal(t *testing.T) {
	f := newFixture(t)
	p := f.planeOf(settings.Buildkit{Image: settings.DefaultBuildkitImage}, 8, nil)
	containsAll(t, p.Toml(), "max-parallelism = 8")
}

func TestAnExplicitParallelismWinsOverTheSlotTotal(t *testing.T) {
	f := newFixture(t)
	p := f.planeOf(settings.Buildkit{Image: settings.DefaultBuildkitImage, MaxParallelism: 3}, 8, nil)
	containsAll(t, p.Toml(), "max-parallelism = 3")
}

func TestTheAcksSlotsReplaceTheEnvironmentsInMaxParallelism(t *testing.T) {
	f := newFixture(t)
	base := f.planeOf(settings.Buildkit{Image: settings.DefaultBuildkitImage}, 2, nil)
	containsAll(t, base.Toml(), "max-parallelism = 2")
	acked := base.WithSlots(8)
	containsAll(t, acked.Toml(), "max-parallelism = 8")
	if base.ConfiguredStamp(f.ctx) == acked.ConfiguredStamp(f.ctx) {
		t.Error("a changed figure moves the stamp")
	}
}

func TestAnAckOfZeroSlotsKeepsTheEnvironmentsFigure(t *testing.T) {
	f := newFixture(t)
	base := f.planeOf(settings.Buildkit{Image: settings.DefaultBuildkitImage}, 2, nil)
	quarantined := base.WithSlots(0)
	containsAll(t, quarantined.Toml(), "max-parallelism = 2")
	if base.ConfiguredStamp(f.ctx) != quarantined.ConfiguredStamp(f.ctx) {
		t.Error("zero slots moved the stamp")
	}
}

func TestAnExplicitMaxParallelismStillWinsOverTheAcksSlots(t *testing.T) {
	f := newFixture(t)
	base := f.planeOf(settings.Buildkit{Image: settings.DefaultBuildkitImage, MaxParallelism: 3}, 8, nil)
	acked := base.WithSlots(20)
	containsAll(t, acked.Toml(), "max-parallelism = 3")
	if base.ConfiguredStamp(f.ctx) != acked.ConfiguredStamp(f.ctx) {
		t.Error("nothing moved, so neither does the stamp")
	}
}

func TestConfiguredStampDiffersBetweenTheDerivedAndAnExplicitParallelism(t *testing.T) {
	f := newFixture(t)
	derived := f.planeOf(settings.Buildkit{Image: settings.DefaultBuildkitImage}, 8, nil)
	explicit := f.planeOf(settings.Buildkit{Image: settings.DefaultBuildkitImage, MaxParallelism: 3}, 8, nil)
	if derived.ConfiguredStamp(f.ctx) == explicit.ConfiguredStamp(f.ctx) {
		t.Error("same stamp")
	}
}

// qits-2503: --memory is the width x 8 GiB, never a --memory-swap, and the cap is in the stamp.
func TestTheBuilderRunsUnderTheMemoryCapTheGatesWidthDerives(t *testing.T) {
	f := newFixture(t)
	one := f.runArgv(f.plane)
	if got := valueAfter(t, one, "--memory"); got != "8589934592" {
		t.Errorf("memory %s", got)
	}
	if slices.Contains(one, "--memory-swap") {
		t.Errorf("a --memory-swap: %v", one)
	}
	two := f.planeOf(settings.Buildkit{Image: settings.DefaultBuildkitImage, ConcurrentBuilds: 2}, 1, nil)
	wider := f.runArgv(two)
	if got := valueAfter(t, wider, "--memory"); got != "17179869184" {
		t.Errorf("memory %s", got)
	}
	if f.plane.Toml() != two.Toml() {
		t.Error("the width moves nothing in the toml")
	}
	if f.plane.ConfiguredStamp(f.ctx) == two.ConfiguredStamp(f.ctx) {
		t.Error("the cap moves the stamp")
	}
}

// --- the budget follows the node's release memory (qits-3957) ------------------------------------

func TestABuilderOnA40000MbNodeTakesItAllAndHoldsSixBuildsOf6000Mb(t *testing.T) {
	b := buildplane.BudgetOf(0, intp(40000))
	if b.MemoryBytes != 40000<<20 {
		t.Errorf("memory %d", b.MemoryBytes)
	}
	if b.Width != 4 {
		t.Errorf("four 8 GiB builds at once: %d", b.Width)
	}
	if b.MemoryBytes/(6000<<20) != 6 {
		t.Error("six 6000 MB image builds fit its cap")
	}
}

func TestALaptopSizedNodeRunsWhatFitsAndNeverNone(t *testing.T) {
	for _, c := range []struct {
		mb   int
		want buildplane.Budget
	}{
		{13000, buildplane.Budget{MemoryBytes: 13000 << 20, Width: 1}},
		{6000, buildplane.Budget{MemoryBytes: 6000 << 20, Width: 1}},
		{0, buildplane.Budget{MemoryBytes: 8 << 30, Width: 1}},
	} {
		if got := buildplane.BudgetOf(0, intp(c.mb)); got != c.want {
			t.Errorf("%d MB: want %+v, got %+v", c.mb, c.want, got)
		}
	}
}

func TestTheOperatorsSettingCapsTheBudgetAndNeverRaisesIt(t *testing.T) {
	if got := buildplane.BudgetOf(2, intp(40000)); got != (buildplane.Budget{MemoryBytes: 16 << 30, Width: 2}) {
		t.Errorf("two: %+v", got)
	}
	if got := buildplane.BudgetOf(9, intp(40000)); got != (buildplane.Budget{MemoryBytes: 40000 << 20, Width: 4}) {
		t.Errorf("nine: %+v", got)
	}
	if got := buildplane.BudgetOf(9, nil); got != (buildplane.Budget{MemoryBytes: 9 * (8 << 30), Width: 9}) {
		t.Errorf("nine, no release memory: %+v", got)
	}
}

func TestAChangedReleaseMemoryMovesTheCapTheWidthAndTheStamp(t *testing.T) {
	f := newFixture(t)
	big := f.plane.WithReleaseMemory(intp(40000))
	if got := valueAfter(t, f.runArgv(big), "--memory"); got != strconv.FormatInt(40000<<20, 10) {
		t.Errorf("memory %s", got)
	}
	if big.ConcurrentBuilds() != 4 {
		t.Errorf("width %d", big.ConcurrentBuilds())
	}
	if f.plane.ConfiguredStamp(f.ctx) == big.ConfiguredStamp(f.ctx) {
		t.Error("the stamp did not move")
	}
	if big.Toml() != f.plane.Toml() {
		t.Error("the budget moves nothing in the toml")
	}
	smaller := big.WithReleaseMemory(intp(20000))
	if smaller.ConcurrentBuilds() != 2 || smaller.MemoryCapBytes() != 20000<<20 {
		t.Errorf("smaller %d %d", smaller.ConcurrentBuilds(), smaller.MemoryCapBytes())
	}
	if big.WithReleaseMemory(intp(40000)) != big {
		t.Error("the same figure keeps the plane")
	}
	if f.plane.ConfiguredStamp(f.ctx) != big.WithReleaseMemory(nil).ConfiguredStamp(f.ctx) {
		t.Error("nil is not the environment's builder")
	}
	if big.WithReleaseMemory(nil).ConcurrentBuilds() != 1 {
		t.Error("nil width")
	}
	if big.WithSlots(6).WithNodeCache(nil).ConcurrentBuilds() != 4 {
		t.Error("other merges keep it")
	}
}

// --- health (the buildkit check alone; the network check is internal/edge's) ------------------

func TestAnAbsentBuilderAndNetworkAreOkUntilTheFirstCiLease(t *testing.T) {
	f := newFixture(t)
	f.docker.AnswerFor("network-inspect", network, 1, "", "Error: No such network: "+network)
	f.docker.AnswerFor("inspect", builder, 1, "", "Error: No such object: "+builder)

	r := buildplane.Buildkit(f.ctx, f.plane)
	if !r.OK {
		t.Error(r.Detail)
	}
	for k, want := range map[string]any{"presence": "ABSENT", "container": builder,
		"address": "tcp://" + builder + ":1234", "stateVolume": state} {
		if r.Data[k] != want {
			t.Errorf("%s: want %v, got %v", k, want, r.Data[k])
		}
	}
	if len(f.docker.CallsOf("run")) != 0 {
		t.Error("a check never starts anything")
	}
}

// A stale stamp is reported, not failed (qits-2090). The Java's network half is internal/edge's.
func TestAStoppedBuilderFailsAStaleOneIsOkAndAMissingNetworkBesideABuilderFails(t *testing.T) {
	f := newFixture(t)
	f.docker.AnswerFor("inspect", builder, 0, "0123456789abcdef|running\n", "")
	stale := buildplane.Buildkit(f.ctx, f.plane)
	if !stale.OK || stale.Data["stale"] != true {
		t.Errorf("stale: %+v", stale)
	}
	if !strings.Contains(stale.Detail, "the next image build lease replaces it") {
		t.Errorf("detail %s", stale.Detail)
	}
	configured := f.plane.ConfiguredStamp(f.ctx)
	f.docker.AnswerFor("inspect", builder, 0, configured+"|exited\n", "")
	if buildplane.Buildkit(f.ctx, f.plane).OK {
		t.Error("a stopped builder passed")
	}
	f.docker.AnswerFor("inspect", builder, 0, configured+"|running\n", "")
	current := buildplane.Buildkit(f.ctx, f.plane)
	if !current.OK || current.Data["stale"] != false {
		t.Errorf("current: %+v", current)
	}
}

func TestBuildkitDataCarriesThePlanesResolversAndTheirConfiguredStamp(t *testing.T) {
	f := newFixture(t)
	p := f.planeWith(answers(tunnel))
	f.docker.AnswerFor("inspect", builder, 1, "", "Error: No such object: "+builder)

	r := buildplane.Buildkit(f.ctx, p)

	if want := []any{"100.96.0.1", "192.168.188.1"}; !reflect.DeepEqual(want, r.Data["resolvers"]) {
		t.Errorf("resolvers %v", r.Data["resolvers"])
	}
	if r.Data["configuredStamp"] != p.StampWith(tunnel) {
		t.Errorf("configuredStamp %v", r.Data["configuredStamp"])
	}
}

// --- a stale builder under running builds (qits-2260) ----------------------------------------

// runningBuilder is a running builder under stamp, inspected back with these inputs.
func (f *fixture) runningBuilder(stamp, image string, memory, memorySwap int64, dns []string, toml string) {
	f.docker.AnswerFor("network-inspect", network, 0, "bridge\n", "")
	f.docker.AnswerFor("inspect", builder, 0, stamp+"|running\n", "")
	escaped := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", "\\n").Replace(toml)
	env := "\"PATH=/usr/bin\"\n\"BUILDKITD_TOML=" + escaped + "\"\n"
	f.docker.AnswerFor("container", builder, 0, image+"\n"+strconv.FormatInt(memory, 10)+" "+
		strconv.FormatInt(memorySwap, 10)+"\n"+strings.Join(dns, " ")+" \n"+env, "")
	f.docker.Volume(state, map[string]string{"qits.system.runner.buildkitd": "state"})
}

// runningDefault is runningBuilder at the default cap, docker's swap for it.
func (f *fixture) runningDefault(stamp, image string, dns []string, toml string) {
	f.runningBuilder(stamp, image, buildplane.MemoryPerBuild, 2*buildplane.MemoryPerBuild, dns, toml)
}

func (f *fixture) changes(p *buildplane.Plane, stamp string, dns []string) string {
	return p.Changes(stamp, dns, p.Running(f.ctx))
}

func TestAStaleBuilderWithACiLeaseOnTheNetworkIsKeptAndTheLeaseMayStart(t *testing.T) {
	f := newFixture(t)
	p := f.planeWith(answers([]string{}))
	f.runningDefault(p.StampWith(tunnel), p.Image(), tunnel, p.Toml())
	f.docker.AnswerFor("ps", "network="+network, 0, builder+"\nqits-system-runner-lease-l1-r1\n", "")

	f.ensureOK(p)
	f.ensureOK(p)

	if len(f.docker.CallsOf("rm")) != 0 || !f.noBuilderRun() {
		t.Errorf("touched: %v", f.docker.Calls())
	}
	kept := f.log.containing("keeps its stale builder")
	if len(kept) != 1 {
		t.Fatalf("kept %v", f.log.all())
	}
	if !strings.Contains(kept[0], "qits-system-runner-lease-l1-r1") {
		t.Errorf("kept %v", kept)
	}
}

func TestAStaleBuilderIsKeptWhenDockerCannotSayWhoUsesIt(t *testing.T) {
	f := newFixture(t)
	p := f.planeWith(answers(tunnel))
	f.runningDefault(p.StampWith(nil), p.Image(), nil, "")
	f.docker.AnswerFor("ps", "network="+network, 1, "", "Cannot connect to the Docker daemon")

	f.ensureOK(p)

	if len(f.docker.CallsOf("rm")) != 0 {
		t.Errorf("removed: %v", f.docker.Calls())
	}
}

func TestAnIdleStaleBuilderIsReplacedAndTheLogNamesTheResolversChange(t *testing.T) {
	f := newFixture(t)
	p := f.planeWith(answers([]string{}))
	f.runningDefault(p.StampWith(tunnel), p.Image(), tunnel, p.Toml())
	f.docker.AnswerFor("ps", "network="+network, 0, builder+"\n", "")

	f.ensureOK(p)

	if !f.has("rm", "-f", builder) {
		t.Errorf("not removed: %v", f.docker.Calls())
	}
	replaced := f.log.containing("replaces its builder")
	if len(replaced) == 0 {
		t.Fatalf("logged %v", f.log.all())
	}
	if !strings.HasSuffix(replaced[0], "changed resolvers [100.96.0.1, 192.168.188.1] -> []") {
		t.Errorf("replaced %s", replaced[0])
	}
}

func TestTheChangesNameTheImageAndTheToml(t *testing.T) {
	f := newFixture(t)
	p := f.planeWith(answers([]string{}))
	f.runningDefault("0123456789abcdef", "moby/buildkit:v0.32.0", nil, "old toml\n")

	changes := f.changes(p, "0123456789abcdef", []string{})

	containsAll(t, changes, "image moby/buildkit:v0.32.0 -> moby/buildkit:v0.33.0", "toml")
	if strings.Contains(changes, "resolvers") {
		t.Errorf("resolvers in %s", changes)
	}
}

func TestTheChangesNameTheBootstrapOrVolumeWhenTheReadInputsMissTheStamp(t *testing.T) {
	f := newFixture(t)
	p := f.planeWith(answers([]string{}))
	f.runningDefault("0123456789abcdef", p.Image(), nil, p.Toml())

	// At the configured cap, a cap raised in place (qits-2503) reads back the same way.
	if got := f.changes(p, "0123456789abcdef", []string{}); got != "bootstrap, state volume or a memory cap raised in place" {
		t.Errorf("changes %q", got)
	}
	if got := f.changes(p, p.StampWith([]string{}), []string{}); got != "nothing readable" {
		t.Errorf("changes %q", got)
	}
}

// qits-2503: a builder from before the cap runs without one under the stamp
// without a memory line, so only the cap reads as changed.
func TestTheChangesNameTheMemoryCapAndABuilderFromBeforeItRestatesItsStamp(t *testing.T) {
	f := newFixture(t)
	p := f.planeWith(answers([]string{}))
	f.runningBuilder(stampBeforeTheCap(p), p.Image(), 0, 0, nil, p.Toml())

	if got := f.changes(p, stampBeforeTheCap(p), []string{}); got != "memory 0 -> 8589934592" {
		t.Errorf("changes %q", got)
	}
}

// --- a raised cap under running builds (qits-2503) -------------------------------------------

// inUseStaleBuilder is a stale builder under memory/memorySwap with an image build lease on the network.
func (f *fixture) inUseStaleBuilder(image string, memory, memorySwap int64) *buildplane.Plane {
	p := f.planeWith(answers([]string{}))
	f.runningBuilder("0123456789abcdef", image, memory, memorySwap, nil, p.Toml())
	f.docker.AnswerFor("ps", "network="+network, 0, builder+"\nqits-system-runner-lease-l1-r1\n", "")
	return p
}

func (f *fixture) builderUntouched() {
	f.t.Helper()
	if len(f.docker.CallsOf("rm")) != 0 || !f.noBuilderRun() {
		f.t.Errorf("touched: %v", f.docker.Calls())
	}
}

func TestAKeptStaleBuilderUnderALowerCapGetsTheConfiguredOneInPlace(t *testing.T) {
	f := newFixture(t)
	p := f.inUseStaleBuilder("moby/buildkit:v0.33.0", 6*gib, 12*gib)

	f.ensureOK(p)
	f.ensureOK(p)

	f.builderUntouched()
	want := [][]string{{"update", "--memory", "8589934592", "--memory-swap", "17179869184", builder}}
	if got := f.docker.CallsOf("update"); !reflect.DeepEqual(want, got) {
		t.Errorf("updates %v", got)
	}
	if n := len(f.log.containing("keeps its stale builder")); n != 1 {
		t.Errorf("kept %d: %v", n, f.log.all())
	}
	raised := f.log.containing("raised its stale builder's memory cap in place")
	if len(raised) == 0 {
		t.Fatalf("logged %v", f.log.all())
	}
	containsAll(t, raised[0], "6442450944 -> 8589934592")
}

// qits-3957: running builds are never killed: up in place, down only at the replacement.
func TestARaisedReleaseMemoryReachesABuilderInUseInPlaceAndALowerOneWaitsForTheGap(t *testing.T) {
	f := newFixture(t)
	p := f.inUseStaleBuilder("moby/buildkit:v0.33.0", 8*gib, 16*gib)
	f.ensureOK(p.WithReleaseMemory(intp(40000)))
	f.builderUntouched()
	want := [][]string{{"update", "--memory", strconv.FormatInt(40000<<20, 10),
		"--memory-swap", strconv.FormatInt(80000<<20, 10), builder}}
	if got := f.docker.CallsOf("update"); !reflect.DeepEqual(want, got) {
		t.Errorf("updates %v", got)
	}

	f.ensureOK(p.WithReleaseMemory(intp(6000)))
	f.builderUntouched()
	if n := len(f.docker.CallsOf("update")); n != 1 {
		t.Errorf("%d updates: %v", n, f.docker.Calls())
	}
}

func TestAKeptStaleBuilderUnderAHigherCapIsNeverLoweredInPlace(t *testing.T) {
	f := newFixture(t)
	p := f.inUseStaleBuilder("moby/buildkit:v0.33.0", 16*gib, 32*gib)
	f.ensureOK(p)
	f.builderUntouched()
	if len(f.docker.CallsOf("update")) != 0 {
		t.Errorf("updated: %v", f.docker.Calls())
	}
}

func TestAKeptStaleBuilderWithoutACapIsLeftUnlimited(t *testing.T) {
	f := newFixture(t)
	p := f.inUseStaleBuilder("moby/buildkit:v0.33.0", 0, 0)
	f.ensureOK(p)
	f.builderUntouched()
	if len(f.docker.CallsOf("update")) != 0 {
		t.Errorf("updated: %v", f.docker.Calls())
	}
}

func TestAFailedRaiseStillStartsTheLeaseReplacesNothingAndIsTriedAgain(t *testing.T) {
	f := newFixture(t)
	p := f.inUseStaleBuilder("moby/buildkit:v0.33.0", 6*gib, 12*gib)
	f.docker.AnswerFor("update", builder, 1, "", "Error response from daemon: nope")

	f.ensureOK(p)
	f.ensureOK(p)

	f.builderUntouched()
	if n := len(f.docker.CallsOf("update")); n != 2 {
		t.Errorf("%d updates: %v", n, f.docker.Calls())
	}
}

func TestAStaleImageUnderTheConfiguredCapIsNotUpdated(t *testing.T) {
	f := newFixture(t)
	p := f.inUseStaleBuilder("moby/buildkit:v0.32.0", 8*gib, 16*gib)

	f.ensureOK(p)
	f.ensureOK(p)

	f.builderUntouched()
	if len(f.docker.CallsOf("update")) != 0 {
		t.Errorf("updated: %v", f.docker.Calls())
	}
	if n := len(f.docker.CallsOf("container")); n != 1 {
		t.Errorf("a settled deferral skips the inspect: %d", n)
	}
	if len(f.log.containing("image moby/buildkit:v0.32.0 -> ")) == 0 {
		t.Errorf("logged %v", f.log.all())
	}
}

func TestTheSwapKeepsDockersRatioUnlimitedOrAtLeastTheCap(t *testing.T) {
	i64 := func(v int64) *int64 { return &v }
	for _, c := range []struct {
		swap *int64
		want int64
	}{
		{i64(12 * gib), 16 * gib},
		{nil, 16 * gib},
		{i64(-1), -1},
		{i64(6 * gib), 8 * gib},
		{i64(20 * gib), 20 * gib},
	} {
		if got := buildplane.MemorySwapFor(6*gib, c.swap, 8*gib); got != c.want {
			t.Errorf("swap %v: want %d, got %d", c.swap, c.want, got)
		}
	}
}

func TestAJsonStringIsUnquoted(t *testing.T) {
	if got, ok := buildplane.Unquote(`"a\n\"b\\\u003c"`); !ok || got != "a\n\"b\\<" {
		t.Errorf("got %q %v", got, ok)
	}
	if _, ok := buildplane.Unquote("no quotes"); ok {
		t.Error("no quotes unquoted")
	}
	if _, ok := buildplane.Unquote(`"\u00"`); ok {
		t.Error("a short escape unquoted")
	}
}

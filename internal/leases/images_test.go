package leases

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/containers"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// EstateReconcileTest's stale resolvers (qits-2091, qits-2269) and its pulls
// and warm images (qits-1692).

var tunnel = []string{"100.96.0.1", "192.168.188.1"}

// resolvers is the edge's node resolvers, changed as the tunnel comes and goes.
type resolvers struct {
	mu   sync.Mutex
	list []string
}

func (r *resolvers) Resolvers(context.Context) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.list...)
}

func (r *resolvers) set(list ...string) { r.mu.Lock(); r.list = list; r.mu.Unlock() }

// ApplyNetworking is the edge's resolvers on a new container.
func (r *resolvers) ApplyNetworking(ctx context.Context, spec docker.ContainerSpec, _ string) (docker.ContainerSpec, string) {
	spec.DNS = r.Resolvers(ctx)
	return spec, ""
}

func withResolvers(r *resolvers) option {
	return withDeps(func(d *Deps) { d.Resolvers = r; d.Networking = r })
}

func TestAWorkspaceLeaseStillOnBridgeIsStaleWhateverItsResolversAndClearsOnTheLeaseNetwork(t *testing.T) {
	r := &resolvers{list: tunnel}
	fx := newFixture(t, withResolvers(r))
	fx.node.image(wsImage)
	fx.converge(workspace(l1, h1))
	run := fx.runsOf(lease(l1))[0]
	dns := indexOfArg(run, "--dns")
	eq(t, []string{"--dns", "100.96.0.1", "--dns", "192.168.188.1"}, run[dns:dns+4])
	c := fx.node.get(lease(l1))
	c.dns = nil
	if !fx.look()[l1].ResolversStale {
		t.Fatal("no resolvers at all: stale")
	}
	c.dns = tunnel
	if rep := fx.look()[l1]; rep.ResolversStale || len(rep.Resolvers) == 0 {
		t.Fatalf("%+v", rep)
	}
	c.networks = []string{"bridge"}
	for i := 0; i < 3; i++ {
		if !fx.look()[l1].ResolversStale {
			t.Fatal("on bridge: stale")
		}
	}
	warned := "system-runner's lease " + l1 + " runs on [bridge], not on the lease network " + leaseNet + ": stale until its owner refreshes it"
	if n := strings.Count(fx.logs.String(), warned); n != 1 {
		t.Fatalf("warned %d times: %s", n, fx.logs)
	}
	if len(fx.runsOf(lease(l1))) != 1 {
		t.Fatal("only reported")
	}
}

func TestAnImageBuildLeaseOnTheLeaseAndBuildNetworksIsNotStaleForItsNetwork(t *testing.T) {
	r := &resolvers{list: tunnel}
	fx := newFixture(t, withResolvers(r), withPlane(&plane{present: true}))
	fx.node.image(releaseImage)
	fx.node.seen(l1, "running", 0, "IMAGE_BUILD", h1, noVolumeMounts()).networks = []string{leaseNet, "qits-buildkitd-r1"}
	fx.converge(imageBuild(l1, h1))
	if !fx.look()[l1].ResolversStale {
		t.Fatal("no resolvers: stale")
	}
	fx.node.get(lease(l1)).dns = tunnel
	if rep := fx.look()[l1]; rep.ResolversStale {
		t.Fatalf("%+v", rep)
	}
}

func TestOffTheLeaseNetworkIsOnlyATypeThisRunnerRunsOnOtherNetworksDockerNamed(t *testing.T) {
	on := func(slot string, networks ...string) containers.Seen {
		return containers.Seen{ID: "c1", LeaseID: l1, Status: "running", SlotType: slot, SpecHash: h1, Mounts: "m", Networks: networks}
	}
	for _, typ := range []string{"WORKSPACE", "RELEASE"} {
		if !offLeaseNetwork(on(typ, "bridge"), leaseNet) || !offLeaseNetwork(on(typ, "bridge", "qits-private"), leaseNet) {
			t.Fatal(typ)
		}
		if offLeaseNetwork(on(typ, leaseNet), leaseNet) || offLeaseNetwork(on(typ, leaseNet, "qits-private"), leaseNet) || offLeaseNetwork(on(typ), leaseNet) {
			t.Fatal(typ)
		}
	}
	if offLeaseNetwork(on("CI", "bridge", "qits-buildkitd-r1"), leaseNet) || offLeaseNetwork(on("DESK", "bridge"), leaseNet) || offLeaseNetwork(on("", "bridge"), leaseNet) {
		t.Fatal("a removed CI or DESK container or one of no type is never counted")
	}
}

func TestALeaseCreatedWhileTheTunnelWasSilentIsReportedStaleOnceAndRecreatedOnlyByItsGeneration(t *testing.T) {
	r := &resolvers{}
	fx := newFixture(t, withResolvers(r))
	fx.node.image(wsImage)
	fx.converge(workspace(l1, h1))
	if indexOfArg(fx.runsOf(lease(l1))[0], "--dns") >= 0 {
		t.Fatal("the node's own resolvers")
	}
	if rep := fx.look()[l1]; rep.ResolversStale || len(rep.Resolvers) != 0 || rep.State != protocol.LeaseRunning {
		t.Fatalf("%+v", rep)
	}
	r.set(tunnel...)
	for i := 0; i < 3; i++ {
		if rep := fx.look()[l1]; !rep.ResolversStale {
			t.Fatalf("%+v", rep)
		}
		fx.converge(workspace(l1, h1))
	}
	warned := "system-runner's lease " + l1 + " runs without the node tunnel resolver although 100.96.0.1 answers"
	if strings.Count(fx.logs.String(), warned) != 1 || strings.Count(fx.logs.String(), "level=WARN") != 1 {
		t.Fatal(fx.logs)
	}
	if len(fx.runsOf(lease(l1))) != 1 || fx.touched("stop", lease(l1)) || fx.touched("rm", lease(l1)) {
		t.Fatal("stale is only reported", fx.fake.Joined())
	}
	// the owner raises the generation: the container goes, its volume stays
	again := workspace(l1, h1)
	again.Generation = 1
	if o := fx.converge(again); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
	runs := fx.runsOf(lease(l1))
	if len(runs) != 2 {
		t.Fatal(fx.fake.Joined())
	}
	calls := fx.fake.Joined()
	stop, rm := indexOf(calls, "stop "+lease(l1)), lastIndexOf(calls, "rm -f "+lease(l1))
	if stop < 0 || rm < stop || lastIndexOf(calls, "create ") < rm {
		t.Fatal(calls)
	}
	dns := indexOfArg(runs[1], "--dns")
	eq(t, []string{"--dns", "100.96.0.1", "--dns", "192.168.188.1"}, runs[1][dns:dns+4])
	if !strings.Contains(strings.Join(runs[1], " "), "qits.system.runner.generation=1") {
		t.Fatal(runs[1])
	}
	if _, ok := fx.fake.Volumes()[work("ws-42")]; !ok || fx.has("volume", "rm", work("ws-42")) {
		t.Fatal("the work volume stays")
	}
	if rep := fx.look()[l1]; rep.ResolversStale || rep.State != protocol.LeaseRunning {
		t.Fatalf("%+v", rep)
	}
}

func TestAContainerWithoutAGenerationLabelIsNotRecreatedForAnEntryOfGenerationZero(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	if o := fx.converge(workspace(l1, h1)); !o.Running || len(fx.runsOf(lease(l1))) != 0 || fx.touched("stop", lease(l1)) {
		t.Fatalf("%+v %v", o, fx.fake.Joined())
	}
}

func lastIndexOf(calls []string, prefix string) int {
	for i := len(calls) - 1; i >= 0; i-- {
		if strings.HasPrefix(calls[i], prefix) {
			return i
		}
	}
	return -1
}

func next(id, workVolume string) protocol.LeaseEntry {
	e := workspace(id, h1)
	e.Spec = spec(wsNext)
	e.WorkVolume = str(workVolume)
	return e
}

func (fx *fixture) pullsOf(image string) int {
	n := 0
	for _, c := range fx.fake.CallsOf("pull") {
		if c[len(c)-1] == image {
			n++
		}
	}
	return n
}

func TestALeaseWhoseImageIsMissingIsStartingWhileItPullsAndAnEndBesideItIsProcessedAtOnce(t *testing.T) {
	fx := newFixture(t)
	fx.fake.Hang("pull+"+fakedocker.Safe(wsNext), 2*time.Second)
	fx.node.seen(l2, "running", 0, "IMAGE_BUILD", h1, noVolumeMounts())
	began := time.Now()
	outs := fx.apply(protocol.Estate{Leases: []protocol.LeaseEntry{next(l1, "ws-42"), {LeaseID: l2, SlotType: protocol.SlotImageBuild, Desired: protocol.DesiredEnded, SpecHash: str(h1)}}})
	if took := time.Since(began); took > time.Second {
		t.Fatalf("the convergence waited %s for the pull", took)
	}
	if outs[l2].State != protocol.LeaseEnded || !fx.touched("rm", lease(l2)) {
		t.Fatalf("%+v", outs[l2])
	}
	o := outs[l1]
	if o.State != protocol.LeaseStarting || !regexp.MustCompile(`^pulling `+regexp.QuoteMeta(wsNext)+` since \S+Z$`).MatchString(detail(o)) {
		t.Fatalf("%+v %s", o, detail(o))
	}
	if again := fx.converge(next(l1, "ws-42")); detail(again) != detail(o) {
		t.Fatal("the same words while the pull runs:", detail(again))
	}
	if len(fx.runsOf(lease(l1))) != 0 {
		t.Fatal("never waited for")
	}
	// the pull lands: its end kicks the lease, with no new estate
	select {
	case ids := <-fx.kicks:
		if len(ids) > 0 && ids[0] != l1 {
			t.Fatal(ids)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no kick")
	}
	fx.awaitPulled(wsNext)
	fx.converge(next(l1, "ws-42"))
	run := fx.runsOf(lease(l1))[0]
	eq(t, wsNext, run[len(run)-1])
}

func TestTwoLeasesOfOneMissingImageShareOnePullAndBothStartWhenItLands(t *testing.T) {
	fx := newFixture(t)
	fx.fake.Hang("pull+"+fakedocker.Safe(wsNext), time.Second)
	outs := fx.apply(protocol.Estate{Leases: []protocol.LeaseEntry{next(l1, "ws-42"), next(l2, "ws-43")}})
	if outs[l1].State != protocol.LeaseStarting || outs[l2].State != protocol.LeaseStarting {
		t.Fatal(outs)
	}
	fx.awaitPulled(wsNext)
	fx.converge(next(l1, "ws-42"))
	fx.converge(next(l2, "ws-43"))
	if len(fx.runsOf(lease(l1))) != 1 || len(fx.runsOf(lease(l2))) != 1 || fx.pullsOf(wsNext) != 1 {
		t.Fatal(fx.fake.Joined())
	}
}

func TestAFailedPullFailsTheLeaseWithDockersWords(t *testing.T) {
	fx := newFixture(t)
	fx.node.script("pull+"+fakedocker.Safe(wsNext), 1, "", "Error response from daemon: manifest unknown")
	fx.converge(next(l1, "ws-42"))
	await(t, "the pull failed", func() bool { _, p := fx.d.pulls.PullingSince(wsNext); return !p && fx.pullsOf(wsNext) == 1 })
	o := fx.converge(next(l1, "ws-42"))
	if !o.Failed || !strings.HasPrefix(detail(o), "could not pull "+wsNext+": ") || !strings.Contains(detail(o), "manifest unknown") || len(fx.runsOf(lease(l1))) != 0 {
		t.Fatalf("%+v %s", o, detail(o))
	}
}

func TestAPullThatDoesNotAnswerWithinItsDeadlineFailsTheLeaseSayingSo(t *testing.T) {
	fx := newFixture(t, withEnv(func(e *runner.Env) { e.Docker.PullDeadline = time.Second }))
	fx.fake.Hang("pull+"+fakedocker.Safe(wsNext), 4*time.Second)
	fx.converge(next(l1, "ws-42"))
	await(t, "the pull failed", func() bool { _, p := fx.d.pulls.PullingSince(wsNext); return !p && fx.pullsOf(wsNext) == 1 })
	o := fx.converge(next(l1, "ws-42"))
	if !o.Failed || !strings.HasPrefix(detail(o), "could not pull "+wsNext+": ") || !strings.Contains(detail(o), "did not answer within 1s") {
		t.Fatalf("%+v %s", o, detail(o))
	}
}

const warm = registry + "workspace:2026.1101.1"

func TestAMissingWarmImageStartsExactlyOnePullAndTheNextEstateIsConvergedWhileItRuns(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.fake.Hang("pull+"+fakedocker.Safe(warm), 3*time.Second)
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	fx.node.seen(l2, "running", 0, "WORKSPACE", h1, mounts(work("ws-43")))
	began := time.Now()
	fx.d.Warm(t.Context(), []string{warm, warm})
	second := workspace(l2, h1)
	second.WorkVolume = str("ws-43")
	fx.apply(protocol.Estate{Leases: []protocol.LeaseEntry{workspace(l1, h1), second}, WarmImages: []string{warm}})
	await(t, "one warm pull", func() bool { return fx.pullsOf(warm) == 1 })
	end := ended(l2)
	end.WorkVolume = str("ws-43")
	fx.d.Warm(t.Context(), []string{warm})
	if o := fx.d.Remove(t.Context(), l2); o.State != protocol.LeaseEnded {
		t.Fatalf("%+v", o)
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("waited %s behind a warm pull", took)
	}
	time.Sleep(300 * time.Millisecond)
	if fx.pullsOf(warm) != 1 || len(fx.runsOf(lease(l1))) != 0 {
		t.Fatal(fx.fake.Joined())
	}
}

func TestALeaseNeverWaitsBehindAWarmPullAndSharesTheOneOfItsOwnImage(t *testing.T) {
	const warm2 = registry + "workspace:2026.1102.1"
	fx := newFixture(t)
	for _, image := range []string{warm, warm2, wsNext} {
		fx.fake.Hang("pull+"+fakedocker.Safe(image), 3*time.Second)
	}
	fx.d.Warm(t.Context(), []string{warm, warm2})
	await(t, "the first warm pull", func() bool { return fx.pullsOf(warm) == 1 })
	time.Sleep(300 * time.Millisecond)
	if fx.pullsOf(warm2) != 0 {
		t.Fatal("warm pulls run one at a time")
	}
	l3 := "0b7c1d2e-3f40-4a5b-8c6d-7e8f90a1b2c3"
	a, b, c := next(l1, "ws-42"), workspace(l2, h1), workspace(l3, h1)
	b.Spec, b.WorkVolume = spec(warm2), str("ws-43")
	c.Spec, c.WorkVolume = spec(warm), str("ws-44")
	sent := time.Now()
	outs := fx.apply(protocol.Estate{Leases: []protocol.LeaseEntry{a, b, c}, WarmImages: []string{warm, warm2}})
	await(t, "the lease pulls", func() bool { return fx.pullsOf(wsNext) == 1 && fx.pullsOf(warm2) == 1 })
	if time.Since(sent) > 2*time.Second {
		t.Fatal("the lease pulls waited for the warm one")
	}
	for id, o := range outs {
		if o.State != protocol.LeaseStarting {
			t.Fatal(id, o)
		}
	}
	if fx.pullsOf(warm) != 1 || fx.pullsOf(warm2) != 1 {
		t.Fatal(fx.fake.Joined())
	}
}

// What the host image cleanup keeps PROTECTED is what the old lease images'
// pass keeps: the estate's images, the sign-in probe image, the node mirror's
// and the runner's own. Java: SystemRunnerDomain.protectedImages.
func TestTheProtectedImagesAreTheImageScopesKeepWithTheMirrorAndTheProbe(t *testing.T) {
	fx := newFixture(t)
	if got := fx.d.ProtectedImages(); len(got) != 0 {
		t.Fatalf("before an estate: %v", got)
	}
	mirror, probe := registry+"node-mirror:2026.1201.1", registry+"signin-probe:2026.1201.1"
	fx.d.OnAck(t.Context(), protocol.Ack{SlotImages: slotImages, ProbeImage: str(probe),
		NodeMirror: &protocol.NodeMirror{Images: true, Image: str(mirror)}})
	if err := fx.d.Estate(t.Context(), protocol.Estate{Leases: []protocol.LeaseEntry{workspace(l1, h1)}}); err != nil {
		t.Fatal(err)
	}
	eq(t, []string{"registry.example/qits-system-runner:1", mirror, probe, wsImage},
		fx.d.ProtectedImages())
}

// The Ack's background work is single-flight: while one runs, only the newest
// of the ones submitted meanwhile waits, and no more than one runs at a time.
func TestTheAcksBackgroundWorkIsCoalesced(t *testing.T) {
	fx := newFixture(t)
	release := make(chan struct{})
	started := make(chan struct{})
	var mu sync.Mutex
	var ran []int
	running, most := 0, 0
	job := func(i int) func(context.Context) {
		return func(context.Context) {
			mu.Lock()
			running++
			most = max(most, running)
			ran = append(ran, i)
			mu.Unlock()
			if i == 0 {
				close(started)
				<-release
			}
			mu.Lock()
			running--
			mu.Unlock()
		}
	}
	fx.d.background(job(0))
	<-started
	for i := 1; i <= 5; i++ {
		fx.d.background(job(i))
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(ran)
		mu.Unlock()
		if n == 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	fx.d.Close()
	mu.Lock()
	defer mu.Unlock()
	eq(t, []int{0, 5}, ran)
	eq(t, 1, most)
}

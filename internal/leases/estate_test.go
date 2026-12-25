package leases

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// EstateReconcileTest's other lease cases: adoption, release steps and the
// preparer, work volumes, the lease network, first-run keys and kvm.

const oldWS = "qits-workspaces-runner-ws-42-0f0e0d0c"

func TestAnAdoptingLeaseRemovesTheRetiredContainerAndMountsItsVolumeAsTheWorkVolume(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.put(&ctr{name: oldWS, id: "old-container-id", status: "running", labels: map[string]string{"qits.workspaces.runner": "0f0e0d0c-old"}})
	fx.fake.Volume(oldWS, map[string]string{"qits.workspaces.runner": "0f0e0d0c-old"})
	adopting := workspace(l1, h1)
	adopting.Adopt = &protocol.Adopt{Container: str(oldWS), Volume: str(oldWS)}
	if o := fx.converge(adopting); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
	calls := fx.fake.Joined()
	stop, rm, create := indexOf(calls, "stop "+oldWS), indexOf(calls, "rm -f "+oldWS), indexOf(calls, "create ")
	if stop < 0 || rm < stop || create < rm {
		t.Fatal(calls)
	}
	run := strings.Join(fx.runsOf(lease(l1))[0], " ")
	if !strings.Contains(run, oldWS+":/workspace") || !strings.Contains(run, "qits.system.runner.mounts="+mounts(oldWS)) {
		t.Fatal(run)
	}
	vols := fx.fake.Volumes()
	if _, ok := vols[work("ws-42")]; ok {
		t.Fatal("no work volume of its own")
	}
	eq(t, map[string]string{"qits.workspaces.runner": "0f0e0d0c-old"}, vols[oldWS])
	if fx.node.get(oldWS) != nil {
		t.Fatal("the retired container goes")
	}
	// the adopted volume is reported as on the node, from the estate's entry
	fx.d.Estate(t.Context(), protocol.Estate{Leases: []protocol.LeaseEntry{adopting}})
	l, _ := fx.d.Look(t.Context())
	eq(t, []string{oldWS}, l.Volumes)
}

func TestAnAdoptOfANameOutsideTheRetiredRunnersPatternsFailsTheLeaseAndTouchesNothing(t *testing.T) {
	fx := newFixture(t)
	fx.node.put(&ctr{name: "postgres", status: "running"})
	adopting := workspace(l1, h1)
	adopting.Adopt = &protocol.Adopt{Container: str("postgres"), Volume: str("pgdata")}
	o := fx.converge(adopting)
	if !o.Failed || detail(o) != "adopt name not allowed" {
		t.Fatalf("%+v %s", o, detail(o))
	}
	if fx.node.get("postgres") == nil || fx.touched("stop", "postgres") || fx.touched("rm", "postgres") || len(fx.runsOf(lease(l1))) > 0 {
		t.Fatal(fx.fake.Joined())
	}
}

func TestAJavaRunnersLeaseContainerIsAdoptedAsItIsAndTheOtherWayRound(t *testing.T) {
	// the Java runner's container carries the same names and labels: it is this runner's lease
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	if o := fx.converge(workspace(l1, h1)); !o.Running || len(fx.runsOf(lease(l1))) != 0 {
		t.Fatalf("%+v", o)
	}
	// and what this runner makes is what the Java runner's LeaseContainers reads
	fx.converge(workspace(l2, h1))
	c := fx.node.get(lease(l2))
	eq(t, map[string]string{"qits.system.runner": target, "qits.system.runner.lease": l2,
		"qits.system.runner.mounts": mounts(work("ws-42")), "qits.system.runner.slot-type": "WORKSPACE",
		"qits.system.runner.spec-hash": h1}, c.labels)
}

func TestAReleaseLeaseRunsItsStepOnTheRequestsVolumeAloneAndMakesNoCiCache(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	if o := fx.converge(release(l1, h1)); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
	run := fx.runsOf(lease(l1))[0]
	eq(t, []string{"create", "--init", "--name", lease(l1)}, run[:4])
	eq(t, leaseNet, run[indexOfArg(run, "--network")+1])
	eq(t, "1001", run[indexOfArg(run, "--user")+1])
	eq(t, "4000m", run[indexOfArg(run, "--memory")+1])
	eq(t, "1g", run[indexOfArg(run, "--shm-size")+1])
	joined := strings.Join(run, " ")
	for _, want := range []string{"--cap-drop=ALL", "--security-opt=no-new-privileges", "qits.system.runner.slot-type=RELEASE",
		"qits.system.runner.mounts=" + releaseMounts(work(rr)), "QITS_RELEASE_STEP=./mvnw -B verify"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("%s: %s", want, joined)
		}
	}
	for _, never := range []string{"--restart", "--memory-swap", "CLAUDE_CONFIG_DIR", "BUILDKIT_HOST"} {
		if strings.Contains(joined, never) {
			t.Fatalf("%s: %s", never, joined)
		}
	}
	var vols []string
	for i, a := range run {
		if a == "-v" {
			vols = append(vols, run[i+1])
		}
	}
	eq(t, []string{work(rr) + ":/workspace", work(rr) + ":/work/" + rr}, vols)
	eq(t, []string{"--entrypoint", "/bin/sh", releaseImage, "-c", slots.StepWrapper}, run[len(run)-5:])
	eq(t, map[string]string{"qits.system.runner": target, "qits.system.runner.work-key": rr}, fx.fake.Volumes()[work(rr)])
	for v := range fx.fake.Volumes() {
		if strings.Contains(v, "-ci-") {
			t.Fatal(v)
		}
	}
}

func TestAFinishedReleaseStepIsReportedExitedWithItsExitCodeAndNeverRunAgain(t *testing.T) {
	fx := newFixture(t)
	fx.node.seen(l1, "exited", 3, "RELEASE", h1, releaseMounts(work(rr)))
	fx.converge(release(l1, h1))
	r := fx.look()[l1]
	if r.State != protocol.LeaseExited || *r.ExitCode != 3 || deref(r.SpecHash) != h1 {
		t.Fatalf("%+v", r)
	}
	if fx.touched("start", lease(l1)) || len(fx.runsOf(lease(l1))) > 0 || fx.touched("rm", lease(l1)) {
		t.Fatal(fx.fake.Joined())
	}
}

func TestTheEstatesWorkVolumesAreMadeLabelledBeforeItsLeasesAndOnlyAPurgeRemovesOne(t *testing.T) {
	fx := newFixture(t)
	fx.fake.Volume(work("ws-42"), map[string]string{"qits.system.runner": target, "qits.system.runner.work-key": "ws-42"})
	fx.apply(protocol.Estate{Purges: []string{work("rel-gone")}, WorkVolumes: []string{"ws-41", "ws-42", "Not_A_Name", "rel-gone"}})
	vols := fx.fake.Volumes()
	eq(t, map[string]string{"qits.system.runner": target, "qits.system.runner.work-key": "ws-41"}, vols[work("ws-41")])
	if _, ok := vols[work("rel-gone")]; ok {
		t.Fatal("never one the estate purges")
	}
	for _, c := range fx.fake.CallsOf("volume") {
		if c[1] == "create" && c[len(c)-1] == work("ws-42") {
			t.Fatal("one already there is not made again")
		}
	}
	for v := range vols {
		if strings.Contains(v, "Not_A_Name") {
			t.Fatal(v)
		}
	}
	l, _ := fx.d.Look(t.Context())
	eq(t, []string{work("ws-41"), work("ws-42")}, l.Volumes)
	fx.apply(protocol.Estate{})
	if _, ok := fx.fake.Volumes()[work("ws-41")]; !ok {
		t.Fatal("only a purge removes a work volume")
	}
}

func preparer(id, hash string) protocol.LeaseEntry {
	return protocol.LeaseEntry{LeaseID: id, SlotType: protocol.SlotRelease, Desired: protocol.DesiredRunning,
		Spec:     &protocol.LeaseSpec{Image: releaseImage, Env: env(), User: str("1001"), Limits: protocol.Limits{Memory: str("1024m")}},
		SpecHash: str(hash), Role: str(protocol.RolePreparer)}
}

func TestAPreparerRunsWithTheWholeReleaseWorkVolumeAndComesBackWhenItDies(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	fx.apply(protocol.Estate{Leases: []protocol.LeaseEntry{preparer(l1, h1)}})
	run := fx.runsOf(lease(l1))[0]
	eq(t, releaseWork+":/work", run[indexOfArg(run, "-v")+1])
	if n := countArg(run, "-v"); n != 1 {
		t.Fatal("the release work volume alone", run)
	}
	eq(t, "unless-stopped", run[indexOfArg(run, "--restart")+1])
	eq(t, "1024m", run[indexOfArg(run, "--memory")+1])
	if indexOfArg(run, "--shm-size") >= 0 {
		t.Fatal("a preparer runs no browser", run)
	}
	eq(t, []string{"--entrypoint", "/bin/sh", releaseImage, "-c", slots.PreparerWrapper}, run[len(run)-5:])
	want := fx.d.volumes.MountsHash(volumesShape(slots.Preparer), releaseWork, nil)
	if !strings.Contains(strings.Join(run, " "), "qits.system.runner.mounts="+want) {
		t.Fatal(run)
	}
	eq(t, map[string]string{"qits.system.runner": target}, fx.fake.Volumes()[releaseWork])
	if !fx.d.releaseWork.Active() {
		t.Fatal("active")
	}
}

func countArg(argv []string, a string) int {
	n := 0
	for _, v := range argv {
		if v == a {
			n++
		}
	}
	return n
}

func TestAPreparerCommandMayNameOnlyAWorkKeyTheEstateHoldsAndDoesNotPurge(t *testing.T) {
	// here: no image of the runner's own to make a directory with
	fx := newFixture(t, withDeps(func(d *Deps) { d.OwnImage = func(context.Context) string { return "" } }))
	fx.node.image(releaseImage)
	fx.node.script("volume-inspect+"+work(rr), 0, work(rr)+"|/var/lib/docker/volumes/w/_data/"+rr+"\n", "")
	fx.node.script("volume-inspect+"+work("rel-plain"), 0, work("rel-plain")+"|\n", "")
	fx.apply(protocol.Estate{Leases: []protocol.LeaseEntry{preparer(l1, h1)}, Purges: []string{work("rel-gone")},
		WorkVolumes: []string{rr, "rel-gone", "bad key", "rel-plain", "rel-unmade"}})
	if !fx.d.holdsReleaseWork(rr) {
		t.Fatal(fx.logs)
	}
	for _, no := range []string{"rel-gone", "rel-other", "bad key", "rel-plain", "rel-unmade"} {
		if fx.d.holdsReleaseWork(no) {
			t.Fatal(no)
		}
	}
}

func TestARequestHeldBeforeTheNodesFirstPreparerIsReachedByIt(t *testing.T) {
	fx := newFixture(t)
	fx.apply(protocol.Estate{WorkVolumes: []string{rr, "ws-42"}})
	vols := fx.fake.Volumes()
	if _, ok := vols[work("ws-42")]; !ok {
		t.Fatal(vols)
	}
	if fx.d.releaseWork.Active() {
		t.Fatal("no preparer yet")
	}
	if _, ok := vols[releaseWork]; !ok {
		t.Fatal("made for the volume to be bound into")
	}
	for _, c := range fx.fake.CallsOf("volume") {
		if c[1] == "create" && c[len(c)-1] == work(rr) && !slices.Contains(c, "o=bind") {
			t.Fatal("never made plain")
		}
	}
	if !fx.d.releaseWork.Made(rr) {
		t.Fatal(fx.logs)
	}
	fx.node.image(releaseImage)
	fx.apply(protocol.Estate{Leases: []protocol.LeaseEntry{preparer(l1, h1)}, WorkVolumes: []string{rr, "ws-42"}})
	if !fx.d.holdsReleaseWork(rr) {
		t.Fatal(fx.logs)
	}
}

func TestARequestBesideAPreparerNeedsTheRunnersOwnImageForItsBoundVolume(t *testing.T) {
	fx := newFixture(t, withDeps(func(d *Deps) { d.OwnImage = func(context.Context) string { return "" } }))
	fx.node.image(releaseImage)
	outs := fx.apply(protocol.Estate{Leases: []protocol.LeaseEntry{preparer(l1, h1), pipeline(l2, h2, "")}})
	o := outs[l2]
	if o.State != protocol.LeaseStarting || o.Failed || !strings.Contains(detail(o), "no image of its own") {
		t.Fatalf("%+v %s", o, detail(o))
	}
	if _, ok := fx.fake.Volumes()[work(rr)]; ok {
		t.Fatal("never made plain beside a preparer")
	}
}

func TestAGitReadOnlyRequestWithoutAPreparerFailsRatherThanRunWithAWritableStore(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	e := pipeline(l1, h1, "")
	e.Memory = nil
	policy := protocol.MountGitReadOnly
	e.Spec.MountPolicy = &policy
	o := fx.converge(e)
	if !o.Failed || !strings.Contains(detail(o), "runs no release preparer") || len(fx.runsOf(lease(l1))) > 0 {
		t.Fatalf("%+v %s", o, detail(o))
	}
}

func TestOnANodeWithoutTheLeaseNetworkItIsMadeBeforeTheCreate(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.script("network-inspect+"+leaseNet, 1, "", "Error: No such network: "+leaseNet)
	if o := fx.converge(workspace(l1, h1)); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
	calls := fx.fake.Joined()
	made := indexOf(calls, "network create --driver bridge --label qits.system.runner=r1 --opt com.docker.network.bridge.enable_icc=false "+leaseNet)
	if made < 0 || made > indexOf(calls, "create ") {
		t.Fatal(calls)
	}
}

func TestALeaseNetworkThatCannotBeMadeFailsTheLeaseWithDockersWordsAndNeverFallsBackToBridge(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.script("network-inspect+"+leaseNet, 1, "", "Error: No such network: "+leaseNet)
	fx.node.script("network-create+"+leaseNet, 1, "", "Error response from daemon: all pools are in use")
	o := fx.converge(workspace(l1, h1))
	if !o.Failed || !strings.Contains(detail(o), "could not create the lease network "+leaseNet) ||
		!strings.Contains(detail(o), "all pools are in use") || len(fx.runsOf(lease(l1))) > 0 {
		t.Fatalf("%+v %s", o, detail(o))
	}
}

func TestALeaseNetworkDockerCannotSayAboutKeepsTheLeaseWaitingWithDockersWords(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.script("network-inspect+"+leaseNet, 1, "", "Cannot connect to the Docker daemon at unix:///x")
	o := fx.converge(workspace(l2, h1))
	if o.State != protocol.LeaseStarting || !o.Silent || !strings.Contains(detail(o), "docker could not say whether "+leaseNet+" exists") ||
		!strings.Contains(detail(o), "Cannot connect to the Docker daemon") || len(fx.runsOf(lease(l2))) > 0 {
		t.Fatalf("%+v %s", o, detail(o))
	}
	for _, c := range fx.fake.CallsOf("network") {
		if c[1] == "create" {
			t.Fatal(c)
		}
	}
}

type firstRun struct {
	mu     sync.Mutex
	images []string
	fail   bool
}

func (f *firstRun) EnsureFirstRun(_ context.Context, _ docker.ContainersDriver, image string) runner.DockerResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.images = append(f.images, image)
	if f.fail {
		return runner.DockerResult{ExitCode: 1, Stderr: "qits-first-run: the first-run keys are still missing"}
	}
	return runner.DockerResult{}
}

func TestAWorkspaceAndADeskLeaseHaveTheFirstRunKeysMadeSureOfBeforeTheyRunInTheProbeImage(t *testing.T) {
	keys := &firstRun{}
	fx := newFixture(t, withDeps(func(d *Deps) { d.FirstRun = keys }))
	fx.node.image(wsImage)
	fx.d.OnAck(t.Context(), protocol.Ack{SlotImages: slotImages, ProbeImage: str(wsImage)})
	fx.converge(workspace(l1, h1))
	fx.converge(workspace(l2, h1))
	eq(t, []string{wsImage, wsImage}, keys.images)
}

func TestAFirstRunMergeThatFailsNeverFailsTheLease(t *testing.T) {
	keys := &firstRun{fail: true}
	fx := newFixture(t, withDeps(func(d *Deps) { d.FirstRun = keys }))
	fx.node.image(wsImage)
	if o := fx.converge(workspace(l1, h1)); !o.Running || !strings.Contains(fx.logs.String(), "could not write claude's first-run keys") {
		t.Fatalf("%+v", o)
	}
}

func TestAnImageBuildLeaseNeverRunsTheFirstRunKeysAndJoinsTheBuildPlane(t *testing.T) {
	keys := &firstRun{}
	p := &plane{present: true}
	fx := newFixture(t, withDeps(func(d *Deps) { d.FirstRun = keys }), withPlane(p))
	fx.node.image(releaseImage)
	if o := fx.converge(imageBuild(l1, h1)); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
	if len(keys.images) != 0 {
		t.Fatal(keys.images)
	}
	eq(t, []string{lease(l1)}, p.connected)
	run := strings.Join(fx.runsOf(lease(l1))[0], " ")
	if !strings.Contains(run, "BUILDKIT_HOST=tcp://buildkitd:1234") || countArg(fx.runsOf(lease(l1))[0], "-v") != 0 {
		t.Fatal(run)
	}
}

func TestAnImageBuildLeaseWhoseBuildPlaneCannotStartFailsAndRunsNothing(t *testing.T) {
	fx := newFixture(t, withPlane(&plane{present: true, up: "buildkitd exited 1"}))
	fx.node.image(releaseImage)
	o := fx.converge(imageBuild(l1, h1))
	if !o.Failed || !strings.Contains(detail(o), "the build plane is not up") || len(fx.runsOf(lease(l1))) > 0 {
		t.Fatalf("%+v %s", o, detail(o))
	}
}

func TestAnImageBuildLeaseOnARunnerWithoutABuildPlaneFails(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	if o := fx.converge(imageBuild(l1, h1)); !o.Failed {
		t.Fatalf("%+v", o)
	}
}

func kvmWorkspace(id, hash string) protocol.LeaseEntry {
	e := workspace(id, hash)
	e.Spec.Requires = []string{protocol.RequiresKVM}
	return e
}

func TestALeaseThatRequiresKvmGetsTheDeviceAndItsGroup(t *testing.T) {
	fx := newFixture(t, withDeps(func(d *Deps) {
		d.KVM = func() *slots.KVMDevice { return &slots.KVMDevice{Path: "/dev/kvm", GID: 994} }
	}))
	fx.node.image(wsImage)
	fx.converge(kvmWorkspace(l1, h1))
	fx.converge(workspace(l2, h2))
	run := fx.runsOf(lease(l1))[0]
	eq(t, "/dev/kvm", run[indexOfArg(run, "--device")+1])
	eq(t, "994", run[indexOfArg(run, "--group-add")+1])
	plain := fx.runsOf(lease(l2))[0]
	if indexOfArg(plain, "--device") >= 0 || indexOfArg(plain, "--group-add") >= 0 {
		t.Fatal(plain)
	}
}

func TestALeaseThatRequiresKvmOnANodeWithoutItFailsAndNoContainerIsMade(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	o := fx.converge(kvmWorkspace(l1, h1))
	if !o.Failed || !strings.Contains(detail(o), "kvm") || len(fx.runsOf(lease(l1))) > 0 {
		t.Fatalf("%+v %s", o, detail(o))
	}
}

// The brief's must: a 47 s volume create on one lease never delays another
// lease's convergence, memory change, exec, report or teardown.
func TestASlowVolumeCreateOfOneLeaseDelaysNoOtherLease(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage, releaseImage)
	fx.runningRelease(l2, twoG)
	slow := workspace(l1, h1)
	slow.WorkVolume = str("ws-slow")
	fx.fake.Hang("volume-create+"+fakedocker.Safe(work("ws-slow")), 3*time.Second)
	done := make(chan Outcome, 1)
	go func() { done <- fx.converge(slow) }()
	await(t, "the slow create began", func() bool {
		for _, c := range fx.fake.CallsOf("volume") {
			if c[1] == "create" && c[len(c)-1] == work("ws-slow") {
				return true
			}
		}
		return false
	})
	began := time.Now()
	other := workspace("other", h2)
	other.WorkVolume = str("ws-other")
	if o := fx.converge(other); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
	fx.converge(granted(l2, "2048m", 3))
	if _, err := fx.d.Look(t.Context()); err != nil {
		t.Fatal(err)
	}
	if o := fx.d.Remove(t.Context(), "other"); o.State != protocol.LeaseEnded {
		t.Fatalf("%+v", o)
	}
	fx.d.Exec(t.Context(), protocol.Exec{RequestID: "q1", LeaseID: l2, Op: protocol.ExecStates})
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("the other leases took %s behind one volume create", took)
	}
	select {
	case <-done:
		t.Fatal("the slow create is still under way")
	default:
	}
	if o := <-done; !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
}

func volumesShape(p *slots.Policy) volumes.Shape {
	return volumes.Shape{Type: p.Type, Preparer: p.Preparer(), AgentVolumes: p.AgentVolumes(), WorkVolume: p.WorkVolume}
}

package leases

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// EstateReconcileTest's qits-4383 cases: a docker that does not answer fails no lease.

func TestARunningLeaseOfTheSameSpecIsLeftAloneAndReportedRunning(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	running, _ := fx.d.Running(t.Context())
	eq(t, []string{l1}, running)
	if o := fx.converge(workspace(l1, h1)); !o.Running {
		t.Fatalf("%+v", o)
	}
	r := fx.look()[l1]
	eq(t, protocol.LeaseReport{LeaseID: l1, State: protocol.LeaseRunning, SpecHash: str(h1), Resolvers: nil}, protocol.LeaseReport{LeaseID: r.LeaseID, State: r.State, SpecHash: r.SpecHash})
	for _, verb := range []string{"create", "start", "stop", "rm"} {
		if fx.touched(verb, lease(l1)) {
			t.Fatal(fx.fake.Joined())
		}
	}
}

func TestAnExitedLeaseIsReportedWithItsExitCodeAndNeverRestarted(t *testing.T) {
	fx := newFixture(t)
	fx.node.seen(l1, "exited", 137, "WORKSPACE", h1, mounts(work("ws-42")))
	if o := fx.converge(workspace(l1, h1)); o.Running || o.Failed {
		t.Fatalf("%+v", o)
	}
	r := fx.look()[l1]
	if r.State != protocol.LeaseExited || r.ExitCode == nil || *r.ExitCode != 137 {
		t.Fatalf("%+v", r)
	}
	if fx.touched("start", lease(l1)) || fx.touched("create", lease(l1)) {
		t.Fatal("its token may be gone; the owner ends it")
	}
}

func TestALeaseOfAnotherSpecHashIsStoppedRemovedAndRunAgainKeepingItsWorkVolume(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.seen(l1, "running", 0, "WORKSPACE", "an-older-hash", mounts(work("ws-42")))
	labels := map[string]string{"qits.system.runner": target, "qits.system.runner.work-key": "ws-42"}
	fx.fake.Volume(work("ws-42"), labels)
	if o := fx.converge(workspace(l1, h1)); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
	calls := fx.fake.Joined()
	stop := indexOf(calls, "stop "+lease(l1))
	rm := indexOf(calls, "rm -f "+lease(l1))
	create := indexOf(calls, "create ")
	if stop < 0 || rm < stop || create < rm {
		t.Fatal(calls)
	}
	if !strings.Contains(strings.Join(fx.runsOf(lease(l1))[0], " "), "qits.system.runner.spec-hash="+h1) {
		t.Fatal(fx.runsOf(lease(l1)))
	}
	eq(t, labels, fx.fake.Volumes()[work("ws-42")])
}

func indexOf(calls []string, prefix string) int {
	for i, c := range calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

func TestAnEndedLeaseIsStoppedAndRemovedItsWorkVolumeKeptAndReportedEnded(t *testing.T) {
	fx := newFixture(t)
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	fx.fake.Volume(work("ws-42"), map[string]string{"qits.system.runner": target, "qits.system.runner.work-key": "ws-42"})
	o := fx.converge(protocol.LeaseEntry{LeaseID: l1, SlotType: protocol.SlotWorkspace, Desired: protocol.DesiredEnded,
		WorkVolume: str("ws-42")})
	if o.State != protocol.LeaseEnded || o.Running {
		t.Fatalf("%+v", o)
	}
	calls := fx.fake.Joined()
	if indexOf(calls, "stop "+lease(l1)) > indexOf(calls, "rm -f "+lease(l1)) {
		t.Fatal(calls)
	}
	l, _ := fx.d.Look(t.Context())
	eq(t, []string{work("ws-42")}, l.Volumes)
	if _, ok := fx.look()[l1]; ok {
		t.Fatal("gone")
	}
}

func TestAContainerDockerDoesNotAnswerForNeitherHoldsTheReportUpNorIsTakenForGone(t *testing.T) {
	fx := newFixture(t, withDeadline(300*time.Millisecond))
	fx.node.image(wsImage)
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	fx.node.seen(l2, "running", 0, "WORKSPACE", h1, mounts(work("ws-2")))
	two := workspace(l2, h1)
	two.WorkVolume = str("ws-2")
	fx.look()
	fx.fake.Hang("inspect+"+fakedocker.Safe(lease(l1)), time.Minute)
	fx.fake.Hang("inspect+"+fakedocker.Safe("c-"+l1), time.Minute)
	fx.node.get(lease(l2)).status, fx.node.get(lease(l2)).exitCode = "exited", 3
	r := fx.look()
	if r[l2].State != protocol.LeaseExited || r[l1].State != protocol.LeaseRunning || r[l1].MemoryLimitBytes != nil {
		t.Fatalf("%+v", r)
	}
	o := fx.converge(workspace(l1, h1))
	if !o.Running || !o.Silent {
		t.Fatalf("%+v", o)
	}
	if !strings.Contains(fx.logs.String(), "as running, as last seen") {
		t.Fatal(fx.logs)
	}
	// its end is asked for: it goes without that answer, and is not reported ended before
	fx.node.script("rm+"+fakedocker.Safe(lease(l1)), 1, "", noDocker)
	o = fx.converge(ended(l1))
	if o.State != protocol.LeaseStarting || !o.Silent || !strings.Contains(fx.logs.String(), "tries lease "+l1) {
		t.Fatalf("%+v", o)
	}
	fx.node.unscript("rm+" + fakedocker.Safe(lease(l1)))
	if o = fx.converge(ended(l1)); o.State != protocol.LeaseEnded {
		t.Fatalf("%+v %s", o, detail(o))
	}
	if fx.node.get(lease(l1)) != nil {
		t.Fatal("removed")
	}
}

func TestAContainerNeverReadIsReportedAsDockerListsIt(t *testing.T) {
	fx := newFixture(t, withDeadline(200*time.Millisecond))
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	fx.fake.Hang("inspect+"+fakedocker.Safe("c-"+l1), time.Minute)
	for i := 0; i < 2; i++ {
		r := fx.look()[l1]
		eq(t, protocol.LeaseReport{LeaseID: l1, State: protocol.LeaseRunning}, r)
	}
	running, _ := fx.d.Running(t.Context())
	eq(t, []string{l1}, running)
	for _, verb := range []string{"create", "stop", "rm"} {
		if fx.touched(verb, lease(l1)) {
			t.Fatal(fx.fake.Joined())
		}
	}
}

func TestARestartWhileDockerAnswersNothingFailsNoRunningLease(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	fx.node.script("ps", 1, "", noDocker)
	fx.node.script("inspect+"+fakedocker.Safe(lease(l1)), 1, "", noDocker)
	if _, err := fx.d.Look(t.Context()); err == nil {
		t.Fatal("no report while docker lists nothing")
	}
	o := fx.converge(workspace(l1, h1))
	if o.Failed || !o.Silent || o.State != protocol.LeaseStarting {
		t.Fatalf("%+v", o)
	}
	fx.node.unscript("ps")
	fx.node.unscript("inspect+" + fakedocker.Safe(lease(l1)))
	if fx.look()[l1].State != protocol.LeaseRunning {
		t.Fatal(fx.look())
	}
	if o = fx.converge(workspace(l1, h1)); !o.Running {
		t.Fatalf("%+v", o)
	}
	if fx.touched("rm", lease(l1)) || fx.node.get(lease(l1)) == nil {
		t.Fatal(fx.fake.Joined())
	}
}

func TestAContainerDockerListsAsRunningIsNotFailedBecauseItWasLastReadAsCreated(t *testing.T) {
	fx := newFixture(t, withDeadline(200*time.Millisecond))
	fx.node.seen(l1, "created", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	if fx.look()[l1].State != protocol.LeaseStarting {
		t.Fatal(fx.look())
	}
	fx.fake.Hang("inspect+"+fakedocker.Safe("c-"+l1), time.Minute)
	fx.fake.Hang("inspect+"+fakedocker.Safe(lease(l1)), time.Minute)
	fx.node.get(lease(l1)).status = "running"
	if fx.look()[l1].State != protocol.LeaseRunning {
		t.Fatal(fx.look())
	}
	o := fx.converge(workspace(l1, h1))
	if !o.Running || !o.Silent || !strings.Contains(fx.logs.String(), "as running, as last seen") {
		t.Fatalf("%+v %s", o, fx.logs)
	}
	if fx.touched("rm", lease(l1)) {
		t.Fatal(fx.fake.Joined())
	}
}

func TestASilentVolumeInspectLeavesARunningLeaseAlone(t *testing.T) {
	fx := newFixture(t, withEnv(func(e *runner.Env) { e.Runner.Volumes.Credential = "ext-dot-claude" }))
	fx.node.script("volume-inspect+ext-dot-claude", 1, "", noDocker)
	fx.node.seen(l1, "running", 0, "WORKSPACE", "an-older-hash", mounts(work("ws-42")))
	for i := 0; i < 2; i++ {
		o := fx.converge(workspace(l1, h1))
		if o.Failed || !o.Silent {
			t.Fatalf("%+v", o)
		}
	}
	if fx.look()[l1].State != protocol.LeaseRunning || fx.touched("stop", lease(l1)) || fx.touched("rm", lease(l1)) {
		t.Fatal(fx.fake.Joined())
	}
}

func TestASilentRemovalOfAReplacedContainerIsNeitherAFailureNorTheLeasesExit(t *testing.T) {
	fx := newFixture(t, withDeadline(200*time.Millisecond))
	fx.node.image(wsImage)
	fx.node.seen(l1, "running", 0, "WORKSPACE", "an-older-hash", mounts(work("ws-42")))
	fx.fake.Hang("rm+"+fakedocker.Safe(lease(l1)), time.Minute)
	o := fx.converge(workspace(l1, h1))
	if o.State != protocol.LeaseStarting || !strings.Contains(detail(o), "docker rm did not answer within") {
		t.Fatalf("%+v %s", o, detail(o))
	}
	// stopped, not yet removed: the lease's exit is not the container's
	if r := fx.look()[l1]; r.State != protocol.LeaseStarting {
		t.Fatalf("%+v", r)
	}
	if len(fx.runsOf(lease(l1))) != 0 {
		t.Fatal("not made again while the old one may be there")
	}
	fx.fake.Hang("rm+"+fakedocker.Safe(lease(l1)), 0)
	if o = fx.converge(workspace(l1, h1)); !o.Running || len(fx.runsOf(lease(l1))) != 1 {
		t.Fatalf("%+v %s", o, detail(o))
	}
}

func TestAContainerMadeAfterTheDeadlineIsStartedAndNotMadeAgain(t *testing.T) {
	fx := newFixture(t, withDeadline(200*time.Millisecond))
	fx.node.image(wsImage)
	fx.fake.Hang("create+"+fakedocker.Safe(wsImage), time.Minute)
	o := fx.converge(workspace(l1, h1))
	if o.State != protocol.LeaseStarting || !strings.Contains(detail(o), "docker could not run") || fx.touched("rm", lease(l1)) {
		t.Fatalf("%+v %s", o, detail(o))
	}
	// still being made: its name is taken, which is no refusal either
	fx.fake.Hang("create+"+fakedocker.Safe(wsImage), 0)
	fx.node.script("create+"+fakedocker.Safe(wsImage), 1, "", "Error response from daemon: Conflict. The container name \"/"+lease(l1)+"\" is already in use by container \"c1\".")
	o = fx.converge(workspace(l1, h1))
	if o.Failed || !strings.Contains(detail(o), "in use") {
		t.Fatalf("%+v %s", o, detail(o))
	}
	fx.node.unscript("create+" + fakedocker.Safe(wsImage))
	fx.node.seen(l1, "created", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	o = fx.converge(workspace(l1, h1))
	if !o.Running || !fx.has("start", lease(l1)) || len(fx.runsOf(lease(l1))) != 2 || fx.touched("rm", lease(l1)) {
		t.Fatalf("%+v %s %v", o, detail(o), fx.fake.Joined())
	}
}

func TestALeaseDockerDoesNotMakeForHalfAnHourFails(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.script("create+"+fakedocker.Safe(wsImage), 1, "", noDocker)
	if o := fx.converge(workspace(l1, h1)); o.Failed || o.Detail == nil {
		t.Fatalf("%+v", o)
	}
	fx.clock.add(SilentMax - time.Minute)
	if o := fx.converge(workspace(l1, h1)); o.Failed {
		t.Fatalf("%+v", o)
	}
	fx.clock.add(2 * time.Minute)
	o := fx.converge(workspace(l1, h1))
	if !o.Failed || !strings.Contains(detail(o), "within 30 min") {
		t.Fatalf("%+v %s", o, detail(o))
	}
}

func TestAContainerAnotherRunnerMadeAndNeverStartedIsMadeAgain(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.seen(l1, "created", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	if o := fx.converge(workspace(l1, h1)); o.Detail == nil || fx.touched("rm", lease(l1)) {
		t.Fatalf("the other runner may just be starting it: %+v", o)
	}
	fx.clock.add(11 * time.Second)
	if o := fx.converge(workspace(l1, h1)); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
	calls := fx.fake.Joined()
	if indexOf(calls, "rm -f "+lease(l1)) > indexOf(calls, "create ") {
		t.Fatal(calls)
	}
}

func TestAFinishedImageBuildIsNotReportedBeforeDockerGaveItsDigest(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	fx := newFixture(t, withPlane(&plane{present: true}))
	fx.node.seen(l1, "exited", 0, "IMAGE_BUILD", h1, noVolumeMounts())
	fx.node.script("logs+"+fakedocker.Safe("c-"+l1), 1, "", noDocker)
	fx.apply(protocol.Estate{Leases: []protocol.LeaseEntry{imageBuild(l1, h1)}})
	if r := fx.look()[l1]; r.State != protocol.LeaseRunning {
		t.Fatalf("%+v", r)
	}
	fx.node.unscript("logs+" + fakedocker.Safe("c-"+l1))
	fx.node.logs["c-"+l1] = protocol.ImageDigestPrefix + digest
	r := fx.look()[l1]
	if r.State != protocol.LeaseExited || deref(r.Digest) != digest {
		t.Fatalf("%+v", r)
	}
}

func TestANeverStartedContainerWhoseRemovalIsSlowIsNotReportedAsExited(t *testing.T) {
	fx := newFixture(t, withDeadline(200*time.Millisecond))
	fx.node.image(wsImage)
	fx.node.seen(l1, "created", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	fx.fake.Hang("rm+"+fakedocker.Safe(lease(l1)), time.Minute)
	fx.converge(workspace(l1, h1))
	fx.clock.add(11 * time.Second)
	o := fx.converge(workspace(l1, h1))
	if o.State != protocol.LeaseStarting || !strings.Contains(detail(o), "docker rm did not answer within") {
		t.Fatalf("%+v %s", o, detail(o))
	}
	fx.node.get(lease(l1)).status = "removing"
	if r := fx.look()[l1]; r.State != protocol.LeaseStarting {
		t.Fatalf("%+v", r)
	}
	fx.fake.Hang("rm+"+fakedocker.Safe(lease(l1)), 0)
	fx.node.script("rm+"+fakedocker.Safe(lease(l1)), 1, "", "Error response from daemon: removal of container c1 is already in progress")
	if o = fx.converge(workspace(l1, h1)); o.Failed || !strings.Contains(detail(o), "already in progress") {
		t.Fatalf("%+v %s", o, detail(o))
	}
	if len(fx.runsOf(lease(l1))) != 0 {
		t.Fatal("not made yet")
	}
	fx.node.unscript("rm+" + fakedocker.Safe(lease(l1)))
	if o = fx.converge(workspace(l1, h1)); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
}

func TestADeadContainerIsNoFinishedBuildAndFailsTheLeaseOnlyAfterHalfAnHour(t *testing.T) {
	fx := newFixture(t, withPlane(&plane{present: true}))
	fx.node.seen(l1, "dead", 0, "IMAGE_BUILD", h1, noVolumeMounts())
	fx.node.script("rm+"+fakedocker.Safe(lease(l1)), 1, "", "Error response from daemon: unable to remove filesystem: device or resource busy")
	o := fx.converge(imageBuild(l1, h1))
	if o.State != protocol.LeaseStarting || !strings.Contains(detail(o), "resource busy") {
		t.Fatalf("%+v %s", o, detail(o))
	}
	if r := fx.look()[l1]; r.State == protocol.LeaseExited {
		t.Fatalf("%+v", r)
	}
	fx.clock.add(SilentMax + time.Minute)
	if o = fx.converge(imageBuild(l1, h1)); !o.Failed {
		t.Fatalf("%+v %s", o, detail(o))
	}
}

func TestAStartAnOverloadedDockerGaveUpOnIsTriedAgain(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.script("start+"+fakedocker.Safe(lease(l1)), 1, "", "Error response from daemon: failed to create task for container: failed to create shim task: context deadline exceeded: unknown\nfailed to start containers: x")
	o := fx.converge(workspace(l1, h1))
	if o.State != protocol.LeaseStarting || !strings.Contains(detail(o), "deadline exceeded") {
		t.Fatalf("%+v %s", o, detail(o))
	}
	fx.node.script("start+"+fakedocker.Safe(lease(l1)), 1, "", "Error response from daemon: container is marked for removal and cannot be started")
	if o = fx.converge(workspace(l1, h1)); o.Failed || !strings.Contains(detail(o), "marked for removal") {
		t.Fatalf("%+v %s", o, detail(o))
	}
	fx.node.unscript("start+" + fakedocker.Safe(lease(l1)))
	if o = fx.converge(workspace(l1, h1)); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
}

func TestARunningContainerDockerCannotRemoveIsNeverFailed(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.seen(l1, "running", 0, "WORKSPACE", "an-older-hash", mounts(work("ws-42")))
	fx.node.script("stop+"+fakedocker.Safe(lease(l1)), 1, "", "Error response from daemon: cannot stop container")
	fx.node.script("rm+"+fakedocker.Safe(lease(l1)), 1, "", "Error response from daemon: cannot remove container \"x\": permission denied")
	fx.converge(workspace(l1, h1))
	fx.clock.add(SilentMax + time.Minute)
	if o := fx.converge(workspace(l1, h1)); o.Failed {
		t.Fatalf("%+v %s", o, detail(o))
	}
	if fx.node.get(lease(l1)) == nil || fx.look()[l1].State != protocol.LeaseRunning {
		t.Fatal(fx.fake.Joined())
	}
}

func TestAPullThatLostDockerIsTriedAgainForHalfAnHour(t *testing.T) {
	fx := newFixture(t)
	entry := workspace(l1, h1)
	entry.Spec.Image = wsNext
	fx.node.script("pull+"+fakedocker.Safe(wsNext), 1, "", noDocker)
	fx.converge(entry)
	await(t, "the pull failed", func() bool { _, p := fx.d.pulls.PullingSince(wsNext); return !p && len(fx.fake.CallsOf("pull")) == 1 })
	o := fx.converge(entry)
	if o.State != protocol.LeaseStarting || !strings.Contains(detail(o), "Cannot connect to the Docker daemon") {
		t.Fatalf("%+v %s", o, detail(o))
	}
	fx.fake.Hang("pull+"+fakedocker.Safe(wsNext), time.Minute)
	fx.clock.add(SilentMax - 10*time.Minute)
	fx.d.Estate(t.Context(), protocol.Estate{Leases: []protocol.LeaseEntry{entry}})
	o = fx.converge(entry)
	if o.State != protocol.LeaseStarting || !strings.HasPrefix(detail(o), "pulling ") || o.Failed {
		t.Fatalf("%+v %s", o, detail(o))
	}
	// the second pull is at docker, hanging there, while the half hour runs out;
	// ending the hang lets it answer (the fake releases a call already waiting)
	await(t, "the second pull reached docker", func() bool { return len(fx.fake.CallsOf("pull")) == 2 })
	fx.clock.add(11 * time.Minute)
	fx.fake.Hang("pull+"+fakedocker.Safe(wsNext), 0)
	await(t, "the second pull ended", func() bool { _, p := fx.d.pulls.PullingSince(wsNext); return !p })
	o = fx.converge(entry)
	if !o.Failed || !strings.Contains(detail(o), "within 30 min") {
		t.Fatalf("%+v %s", o, detail(o))
	}
}

func TestABuildWhoseLogDockerDoesNotGiveHoldsUpNoOtherAndFailsAfterHalfAnHour(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	other := "6ca0e7e9-7dd8-4128-bbdd-58aa40d9b397"
	fx := newFixture(t, withPlane(&plane{present: true}))
	for _, id := range []string{l1, l2, other} {
		fx.node.seen(id, "exited", 0, "IMAGE_BUILD", h1, noVolumeMounts())
		fx.node.script("logs+"+fakedocker.Safe("c-"+id), 1, "", noDocker)
	}
	fx.node.unscript("logs+" + fakedocker.Safe("c-"+other))
	fx.node.logs["c-"+other] = protocol.ImageDigestPrefix + digest
	fx.d.Estate(t.Context(), protocol.Estate{Leases: []protocol.LeaseEntry{imageBuild(l1, h1), imageBuild(l2, h1), imageBuild(other, h1)}})
	await(t, "the readable build ended", func() bool { return fx.look()[other].State == protocol.LeaseExited })
	r := fx.look()
	if r[l1].State != protocol.LeaseRunning || r[l2].State != protocol.LeaseRunning {
		t.Fatalf("%+v", r)
	}
	if !fx.touched("logs", "c-"+l1) || !fx.touched("logs", "c-"+l2) {
		t.Fatal(fx.fake.Joined())
	}
	fx.clock.add(SilentMax + time.Minute)
	fx.look()
	r = fx.look()
	if r[l1].State != protocol.LeaseFailed || r[l2].State != protocol.LeaseFailed || r[l1].ExitCode != nil ||
		!strings.Contains(deref(r[l1].Detail), "digest") || r[other].State != protocol.LeaseExited {
		t.Fatalf("%+v", r)
	}
}

func TestAPushWithoutADigestIsNoBuiltImageButABuildThatPushesNothingEnds(t *testing.T) {
	fx := newFixture(t, withPlane(&plane{present: true}))
	push := imageBuild(l1, h1)
	check := imageBuild(l2, h1)
	check.ImageBuild = &protocol.ImageBuild{Context: str("."), DockerfileDir: str("docker"), Dockerfile: str("Dockerfile"), Target: str("check")}
	for _, id := range []string{l1, l2} {
		fx.node.seen(id, "exited", 0, "IMAGE_BUILD", h1, noVolumeMounts())
		fx.node.logs["c-"+id] = "#9 DONE 1.2s\n"
	}
	fx.d.Estate(t.Context(), protocol.Estate{Leases: []protocol.LeaseEntry{push, check}})
	r := fx.look()
	if r[l2].State != protocol.LeaseExited || *r[l2].ExitCode != 0 || r[l1].State != protocol.LeaseRunning {
		t.Fatalf("%+v", r)
	}
	fx.clock.add(SilentMax + time.Minute)
	if r = fx.look(); r[l1].State != protocol.LeaseFailed {
		t.Fatalf("%+v", r)
	}
}

func TestAContainerStartedLateHasTheMemoryGrantedMeanwhile(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	fx.node.script("create", 1, "", noDocker)
	if o := fx.converge(pipeline(l1, h1, "1g")); o.Failed || !strings.Contains(detail(o), "Cannot connect") {
		t.Fatalf("%+v %s", o, detail(o))
	}
	fx.node.unscript("create")
	c := fx.node.seen(l1, "created", 0, "RELEASE", h1, releaseMounts(work(rr)))
	c.memory = 1 << 30
	if o := fx.converge(pipeline(l1, h1, "2048m")); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
	calls := fx.fake.Joined()
	update := "update --memory 2147483648 --memory-swap 4294967296 " + lease(l1)
	if indexOf(calls, "start "+lease(l1)) < 0 || indexOf(calls, "start "+lease(l1)) > indexOf(calls, update) {
		t.Fatal(calls)
	}
}

func TestARequestsVolumeIsNotMadePlainWhileDockerDoesNotSay(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	fx.node.script("volume-inspect+"+releaseWork, 1, "", noDocker)
	o := fx.converge(release(l1, h1))
	if o.State != protocol.LeaseStarting || o.Detail == nil {
		t.Fatalf("%+v", o)
	}
	if _, made := fx.fake.Volumes()[work(rr)]; made {
		t.Fatal(fx.fake.Volumes())
	}
}

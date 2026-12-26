package nodemirror_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// Ported from NodeMirrorPlaneTest: the routing files, the reachability probe,
// what RELEASE leases get, and when release commands wait.
//
// qits-4386 deviations, deliberate and not bugs:
//   - the probe is Options.Probe (HTTP from the runner's own process), not a
//     `docker run --rm --network <lease network> wget`: Java's probe argv and
//     probes() become the fake probe's recorded urls;
//   - a probe that timed out while the mirror's health says healthy is taken
//     as reached unless the last real answer for that build and gateway was a
//     refusal;
//   - every helper gets a unique name <base>-<suffix> and the owner label; a
//     timed-out one is removed in the background by docker rm -f; there is no
//     "is already in use" retry.

func (f *fixture) writerArgv(name, env, content, script, arg0 string) []string {
	return []string{"run", "--rm", "--name", name, "--label", "qits.system.runner=r1", "--network", "none",
		"-v", nodeGitVol + ":/node-git", "-e", env + "=" + content, "--entrypoint", "/bin/sh", runnerImg,
		"-c", script, arg0}
}

func kvMap(kvs []nodemirror.KV) map[string]string {
	m := map[string]string{}
	for _, kv := range kvs {
		m[kv.Key] = kv.Value
	}
	return m
}

// --- the routing file ---------------------------------------------------------------------------

func TestAHealthyMirrorRoutesTheLeasesGitReadsThroughItAndPushesToGithost(t *testing.T) {
	f := newFixture(t)
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")

	f.on(on())

	eq(t, routing, written(t, f.a.Written()))
	eq(t, routing, f.lastWritten())
	w := f.writes()
	write := w[len(w)-1]
	name := nameOf(write)
	truth(t, strings.HasPrefix(name, writerBase+"-"), name)
	// qits-4386: a name of its own and the owner label, where the Java named it writerBase alone
	eq(t, f.writerArgv(name, "QITS_NODE_GITCONFIG", routing, nodemirror.GitRouting.Script, "qits-node-gitconfig"), write)
	truth(t, strings.Contains(nodemirror.GitRouting.Script, "chmod 0644"))
	eq(t, map[string]string{"qits.system.runner": target}, f.fake.Volumes()[nodeGitVol])
}

// qits-3986: the git state volume's root is made 0755 before the git routing names the mirror,
// once per mirror container and process.
func TestTheGitStateVolumeIsMadeReadableBeforeTheGitRoutingOncePerMirrorContainer(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, nil)
	stamp := f.stamp(on(), gateway)
	f.mirrorIs(stamp, "running", "healthy")

	f.on(on())

	opens := f.opens()
	eq(t, 1, len(opens), opens)
	name := nameOf(opens[0])
	truth(t, strings.HasPrefix(name, writerBase+"-"), name)
	eq(t, []string{"run", "--rm", "--name", name, "--label", "qits.system.runner=r1", "--network", "none",
		"-v", stateVol + ":/state", "--entrypoint", "/bin/sh", runnerImg, "-c", "chmod 0755 /state\n",
		"qits-node-git-open"}, opens[0])
	runs := f.fake.CallsOf("run")
	truth(t, indexOf(runs, is(opens[0]...)) < indexOf(runs, is(f.writes()[0]...)),
		"opened before the routing names the mirror: ", runs)
	// the first write (an empty file) comes before the open only when there is no routing; here
	// the first write is the routing itself
	eq(t, routing, envOf(f.writes()[0], nodemirror.ContentEnv))

	f.on(on())
	eq(t, 1, len(f.opens()), "once per mirror container")

	f.mirrorAbsent()
	f.on(on())
	f.mirrorIs(stamp, "running", "healthy")
	f.on(on())
	eq(t, 2, len(f.opens()), "again for a new mirror container")
}

func TestAStateVolumeThatCannotBeOpenedStillRoutesAndIsTriedAgain(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, nil)
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
	f.fake.AnswerFor("run", nodemirror.OpenerArg0, 125, "", "docker: no space left on device")

	f.on(on())
	eq(t, routing, written(t, f.a.Written()), "the routing goes on regardless")

	f.fake.AnswerFor("run", nodemirror.OpenerArg0, 0, "", "")
	f.on(on())
	eq(t, 2, len(f.opens()), "tried again at the next look")
	f.on(on())
	eq(t, 2, len(f.opens()))
}

// qits-3986: a release command waits while a part the mirror runs is not routed yet, never while
// the mirror is off or refused.
func TestAReleaseCommandWaitsExactlyWhileAPartTheMirrorRunsIsNotRouted(t *testing.T) {
	f := newFixture(t)
	o, g, b := off(), on(), both()
	eq(t, "", f.a.ReleaseWaitsFor(nil), "no Ack yet: nothing to wait for")
	eq(t, "", f.a.ReleaseWaitsFor(&o), "off: the platform's")
	gitWaits := f.a.ReleaseWaitsFor(&g)
	truth(t, strings.Contains(gitWaits, "node mirror") && strings.Contains(gitWaits, "git"), gitWaits)
	bw := f.a.ReleaseWaitsFor(&b)
	truth(t, strings.Contains(bw, "artifacts, git"), bw)

	stamp := f.stamp(both(), gateway)
	f.mirrorIs(stamp, "running", "healthy")
	f.probe.answer(readyArtifacts, answered503)
	f.on(both())
	arts := f.a.ReleaseWaitsFor(&b)
	truth(t, strings.Contains(arts, "artifacts") && !strings.Contains(arts, "git"), arts)
	eq(t, arts, f.a.ReleaseWaits(), "the port reads the configuration of the last convergence")

	f.probe.answer(readyArtifacts, nodemirror.ProbeAnswer{OK: true})
	f.on(both())
	eq(t, "", f.a.ReleaseWaitsFor(&b), "every part routed")

	f.mirrorIs(stamp, "running", "unhealthy")
	f.on(both())
	truth(t, f.a.ReleaseWaitsFor(&b) != "", "unhealthy: it waits again")
}

// qits-4030: a release container that would see the git mirror's objects is made only while git
// is routed.
func TestAReleaseContainerWaitsExactlyWhileTheMirrorsGitIsNotRouted(t *testing.T) {
	f := newFixture(t)
	o, g := off(), on()
	eq(t, "", f.a.GitWaitsFor(nil), "no Ack yet")
	eq(t, "", f.a.GitWaitsFor(&o), "off")
	truth(t, f.a.GitWaitsFor(&g) != "", "a new process has routed nothing yet")

	stamp := f.stamp(on(), gateway)
	f.mirrorIs(stamp, "running", "starting")
	f.on(on())
	truth(t, f.a.GitWaitsFor(&g) != "", "starting")

	f.mirrorIs(stamp, "running", "healthy")
	f.on(on())
	eq(t, "", f.a.GitWaitsFor(&g), "routed")

	f.mirrorIs(stamp, "running", "unhealthy")
	f.on(on())
	truth(t, f.a.GitWaitsFor(&g) != "", "unhealthy: it waits again")
}

func TestAnUnhealthyStartingOrStoppedMirrorLeavesTheRoutingEmpty(t *testing.T) {
	f := newFixture(t)
	stamp := f.stamp(on(), gateway)
	for _, state := range [][2]string{{"running", "starting"}, {"running", "unhealthy"}, {"running", ""},
		{"restarting", "healthy"}} {
		f.mirrorIs(stamp, state[0], state[1])
		f.on(on())
		eq(t, "", written(t, f.a.Written()), state)
	}
	eq(t, 1, len(f.writes()), "written once, then only when it would change")
}

func TestAMirrorThatTurnsUnhealthySendsTheLeasesBackToGithostAtTheNextLook(t *testing.T) {
	f := newFixture(t)
	stamp := f.stamp(on(), gateway)
	f.mirrorIs(stamp, "running", "healthy")
	f.on(on())
	eq(t, routing, f.lastWritten())

	f.on(on())
	eq(t, 1, len(f.writes()), "unchanged: not written again")
	eq(t, 1, len(f.probe.all()), "reached once for this stamp and gateway")

	f.mirrorIs(stamp, "running", "unhealthy")
	f.on(on())
	eq(t, "", f.lastWritten())
	eq(t, 2, len(f.writes()))

	f.mirrorIs(stamp, "running", "healthy")
	f.on(on())
	eq(t, routing, f.lastWritten())
	eq(t, 3, len(f.writes()))
	eq(t, 2, len(f.probe.all()), "probed again after it was unhealthy")
}

// --- the reachability probe (contract amendment 1) ----------------------------------------------

// Java: theProbeIsAWgetOfReadyFromTheLeaseNetworkInTheRunnersOwnImage. qits-4386:
// the probe is an HTTP GET from the runner's own process, so the assertion is
// on the url it asks, and no container is run for it.
func TestTheProbeIsAWgetOfReadyFromTheLeaseNetworkInTheRunnersOwnImage(t *testing.T) {
	f := newFixture(t)
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")

	f.on(on())

	eq(t, []string{ready}, f.probe.all())
	noProbeContainer(t, f)
}

func noProbeContainer(t *testing.T, f *fixture) {
	t.Helper()
	for _, c := range f.fake.Calls() {
		for _, a := range c {
			truth(t, a != "wget" && !strings.Contains(a, proberBase+"-") && a != proberBase,
				"a docker call that probes: ", c)
		}
	}
}

// qits-4386: no docker call ever runs wget or a container under the prober's
// name, whatever the probe answers.
func TestNoRunEverCarriesWgetOrTheProberName(t *testing.T) {
	f := newFixture(t)
	f.mirrorIs(f.stamp(both(), gateway), "running", "healthy")
	f.on(both())
	f.probe.answer(readyGit, refused)
	f.probe.answer(readyArtifacts, timedOut)
	f.mirrorIs(f.stamp(both(), gateway), "running", "unhealthy")
	f.on(both())
	f.mirrorIs(f.stamp(both(), gateway), "running", "healthy")
	f.on(both())
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
	f.probe.answer(ready, timedOut)
	f.on(on())
	f.mirrorIs(f.stamp(artifactsOnly(), gateway), "running", "healthy")
	f.on(artifactsOnly())
	truth(t, len(f.probe.all()) >= 4, f.probe.all())
	noProbeContainer(t, f)
}

// Java: aProbeThatTimesOutIsUnknownAndNotDown. DELIBERATE DEVIATION (qits-4386):
// the Java leaves a mirror never reached unrouted while its probe times out
// ("never reached: not routed yet"); the Go takes a timed-out probe of a
// healthy mirror as reached unless the last real answer was a refusal, and
// reports the probe "unknown (timed out)", never "unreachable".
func TestAProbeThatTimesOutIsUnknownAndNotDown(t *testing.T) {
	f := newFixture(t)
	stamp := f.stamp(on(), gateway)
	g := on()
	f.mirrorIs(stamp, "running", "healthy")
	f.probe.answer(ready, timedOut)

	f.on(on())

	eq(t, routing, written(t, f.a.Written()), "healthy and never refused: taken as reached")
	eq(t, nodemirror.NodeGitURL(gateway), f.a.LeaseGit())
	eq(t, "", f.a.ReleaseWaitsFor(&g))
	eq(t, "", f.a.GitWaitsFor(&g))
	check := f.check(&g)
	truth(t, check.Data["routing"] != "unreachable", "and not reported as unreachable either")
	eq(t, "mirror", check.Data["routing"], "the file names the mirror")
	eq(t, map[string]any{"git": "unknown (timed out)", "artifacts": nil}, check.Data["probe"])
	truth(t, !strings.Contains(check.Detail, "does not serve its git"), check.Detail)
	truth(t, !strings.Contains(stringOf(check.Data), "does not serve its git"), check.Data)

	f.probe.answer(ready, nodemirror.ProbeAnswer{OK: true})
	f.on(on())
	eq(t, routing, written(t, f.a.Written()))
	f.mirrorIs(stamp, "running", "unhealthy")
	f.on(on())
	eq(t, "", written(t, f.a.Written()))

	f.probe.answer(ready, timedOut)
	f.mirrorIs(stamp, "running", "healthy")
	f.on(on())
	eq(t, routing, written(t, f.a.Written()), "healthy, and reached before at this very address")
	truth(t, f.a.LeaseGit() != "")
}

func TestAnInspectOfTheMirrorThatTimesOutKeepsItsRouting(t *testing.T) {
	f := newFixtureWithin(t, 300*time.Millisecond)
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
	f.on(on())
	eq(t, routing, written(t, f.a.Written()))
	f.fake.Hang("inspect+"+mirrorName, time.Second)
	f.on(on())
	eq(t, routing, written(t, f.a.Written()))
	truth(t, f.a.LeaseGit() != "")
	eq(t, 1, len(f.writes()))
}

// The container of a write that timed out holds its name; the next write takes another.
// qits-4386: every write carries a name of its own and the owner label (the
// Java's first write was named writerBase, unlabelled), and the one that timed
// out is removed by docker rm -f in the background.
func TestAWriteThatTimedOutBlocksNoLaterOneByItsNameAndIsRemoved(t *testing.T) {
	f := newFixtureWithin(t, 300*time.Millisecond)
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
	f.fake.Hang("run-rm+"+nodemirror.WriterArg0, time.Second)
	f.on(on())
	truth(t, f.a.Written() == nil, written(t, f.a.Written()))
	left := nameOf(f.writes()[0])
	waitFor(t, "the left writer's removal", func() bool {
		for _, c := range f.fake.CallsOf("rm") {
			if contains(c, left) {
				eq(t, []string{"rm", "-f", left}, c)
				return true
			}
		}
		return false
	})
	truth(t, contains(teardownNames(f.a.Teardown()), left), "the decommission removes it too: ", f.a.Teardown())

	f.fake.Hang("run-rm+"+nodemirror.WriterArg0, 0)
	f.on(on())
	eq(t, routing, written(t, f.a.Written()))
	w := f.writes()
	last := w[len(w)-1]
	name := nameOf(last)
	truth(t, strings.HasPrefix(name, writerBase+"-") && name != left, name)
	truth(t, contains(last, "qits.system.runner="+target), "found by its label, should it be left: ", last)
	truth(t, contains(w[0], "qits.system.runner="+target), "every helper carries it: ", w[0])
}

func teardownNames(items []runner.TeardownItem) []string {
	var out []string
	for _, i := range items {
		out = append(out, i.Name)
	}
	return out
}

// The last real answer was a refusal: a silence after it proves nothing.
func TestAProbeThatTimesOutAfterARefusalIsNotReached(t *testing.T) {
	f := newFixture(t)
	stamp := f.stamp(on(), gateway)
	g := on()
	f.mirrorIs(stamp, "running", "healthy")
	f.on(on())
	eq(t, routing, written(t, f.a.Written()))
	f.mirrorIs(stamp, "running", "unhealthy")
	f.on(on())
	f.mirrorIs(stamp, "running", "healthy")
	f.probe.answer(ready, refused)
	f.on(on())
	eq(t, "", written(t, f.a.Written()), "the probe ran and was refused")
	eq(t, "unreachable", f.check(&g).Data["routing"])
	f.probe.answer(ready, timedOut)
	f.on(on())
	eq(t, "", written(t, f.a.Written()))
	eq(t, "", f.a.LeaseGit())
	check := f.check(&g)
	eq(t, "unknown (timed out)", check.Data["routing"], "the file names no mirror and the probe said nothing")
	eq(t, "unknown (timed out)", check.Data["probe"].(map[string]any)["git"])
	truth(t, f.a.GitWaitsFor(&g) != "", "still not routed")
}

// Java: aSecondWriteOfTheSameRoutingThatTimesOutWithdrawsNothing. The Go has no
// left-helper bookkeeping that forgets what was written (Java's
// removeLeftHelpers); a write that timed out marks its file to be written
// again. So the "second write of the same routing" here is the one after an
// emptying write that timed out: the file may hold the routing, the mirror
// serves, and a timeout of that rewrite withdraws nothing.
func TestASecondWriteOfTheSameRoutingThatTimesOutWithdrawsNothing(t *testing.T) {
	f := newFixtureWithin(t, 300*time.Millisecond)
	stamp := f.stamp(on(), gateway)
	f.mirrorIs(stamp, "running", "healthy")
	f.on(on())
	eq(t, routing, written(t, f.a.Written()))
	eq(t, 1, len(f.writes()))

	f.mirrorIs(stamp, "running", "unhealthy")
	f.fake.Hang("run-rm+"+nodemirror.WriterArg0, time.Second)
	f.on(on())
	eq(t, 2, len(f.writes()))
	eq(t, routing, written(t, f.a.Written()), "the emptying write did not come through")
	eq(t, "", f.a.LeaseGit(), "withdrawn from new RELEASE leases all the same")

	f.mirrorIs(stamp, "running", "healthy")
	f.on(on())
	eq(t, 3, len(f.writes()), "it is written again")
	eq(t, routing, written(t, f.a.Written()))
	truth(t, f.a.LeaseGit() != "", "the file holds the routing, the mirror serves")

	f.fake.Hang("run-rm+"+nodemirror.WriterArg0, 0)
	f.on(on())
	eq(t, 4, len(f.writes()), "until it comes through")
	// a writer that timed out may still write late: the file is written again
	// at each of the next LeftHelperLooks looks, then left alone
	for i := 1; i < nodemirror.LeftHelperLooks; i++ {
		f.on(on())
	}
	eq(t, 3+nodemirror.LeftHelperLooks, len(f.writes()))
	f.on(on())
	eq(t, 3+nodemirror.LeftHelperLooks, len(f.writes()))
}

// Java: aNameInUseIsNotWaitedFor, a probe container's name left by an earlier
// process. qits-4386: there is no probe container and every helper is named
// anew, so two writes never share a name, and a write refused for a taken
// name is not retried in the same convergence.
func TestANameInUseIsNotWaitedFor(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()
	f.fake.AnswerFor("run", nodemirror.WriterArg0, 125, "",
		"docker: Error response from daemon: Conflict. The container name is already in use")
	f.on(off())
	eq(t, 1, len(f.writes()), "no retry: ", f.writes())
	truth(t, f.a.Written() == nil)
	f.fake.AnswerFor("run", nodemirror.WriterArg0, 0, "", "")
	f.on(off())
	w := f.writes()
	eq(t, 2, len(w))
	truth(t, nameOf(w[0]) != nameOf(w[1]), w)
	eq(t, 0, len(f.fake.CallsOf("rm")), "nothing waited for, nothing removed first")
	eq(t, "", written(t, f.a.Written()))
}

// qits-3004 rollout compatibility: a git-only mirror's probe stays /ready.
func TestAGitOnlyMirrorProbesPlainReadyNeverReadyGit(t *testing.T) {
	f := newFixture(t)
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
	f.on(on())
	eq(t, 1, f.probe.of(ready), "artifacts off: the plain, pre-qits-3004 question")
	eq(t, 0, f.probe.of(readyGit))
	eq(t, routing, written(t, f.a.Written()))

	f.mirrorIs(f.stamp(both(), gateway), "running", "healthy")
	f.on(both())
	eq(t, 1, f.probe.of(readyGit), "artifacts on: the git part's own question")
	eq(t, routing, written(t, f.a.Written()))
}

func TestAHealthyMirrorTheLeaseNetworkCannotReachRoutesNothingAndIsReportedUnreachable(t *testing.T) {
	f := newFixture(t)
	g := on()
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
	f.probe.answer(ready, refused)

	f.on(on())
	eq(t, "", written(t, f.a.Written()))
	eq(t, "unreachable", f.check(&g).Data["routing"])

	f.on(on())
	eq(t, 2, len(f.probe.all()), "a failed probe is asked again at the next look")

	f.probe.answer(ready, nodemirror.ProbeAnswer{OK: true})
	f.on(on())
	eq(t, routing, written(t, f.a.Written()))
	eq(t, "mirror", f.check(&g).Data["routing"])
}

func TestAReplacedMirrorIsProbedAgainBeforeItIsRouted(t *testing.T) {
	f := newFixture(t)
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
	f.on(on())
	eq(t, 1, len(f.probe.all()))

	// the gateway moved: a new stamp, the mirror replaced, routing withdrawn until reached again
	f.fake.AnswerFor("network-inspect", leaseNet, 0, "172.31.0.1 \n", "")
	f.on(on())
	eq(t, 1, len(f.fake.CallsOf("create")), f.fake.Calls())
	eq(t, "", written(t, f.a.Written()), "the old stamp is not the configured one")

	f.mirrorIs(f.stamp(on(), "172.31.0.1"), "running", "healthy")
	f.on(on())
	eq(t, 1, f.probe.of("http://172.31.0.1:47380/ready"), "the new gateway, probed")
	truth(t, strings.Contains(written(t, f.a.Written()), "http://172.31.0.1:47380/git/"), written(t, f.a.Written()))
}

func TestARestartedRunnerWritesTheRoutingOnceEvenWhenItIsUnchanged(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()
	f.on(off())
	f.on(off())
	eq(t, 1, len(f.writes()))

	f.a = f.area()
	f.on(off())
	eq(t, 2, len(f.writes()), "a new process does not know what is in the file")
}

func TestAWriteThatFailsIsTriedAgainAtTheNextLook(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()
	f.fake.AnswerFor("run", nodemirror.WriterArg0, 1, "", "Error: boom")
	f.on(off())
	truth(t, f.a.Written() == nil)

	f.fake.AnswerFor("run", nodemirror.WriterArg0, 0, "", "")
	f.on(off())
	eq(t, "", written(t, f.a.Written()))
}

func TestAGithostUrlThatCouldBreakOutOfTheConfigIsRefusedAndRoutesNothing(t *testing.T) {
	f := newFixture(t)
	hostile := on()
	hostile.GithostURL = p("https://githost.qits.example.eu/git\"]\n[core]\n\tsshCommand = evil")
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")

	f.on(hostile)

	truth(t, len(f.fake.CallsOf("create")) == 0)
	eq(t, "", written(t, f.a.Written()))
	eq(t, "", nodemirror.Refusal(on()))
	truth(t, nodemirror.Refusal(hostile) != "")
	eq(t, routing, nodemirror.Routing(gateway, githost+"/"), "a trailing slash is not doubled")
}

// --- the artifacts part (qits-3004): the routing ------------------------------------------------

func TestTheArtifactsFileNamesTheFiveNodeUrlsAtTheLeaseGatewayGoproxyLast(t *testing.T) {
	eq(t, artifactsEnv, nodemirror.ArtifactsEnvText(gateway))
	truth(t, contains(names.ArtifactsVariables(), "GOPROXY"), "qits-3308")
	node := kvMap(nodemirror.NodeArtifacts(gateway))
	eq(t, "http://172.30.0.1:47380/artifacts/registry/artifacts/maven/google", node["QITS_MAVEN_GOOGLE_URL"],
		"qits-4168: the Google Maven mirror beside Central")
	eq(t, "http://172.30.0.1:47380/artifacts/registry/artifacts/go/go,"+
		"http://172.30.0.1:47380/artifacts/registry/artifacts/go/golang,off", node["GOPROXY"],
		"hosted first, then the proxy cache, then off")
	eq(t, names.NodeGoproxy, nodemirror.NodeName("GOPROXY"),
		"the RELEASE lease's variable is the one artifacts.env spells GOPROXY with")
	keys := []string{}
	for _, kv := range nodemirror.NodeArtifacts(gateway) {
		keys = append(keys, kv.Key)
	}
	eq(t, names.ArtifactsVariables(), keys, "in ARTIFACTS_VARIABLES' order")
	s := nodemirror.ArtifactsRouting.Script
	truth(t, strings.Contains(s, "chmod 0644 /node-git/artifacts.env.tmp"))
	truth(t, strings.Contains(s, "mv -f /node-git/artifacts.env.tmp /node-git/artifacts.env"))
	truth(t, strings.Contains(s, "$QITS_NODE_ARTIFACTS_ENV"))
}

func TestAnArtifactsOnlyMirrorMountsNoGitStateAndNeverRoutesGit(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()
	f.on(artifactsOnly())
	create := f.fake.CallsOf("create")[0]
	truth(t, contains(create, "QITS_MIRROR_NODE_GIT=false"), create)
	truth(t, !contains(create, stateVol+":/var/lib/qits-mirror-node"), create)
	truth(t, !strings.Contains(strings.Join(create, " "), "GITHOST_URL"), create)
	_, state := f.fake.Volumes()[stateVol]
	truth(t, !state, "git off: no git state is made")

	f.mirrorIs(f.stamp(artifactsOnly(), gateway), "running", "healthy")
	f.on(artifactsOnly())

	eq(t, "", written(t, f.a.Written()), "git is off: githost")
	eq(t, 0, f.probe.of(ready), "the git part is never asked")
	eq(t, artifactsEnv, written(t, f.a.WrittenArtifacts()))
	eq(t, artifactsEnv, f.lastWrittenArtifacts())
	eq(t, "", nodemirror.Refusal(artifactsOnly()), "no git address needed")
}

func TestBothOnAndHealthyRoutesGitArtifactsAndNewReleaseLeases(t *testing.T) {
	f := newFixture(t)
	b := both()
	f.mirrorIs(f.stamp(both(), gateway), "running", "healthy")

	f.on(both())

	eq(t, routing, written(t, f.a.Written()))
	eq(t, artifactsEnv, written(t, f.a.WrittenArtifacts()))
	w := f.artifactsWrites()
	write := w[len(w)-1]
	name := nameOf(write)
	truth(t, strings.HasPrefix(name, writerBase+"-"), name)
	eq(t, f.writerArgv(name, "QITS_NODE_ARTIFACTS_ENV", artifactsEnv, nodemirror.ArtifactsRouting.Script,
		"qits-node-artifacts-env"), write)
	eq(t, kvMap(nodemirror.NodeArtifacts(gateway)), f.a.LeaseArtifacts())
	// Java asserted the probe's --network was the lease network (qits-4010); the Go
	// probe runs no container (qits-4386), it asks the lease network's gateway itself
	eq(t, 1, f.probe.of(readyArtifacts))
	eq(t, 1, f.probe.of(readyGit), "git asked for its own part: artifacts is also on")

	eq(t, map[string]any{"on": true, "ready": true, "routed": true}, f.check(&b).Data["artifacts"])

	f.on(both())
	eq(t, 1, len(f.artifactsWrites()), "unchanged: not written again")
	eq(t, 1, f.probe.of(readyArtifacts), "reached once per stamp and gateway")
}

func TestAnArtifactsPartNotReadyLeavesTheArtifactsFileEmptyAndReleaseOnThePlatform(t *testing.T) {
	f := newFixture(t)
	b := both()
	f.mirrorIs(f.stamp(both(), gateway), "running", "healthy")
	f.probe.answer(readyArtifacts, answered503)

	f.on(both())

	eq(t, routing, written(t, f.a.Written()), "the git part is ready on its own")
	eq(t, "", written(t, f.a.WrittenArtifacts()))
	eq(t, map[string]string{}, f.a.LeaseArtifacts())
	eq(t, 1, f.probe.of(readyArtifacts))
	eq(t, map[string]any{"on": true, "ready": false, "routed": false}, f.check(&b).Data["artifacts"])
}

func TestAnUnhealthyOrStaleMirrorRoutesNoArtifactsAndWithdrawsThemFromNewReleaseLeases(t *testing.T) {
	f := newFixture(t)
	stamp := f.stamp(both(), gateway)
	f.mirrorIs(stamp, "running", "healthy")
	f.on(both())
	eq(t, kvMap(nodemirror.NodeArtifacts(gateway)), f.a.LeaseArtifacts())

	f.mirrorIs(stamp, "running", "unhealthy")
	f.on(both())
	eq(t, "", written(t, f.a.WrittenArtifacts()))
	eq(t, map[string]string{}, f.a.LeaseArtifacts(), "a RELEASE lease created now reads the platform")

	f.mirrorIs(stamp, "running", "healthy")
	f.on(both())
	eq(t, artifactsEnv, written(t, f.a.WrittenArtifacts()))
	eq(t, 2, f.probe.of(readyArtifacts), "asked again after unhealthy")

	f.mirrorIs(staleStamp, "running", "healthy")
	f.on(both())
	eq(t, "", written(t, f.a.WrittenArtifacts()), "another stamp is not the configured one")
	eq(t, map[string]string{}, f.a.LeaseArtifacts())
}

// Java: a NodeMirrorPlane made without a build network. The Go area with no
// Options.Plane derives the build network itself.
func TestWithoutABuildNetworkAReleaseLeaseIsStillRouted(t *testing.T) {
	f := newFixture(t)
	env := runner.Env{Settings: settings.Settings{RunnerID: target, StateDir: t.TempDir()}, Docker: f.d,
		Log: slog.New(f.logs)}
	noBuild, err := nodemirror.New(env, nodemirror.Options{HelperImage: func(context.Context) string { return runnerImg },
		Probe: f.probe.probe, Helpers: volumes.NewHelpers(target, f.d, nil), LookEvery: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(noBuild.Stop)
	f.mirrorIs(noBuild.Desired(both(), gateway, "").Stamp, "running", "healthy")
	b := both()

	noBuild.ConvergeNow(context.Background(), &b, nil)

	eq(t, artifactsEnv, written(t, noBuild.WrittenArtifacts()))
	eq(t, kvMap(nodemirror.NodeArtifacts(gateway)), noBuild.LeaseArtifacts(),
		"qits-3377: a RELEASE lease is on the lease network, not the build network")
}

// qits-3377: a RELEASE lease gets the node's artifacts values exactly while the artifacts routing
// is written. Artifacts(kind) hands each kind its own.
func TestAReleaseLeaseGetsTheNodesValuesExactlyWhileTheArtifactsRoutingIsWritten(t *testing.T) {
	f := newFixture(t)
	eq(t, map[string]string{}, f.a.LeaseArtifacts(), "nothing before the first look")
	stamp := f.stamp(both(), gateway)
	f.mirrorIs(stamp, "running", "healthy")

	f.on(both())
	node := kvMap(nodemirror.NodeArtifacts(gateway))
	eq(t, node, f.a.LeaseArtifacts())
	withGit := kvMap(nodemirror.NodeArtifacts(gateway))
	withGit[names.NodeGitURL] = "http://172.30.0.1:47380/git/"
	eq(t, withGit, f.a.Artifacts(names.ArtifactsLeaseNetwork), "qits-3377: git is on too, so RELEASE also gets the git base")
	eq(t, 0, len(f.a.Artifacts(names.ArtifactsSpec)), "reads the file")

	f.mirrorIs(stamp, "running", "unhealthy")
	f.on(both())
	eq(t, map[string]string{}, f.a.LeaseArtifacts(), "a RELEASE lease created now reads the platform")
	eq(t, map[string]string{}, f.a.Artifacts(names.ArtifactsLeaseNetwork))

	f.mirrorIs(stamp, "running", "healthy")
	f.on(both())
	eq(t, node, f.a.LeaseArtifacts(), "back once healthy and reached again")

	f.fake.Volume(artsVol, map[string]string{"qits.system.runner.mirror": "artifacts"})
	f.on(on())
	eq(t, map[string]string{}, f.a.LeaseArtifacts(), "artifacts off: the platform's")
}

// qits-3377: a RELEASE lease gets the git base exactly while the git routing is written.
func TestAReleaseLeaseGetsTheGitBaseExactlyWhileTheGitRoutingIsWritten(t *testing.T) {
	f := newFixture(t)
	git := "http://172.30.0.1:47380/git/"
	eq(t, "", f.a.LeaseGit(), "nothing before the first look")
	stamp := f.stamp(on(), gateway)
	f.mirrorIs(stamp, "running", "healthy")

	f.on(on())
	eq(t, routing, written(t, f.a.Written()))
	eq(t, git, f.a.LeaseGit())
	eq(t, git, nodemirror.NodeGitURL(gateway))
	eq(t, map[string]string{names.NodeGitURL: git}, f.a.Artifacts(names.ArtifactsLeaseNetwork),
		"git on, artifacts off: the git base alone")
	eq(t, 0, len(f.a.Artifacts(names.ArtifactsSpec)))
	for _, v := range f.a.Artifacts(names.ArtifactsLeaseNetwork) {
		truth(t, !strings.Contains(v, secret), "no secret in a lease's value")
	}

	f.mirrorIs(stamp, "running", "unhealthy")
	f.on(on())
	eq(t, "", written(t, f.a.Written()))
	eq(t, "", f.a.LeaseGit(), "unhealthy: a RELEASE lease created now fetches from githost")
	eq(t, map[string]string{}, f.a.Artifacts(names.ArtifactsLeaseNetwork))

	f.mirrorIs(stamp, "running", "healthy")
	f.probe.answer(ready, refused)
	f.on(on())
	eq(t, "", f.a.LeaseGit(), "healthy but not reached from the lease network")

	f.probe.answer(ready, nodemirror.ProbeAnswer{OK: true})
	f.on(on())
	eq(t, git, f.a.LeaseGit(), "back once reached again")

	f.on(off())
	eq(t, "", f.a.LeaseGit(), "git off: githost alone")
	eq(t, map[string]string{}, f.a.Artifacts(names.ArtifactsLeaseNetwork))
}

func TestAnArtifactsOnlyMirrorGivesAReleaseLeaseNoGitBase(t *testing.T) {
	f := newFixture(t)
	f.mirrorIs(f.stamp(artifactsOnly(), gateway), "running", "healthy")

	f.on(artifactsOnly())

	eq(t, "", f.a.LeaseGit())
	eq(t, kvMap(nodemirror.NodeArtifacts(gateway)), f.a.Artifacts(names.ArtifactsLeaseNetwork))
}

func TestAnArtifactsPartNotReadyFromTheLeaseNetworkRoutesNoReleaseLease(t *testing.T) {
	f := newFixture(t)
	f.mirrorIs(f.stamp(both(), gateway), "running", "healthy")
	f.probe.answer(readyArtifacts, answered503)

	f.on(both())

	eq(t, "", written(t, f.a.WrittenArtifacts()))
	eq(t, map[string]string{}, f.a.LeaseArtifacts())
}

func TestAResetWithdrawsTheNodesValuesFromNewReleaseLeases(t *testing.T) {
	f := newFixture(t)
	f.mirrorIs(f.stamp(both(), gateway), "running", "healthy")
	f.fake.Volume(artsVol, map[string]string{"qits.system.runner.mirror": "artifacts"})
	f.on(both())
	eq(t, kvMap(nodemirror.NodeArtifacts(gateway)), f.a.LeaseArtifacts())
	f.mirrorIs(staleStamp, "running", "healthy")
	b := both()

	f.converge(&b, &protocol.NodeMirrorResets{Artifacts: 1})

	eq(t, "", written(t, f.a.WrittenArtifacts()), "the platform until the fresh mirror is ready")
	eq(t, map[string]string{}, f.a.LeaseArtifacts())
}

// --- HTTPProbe, the production probe (qits-4386) ------------------------------------------------

func TestTheHTTPProbeIsOkOnA2xxRefusedOtherwiseAndTimedOutWhenSilent(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ready":
			w.WriteHeader(http.StatusOK)
		case "/ready/git":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/ready/moved":
			http.Redirect(w, r, "/ready", http.StatusFound)
		default:
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	ctx := context.Background()

	eq(t, nodemirror.ProbeAnswer{OK: true}, nodemirror.HTTPProbe(ctx, srv.URL+"/ready"))
	got := nodemirror.HTTPProbe(ctx, srv.URL+"/ready/git")
	truth(t, !got.OK && !got.TimedOut && strings.Contains(got.Detail, "503"), got)
	got = nodemirror.HTTPProbe(ctx, srv.URL+"/ready/moved")
	truth(t, !got.OK && !got.TimedOut, "a redirect is not followed: ", got)
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	got = nodemirror.HTTPProbe(short, srv.URL+"/ready/artifacts")
	truth(t, !got.OK && got.TimedOut, got)
}

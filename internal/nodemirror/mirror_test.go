package nodemirror_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Ported from NodeMirrorPlaneTest: the mirror container, its stamp, the reset,
// the image part. The routing files and the probe are in routing_test.go.

func TestAnAbsentImageComesThroughTheRunnersRegistryPullNeverAnAnonymousDockerPull(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()
	f.fake.AnswerFor("image-inspect", mirrorImg, 1, "", "Error: No such image: "+mirrorImg)

	f.on(on())

	eq(t, []string{mirrorImg}, f.registry.pulled)
	truth(t, len(f.fake.CallsOf("pull")) == 0, f.fake.Calls())
	truth(t, len(f.fake.CallsOf("create")) > 0, f.fake.Calls())
}

func TestARefusedPullCreatesNoMirrorAndRoutesToGithost(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()
	f.fake.AnswerFor("image-inspect", mirrorImg, 1, "", "Error: No such image: "+mirrorImg)
	f.registry.answer = "unauthorized: client credentials required"

	f.on(on())

	eq(t, []string{mirrorImg}, f.registry.pulled)
	truth(t, len(f.fake.CallsOf("create")) == 0, f.fake.Calls())
	eq(t, "", written(t, f.a.Written()))
}

func TestAPresentImageIsNeverPulled(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()
	f.fake.AnswerFor("image-inspect", mirrorImg, 0, "sha256:aaaa\n", "")

	f.on(on())

	eq(t, 0, len(f.registry.pulled), f.registry.pulled)
}

// --- on -----------------------------------------------------------------------------------------

func TestOnCreatesTheMirrorOnTheHostNetworkBoundToTheLeaseGatewayWithItsEnvStateAndMemoryCap(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()

	f.on(on())

	create := f.fake.CallsOf("create")[0]
	// the driver renders the environment sorted by key (golib's argv); the stamp keeps the Java's order
	stamp := f.stamp(on(), gateway)
	eq(t, []string{
		"create", "--name", mirrorName, "--network", "host",
		"--label", "qits.system.runner.mirror=" + stamp,
		"--memory", "536870912", "--restart", "unless-stopped",
		"-v", stateVol + ":/var/lib/qits-mirror-node",
		"-e", "QITS_MIRROR_NODE_BIND_ADDRESS=" + gateway,
		"-e", "QITS_MIRROR_NODE_CLIENT_ID=node-mirror-client",
		"-e", "QITS_MIRROR_NODE_CLIENT_SECRET=" + secret,
		"-e", "QITS_MIRROR_NODE_DATA_DIR=/var/lib/qits-mirror-node",
		"-e", "QITS_MIRROR_NODE_EVENTS_URL=https://events.qits.example.eu",
		"-e", "QITS_MIRROR_NODE_GITHOST_URL=" + githost,
		"-e", "QITS_MIRROR_NODE_PORT=47380",
		"-e", "QITS_MIRROR_NODE_PROJECTS_URL=https://projects.qits.example.eu",
		"-e", "QITS_MIRROR_NODE_TOKEN_URL=https://idp.qits.example.eu/idp/token",
		mirrorImg}, create)
	truth(t, !contains(create, "qits.system.runner=r1"), "never the owner label")
	truth(t, !contains(create, "--dns") && !contains(create, "--network-alias"), "the host's own")
	truth(t, f.has("network", "inspect", "--format", "{{range .IPAM.Config}}{{.Gateway}} {{end}}", leaseNet),
		"the gateway is read from the lease network: ", f.fake.Calls())
	truth(t, !strings.Contains(stamp, secret))
	truth(t, f.has("start", mirrorName), f.fake.Calls())
	eq(t, map[string]string{"qits.system.runner.mirror": "state"}, f.fake.Volumes()[stateVol])
}

func TestALeaseNetworkWithoutAnIpv4GatewayRunsNoMirrorAndRoutesNothing(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()
	f.fake.AnswerFor("network-inspect", leaseNet, 0, "fd00::1 \n", "")

	f.on(on())

	truth(t, len(f.fake.CallsOf("create")) == 0, f.fake.Calls())
	eq(t, "", written(t, f.a.Written()))
}

func TestARunningMirrorOfTheConfiguredStampIsLeftAlone(t *testing.T) {
	f := newFixture(t)
	f.mirrorIs(f.stamp(on(), gateway), "running", "starting")

	f.on(on())

	truth(t, len(f.fake.CallsOf("create")) == 0, f.fake.Calls())
	truth(t, len(f.fake.CallsOf("rm")) == 0, f.fake.Calls())
	truth(t, len(f.fake.CallsOf("stop")) == 0, f.fake.Calls())
}

func TestAMovedStampReplacesTheMirrorAndKeepsItsStateVolume(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, map[string]string{"qits.system.runner.mirror": "state"})
	f.mirrorIs(staleStamp, "running", "healthy")

	f.on(on())

	truth(t, f.has("stop", "-t", "10", mirrorName), f.fake.Calls())
	truth(t, f.has("rm", "-f", mirrorName), f.fake.Calls())
	eq(t, 1, len(f.fake.CallsOf("create")))
	_, kept := f.fake.Volumes()[stateVol]
	truth(t, kept, "the state volume rides across")
}

func TestTheStampMovesWithTheImageTheSecretAndTheGatewayAndNeverCarriesTheSecret(t *testing.T) {
	f := newFixture(t)
	stamp := f.stamp(on(), gateway)
	bumped := on()
	bumped.Image = p(strings.Replace(mirrorImg, "2026.1202.1", "2026.1203.1", 1))
	rotated := on()
	rotated.ClientSecret = p("another-secret")
	truth(t, stamp != f.stamp(bumped, gateway))
	truth(t, stamp != f.stamp(rotated, gateway))
	truth(t, stamp != f.stamp(on(), "172.31.0.1"), "a moved gateway")
	eq(t, stamp, f.stamp(on(), gateway), "the same inputs, the same stamp")
}

// Not in the Java: qits-4386 part 4 renders the mirror's create with golib's
// Argv.Create, whose env is sorted by key, while the stamp keeps the Java's
// fixed order (Environment). This restates the Java's stamp material
// (NodeMirrorPlane.stamp over its LinkedHashMap environment) to prove a
// mirror a Java runner made is adopted by a Go one, and the other way round.
func TestTheStampIsTheJavaRunnersStampForTheSameMirror(t *testing.T) {
	f := newFixture(t)
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	head := mirrorImg + "\n" +
		"QITS_MIRROR_NODE_CLIENT_ID=node-mirror-client\n" +
		"QITS_MIRROR_NODE_CLIENT_SECRET=sha256:" + sum(secret) + "\n" +
		"QITS_MIRROR_NODE_TOKEN_URL=https://idp.qits.example.eu/idp/token\n"
	git := "QITS_MIRROR_NODE_GITHOST_URL=" + githost + "\n" +
		"QITS_MIRROR_NODE_EVENTS_URL=https://events.qits.example.eu\n" +
		"QITS_MIRROR_NODE_PROJECTS_URL=https://projects.qits.example.eu\n" +
		"QITS_MIRROR_NODE_DATA_DIR=/var/lib/qits-mirror-node\n"
	bind := "QITS_MIRROR_NODE_BIND_ADDRESS=" + gateway + "\n" + "QITS_MIRROR_NODE_PORT=47380\n"
	tail := "network=host\nmemory=536870912\n"

	javaOn := head + git + bind + tail + "state=" + stateVol
	eq(t, sum(javaOn)[:16], f.stamp(on(), gateway), "git alone")

	javaBoth := head + git + bind +
		"QITS_MIRROR_NODE_GIT=true\nQITS_MIRROR_NODE_ARTIFACTS=true\n" +
		"QITS_MIRROR_NODE_REGISTRY_URL=" + registryURL + "\n" +
		"QITS_MIRROR_NODE_MIRROR_URL=" + mirrorURL + "\n" +
		"QITS_MIRROR_NODE_ARTIFACTS_DIR=/var/lib/qits-mirror-node-artifacts\n" +
		"QITS_MIRROR_NODE_GO_MODULE_PREFIX=qits.example.eu\n" +
		tail + "state=" + stateVol + "\nartifacts=" + artsVol
	eq(t, sum(javaBoth)[:16], f.stamp(withPrefix(both(), p("qits.example.eu")), gateway), "git and artifacts")

	// images after artifacts: QITS_MIRROR_NODE_GIT and REGISTRY_URL keep the place their first put gave them
	all := both()
	all.Images, all.ImageMirrorURL = true, p(imageMirrorURL)
	javaAll := head + git + bind +
		"QITS_MIRROR_NODE_GIT=true\nQITS_MIRROR_NODE_ARTIFACTS=true\n" +
		"QITS_MIRROR_NODE_REGISTRY_URL=" + registryURL + "\n" +
		"QITS_MIRROR_NODE_MIRROR_URL=" + mirrorURL + "\n" +
		"QITS_MIRROR_NODE_ARTIFACTS_DIR=/var/lib/qits-mirror-node-artifacts\n" +
		"QITS_MIRROR_NODE_IMAGES=true\n" +
		"QITS_MIRROR_NODE_IMAGE_MIRROR_URL=" + imageMirrorURL + "\n" +
		"QITS_MIRROR_NODE_IMAGES_BIND_ADDRESS=" + buildGW + "\n" +
		"QITS_MIRROR_NODE_IMAGES_PORT=47381\n" +
		"QITS_MIRROR_NODE_IMAGES_DIR=/var/lib/qits-mirror-node-images\n" +
		tail + "state=" + stateVol + "\nartifacts=" + artsVol + "\nimages=" + imagesVol
	eq(t, sum(javaAll)[:16], f.stamp3(all, gateway, buildGW), "all three")

	// and the label the create carries is that stamp, whatever order the argv's env is in
	f.mirrorAbsent()
	f.on(on())
	truth(t, contains(f.mirrorCreate(), "qits.system.runner.mirror="+sum(javaOn)[:16]), f.mirrorCreate())
}

// --- the routing file against real git (qits-3220) ---------------------------------------------

func gitRepo(t *testing.T, routingText, origin string) (repo, config string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	config = filepath.Join(dir, "routing-gitconfig")
	if err := os.WriteFile(config, []byte(routingText), 0o644); err != nil {
		t.Fatal(err)
	}
	repo = filepath.Join(dir, "repo")
	runGit(t, dir, nil, config, "init", "-q", repo)
	runGit(t, repo, nil, config, "remote", "add", "origin", origin)
	return repo, config
}

// runGit is git args in repo with globalConfig as its only outside config.
func runGit(t *testing.T, repo string, env []string, globalConfig string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = repo
	var base []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			base = append(base, kv)
		}
	}
	cmd.Env = append(append(base, "GIT_CONFIG_GLOBAL="+globalConfig, "GIT_CONFIG_NOSYSTEM=1"), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestWithRealGitAPlainPushLandsOnTheGithostNotTheMirror(t *testing.T) {
	repo, config := gitRepo(t, nodemirror.Routing(gateway, githost), githost+"/qits/repo")
	eq(t, githost+"/qits/repo", runGit(t, repo, nil, config, "remote", "get-url", "--push", "origin"))
}

const elsewhere = "https://push.example.eu/git"

func TestWithRealGitAContainersOwnPushRuleWins(t *testing.T) {
	repo, config := gitRepo(t, routing, githost+"/qits/repo")
	rule := []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=url." + elsewhere + "/.pushInsteadOf",
		"GIT_CONFIG_VALUE_0=" + githost + "/"}
	eq(t, elsewhere+"/qits/repo", runGit(t, repo, rule, config, "remote", "get-url", "--push", "origin"))
	eq(t, elsewhere+"/qits/repo", runGit(t, repo, nil, config,
		"-c", "url."+elsewhere+"/.pushInsteadOf="+githost+"/", "remote", "get-url", "--push", "origin"))
}

func TestWithRealGitReadsStillGoThroughTheMirror(t *testing.T) {
	repo, config := gitRepo(t, routing, githost+"/qits/repo")
	eq(t, "http://172.30.0.1:47380/git/qits/repo", runGit(t, repo, nil, config, "remote", "get-url", "origin"))
}

func TestAForeignContainerUnderTheMirrorsNameIsLeftAlone(t *testing.T) {
	f := newFixture(t)
	f.mirrorIs("<no value>", "running", "")

	f.on(on())
	f.on(off())

	truth(t, len(f.fake.CallsOf("create")) == 0, f.fake.Calls())
	truth(t, len(f.fake.CallsOf("rm")) == 0, f.fake.Calls())
	truth(t, len(f.fake.CallsOf("stop")) == 0, f.fake.Calls())
}

func TestAReplaceEmptiesTheRoutingBeforeTheMirrorStops(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, map[string]string{"qits.system.runner.mirror": "state"})
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
	f.on(on())
	eq(t, routing, written(t, f.a.Written()))
	// a new image or a switched option moves the stamp: the running mirror is replaced
	f.mirrorIs(staleStamp, "running", "healthy")
	before := len(f.fake.Calls())

	f.on(on())

	calls := f.since(before)
	e := indexOf(calls, emptied)
	s := indexOf(calls, is("stop", "-t", "10", mirrorName))
	truth(t, e >= 0 && e < s, calls)
	eq(t, "", written(t, f.a.Written()), "no lease is routed to a mirror that is being replaced")
}

// qits-3545: a stopped mirror serves nothing, so it is replaced without waiting for the routing.
func TestAStoppedMirrorIsReplacedEvenWhenItsRoutingCannotBeSentBack(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, map[string]string{"qits.system.runner.mirror": "state"})
	f.mirrorIs(staleStamp, "exited", "")
	f.fake.AnswerFor("run", nodemirror.WriterArg0, 125, "", "docker: no space left on device")

	f.on(on())

	truth(t, f.has("rm", "-f", mirrorName), f.fake.Calls())
	eq(t, 1, len(f.fake.CallsOf("create")), f.fake.Calls())
}

func TestARunningMirrorStillWaitsForItsRoutingBeforeItIsReplaced(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, map[string]string{"qits.system.runner.mirror": "state"})
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
	f.on(on())
	eq(t, routing, written(t, f.a.Written()))
	f.mirrorIs(staleStamp, "running", "healthy")
	f.fake.AnswerFor("run", nodemirror.WriterArg0, 125, "", "docker: no space left on device")

	f.on(on())

	truth(t, !f.has("stop", "-t", "10", mirrorName), f.fake.Calls())
	truth(t, !f.has("rm", "-f", mirrorName), f.fake.Calls())
	truth(t, len(f.fake.CallsOf("create")) == 0, f.fake.Calls())
}

func TestOffRemovesAStoppedMirrorEvenWhenItsRoutingCannotBeSentBack(t *testing.T) {
	f := newFixture(t)
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
	f.on(on())
	f.mirrorIs(f.stamp(on(), gateway), "exited", "")
	f.fake.AnswerFor("run", nodemirror.WriterArg0, 125, "", "docker: no space left on device")

	f.on(off())

	truth(t, f.has("rm", "-f", mirrorName), f.fake.Calls())
}

// --- off ----------------------------------------------------------------------------------------

func TestOffStopsAndRemovesTheMirrorKeepsTheStateVolumeAndEmptiesTheRouting(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, map[string]string{"qits.system.runner.mirror": "state"})
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
	f.on(on())
	eq(t, routing, written(t, f.a.Written()))

	before := len(f.fake.Calls())
	f.on(off())

	calls := f.since(before)
	e := indexOf(calls, emptied)
	s := indexOf(calls, is("stop", "-t", "10", mirrorName))
	truth(t, e >= 0 && e < s, "routing emptied before the mirror stops: ", calls)
	truth(t, f.has("rm", "-f", mirrorName), f.fake.Calls())
	_, kept := f.fake.Volumes()[stateVol]
	truth(t, kept, "turned off, the mirror keeps its clones")
	eq(t, "", written(t, f.a.Written()))
	eq(t, "", f.lastWritten())
}

func TestAnAckWithoutTheKeyIsOffAndAnAbsentMirrorCostsOneInspect(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()

	f.converge(nil, nil)

	truth(t, len(f.fake.CallsOf("create")) == 0)
	truth(t, len(f.fake.CallsOf("rm")) == 0)
	truth(t, len(f.fake.CallsOf("stop")) == 0)
	eq(t, "", written(t, f.a.Written()), "written once at the start, empty")
	eq(t, 1, len(f.fake.CallsOf("inspect")), "one inspect: ", f.fake.Calls())
}

// --- the reset (qits-3021) ---------------------------------------------------------------------

func resets(git, artifacts, images int64) *protocol.NodeMirrorResets {
	return &protocol.NodeMirrorResets{Git: git, Artifacts: artifacts, Images: images}
}

func (f *fixture) resetsFile() string { return filepath.Join(f.stateDir, nodemirror.ResetsFile) }

func (f *fixture) readResets() string {
	b, err := os.ReadFile(f.resetsFile())
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

func (f *fixture) resetsExist() bool {
	_, err := os.Stat(f.resetsFile())
	return err == nil
}

func anyVolumeRm(calls [][]string) bool {
	return indexOf(calls, func(c []string) bool { return contains(c, "volume") && contains(c, "rm") }) >= 0
}

func TestAResetWithTheOptionOffRemovesTheStateVolumeKeepsTheRoutingVolumeAndIsRecorded(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, map[string]string{"qits.system.runner.mirror": "state"})
	f.fake.Volume(nodeGitVol, map[string]string{"qits.system.runner": target})
	f.mirrorAbsent()
	o := off()

	f.converge(&o, resets(1, 0, 0))

	vols := f.fake.Volumes()
	_, state := vols[stateVol]
	_, routed := vols[nodeGitVol]
	truth(t, !state, "the cache is gone")
	truth(t, routed, "running leases mount the routing volume")
	truth(t, len(f.fake.CallsOf("create")) == 0, "off: nothing comes back")
	eq(t, "", written(t, f.a.Written()), "leases clone from githost")
	eq(t, "{\"git\":1}\n", f.readResets())
	eq(t, *resets(1, 0, 0), f.a.Applied())
	eq(t, map[string]any{"git": int64(1), "artifacts": int64(0), "images": int64(0)}, f.check(&o).Data["resets"])

	before := len(f.fake.Calls())
	f.converge(&o, resets(1, 0, 0))
	truth(t, !anyVolumeRm(f.since(before)), "an applied generation is not applied again")
}

func TestAResetWithTheOptionOnEmptiesTheRoutingFirstThenRemovesMirrorAndVolumeAndClonesAfresh(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, map[string]string{"qits.system.runner.mirror": "state"})
	f.fake.Volume(nodeGitVol, map[string]string{"qits.system.runner": target})
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
	f.on(on())
	eq(t, routing, written(t, f.a.Written()))
	// the mirror the reset finds: gone stale (one inspect answer for every look, so the reconcile
	// after the reset sees it too, and replaces it)
	f.mirrorIs(staleStamp, "running", "healthy")
	before := len(f.fake.Calls())
	cfg := on()

	f.converge(&cfg, resets(1, 0, 0))

	calls := f.since(before)
	e := indexOf(calls, emptied)
	stopped := indexOf(calls, is("stop", "-t", "10", mirrorName))
	removed := indexOf(calls, is("rm", "-f", mirrorName))
	volumeGone := indexOf(calls, is("volume", "rm", stateVol))
	volumeBack := indexOf(calls, func(c []string) bool {
		return len(c) > 1 && c[0] == "volume" && c[1] == "create" && contains(c, stateVol)
	})
	created := indexOf(calls, func(c []string) bool { return c[0] == "create" })
	truth(t, e >= 0 && e < stopped, calls)
	truth(t, stopped < removed && removed < volumeGone, calls)
	truth(t, volumeGone < volumeBack && volumeBack < created, calls)
	eq(t, "", written(t, f.a.Written()), "githost until the fresh mirror is healthy and reachable")
	vols := f.fake.Volumes()
	_, state := vols[stateVol]
	_, routed := vols[nodeGitVol]
	truth(t, state, "a fresh, empty state volume")
	truth(t, routed)
	eq(t, *resets(1, 0, 0), f.a.Applied())
}

func TestAResetThatCannotRemoveTheVolumeRecordsNothingAndIsTriedAgainAtTheNextLook(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()
	f.fake.AnswerFor("volume-rm", stateVol, 1, "", "Error response from daemon: remove "+stateVol+": volume is in use")
	o := off()

	f.converge(&o, resets(1, 0, 0))

	eq(t, protocol.NodeMirrorResets{}, f.a.Applied())
	truth(t, !f.resetsExist())

	f.fake.AnswerFor("volume-rm", stateVol, 0, stateVol+"\n", "")
	f.converge(&o, resets(1, 0, 0))
	eq(t, *resets(1, 0, 0), f.a.Applied())
}

// qits-3545: a release lease or the preparer reads the state volume read-only; the reset waits for
// them and leaves the mirror and its routing alone meanwhile.
func TestAGitResetWaitsWhileAReleaseContainerMountsTheStateVolumeAndTouchesNothingMeanwhile(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, map[string]string{"qits.system.runner.mirror": "state"})
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
	f.on(on())
	eq(t, routing, written(t, f.a.Written()))
	f.fake.AnswerFor("ps", "{{.Names}}", 0, mirrorName+"\nqits-system-runner-lease-l1-r1\n", "")
	before := len(f.fake.Calls())
	cfg := on()

	f.converge(&cfg, resets(1, 0, 0))

	calls := f.since(before)
	truth(t, indexOf(calls, func(c []string) bool { return contains(c, "volume="+stateVol) }) >= 0, calls)
	truth(t, indexOf(calls, func(c []string) bool { return contains(c, "rm") }) < 0, calls)
	_, state := f.fake.Volumes()[stateVol]
	truth(t, state)
	eq(t, routing, written(t, f.a.Written()), "the mirror keeps serving while the reset waits")
	eq(t, protocol.NodeMirrorResets{}, f.a.Applied())

	f.fake.AnswerFor("ps", "{{.Names}}", 0, mirrorName+"\n", "")
	f.converge(&cfg, resets(1, 0, 0))
	eq(t, *resets(1, 0, 0), f.a.Applied(), "the mirror's own mount never holds it back")
}

func TestAGitResetWaitsWhileDockerCannotSayWhoMountsTheStateVolume(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, map[string]string{"qits.system.runner.mirror": "state"})
	f.mirrorAbsent()
	f.fake.AnswerFor("ps", "{{.Names}}", 1, "", "Cannot connect to the Docker daemon")
	o := off()

	f.converge(&o, resets(1, 0, 0))

	_, state := f.fake.Volumes()[stateVol]
	truth(t, state)
	eq(t, protocol.NodeMirrorResets{}, f.a.Applied())
}

func TestAForeignContainerUnderTheNameRefusesTheResetAndIsLeftAlone(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, map[string]string{"qits.system.runner.mirror": "state"})
	f.fake.AnswerFor("inspect", mirrorName, 0, "<no value>|running|\n", "")
	o := off()

	f.converge(&o, resets(1, 0, 0))

	truth(t, len(f.fake.CallsOf("rm")) == 0, f.fake.Calls())
	_, state := f.fake.Volumes()[stateVol]
	truth(t, state)
	eq(t, protocol.NodeMirrorResets{}, f.a.Applied())
}

func TestTheAppliedGenerationOutlivesTheProcessAndAnAbsentOrUnreadableRecordIsZero(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()
	eq(t, protocol.NodeMirrorResets{}, f.a.Applied(), "no record: generation 0")
	o := off()
	f.converge(&o, resets(4, 0, 0))

	f.a = f.area()
	eq(t, *resets(4, 0, 0), f.a.Applied())
	before := len(f.fake.Calls())
	f.converge(&o, resets(4, 0, 0))
	truth(t, !anyVolumeRm(f.since(before)), "a restart does not reset again")

	if err := os.WriteFile(f.resetsFile(), []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	eq(t, protocol.NodeMirrorResets{}, f.area().Applied())
}

func TestNoResetAskedTouchesNoVolume(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, map[string]string{"qits.system.runner.mirror": "state"})
	f.mirrorAbsent()
	o := off()

	f.converge(&o, nil)
	f.converge(&o, &protocol.NodeMirrorResets{})

	_, state := f.fake.Volumes()[stateVol]
	truth(t, state)
	truth(t, !f.resetsExist())
}

// --- names and reporting ------------------------------------------------------------------------

// Java splits teardownContainers and teardownVolumes; the Go Teardown is one
// list, containers first. A helper that timed out is added after the bases
// (see TestAWriteThatTimedOutBlocksNoLaterOneByItsNameAndIsRemoved).
func TestItsNamesAreDerivedAndItsTeardownRemovesContainersBeforeVolumes(t *testing.T) {
	f := newFixture(t)
	eq(t, mirrorName, f.a.Container())
	eq(t, stateVol, f.a.StateVolume())
	eq(t, nodeGitVol, f.a.NodeGitVolume())
	eq(t, artsVol, f.a.ArtifactsVolume())
	eq(t, imagesVol, f.a.ImagesVolume())
	eq(t, []runner.TeardownItem{
		{Kind: runner.TeardownContainer, Name: mirrorName},
		{Kind: runner.TeardownContainer, Name: writerBase},
		{Kind: runner.TeardownContainer, Name: proberBase},
		{Kind: runner.TeardownVolume, Name: stateVol}, {Kind: runner.TeardownVolume, Name: oldVol},
		{Kind: runner.TeardownVolume, Name: artsVol},
		{Kind: runner.TeardownVolume, Name: imagesVol},
		{Kind: runner.TeardownVolume, Name: nodeGitVol},
	}, f.a.Teardown())
}

func TestTheHealthCheckReportsTheMirrorsStateAndIsAlwaysOk(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()
	absent := f.check(nil)
	truth(t, absent.OK)
	eq(t, "absent", absent.Data["state"])
	eq(t, false, absent.Data["option"])

	f.mirrorIs(f.stamp(on(), gateway), "running", "unhealthy")
	cfg := on()
	unhealthy := f.check(&cfg)
	truth(t, unhealthy.OK, "a mirror that is down never quarantines the target")
	eq(t, "unhealthy", unhealthy.Data["state"])
	eq(t, "unwritten", unhealthy.Data["routing"])

	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
	f.on(on())
	healthy := f.check(&cfg)
	eq(t, "healthy", healthy.Data["state"])
	eq(t, "mirror", healthy.Data["routing"])
	truth(t, !strings.Contains(stringOf(healthy.Data), secret))
	truth(t, !strings.Contains(healthy.Detail, secret))
	truth(t, len(f.a.Checks()) == 1 && f.a.Checks()[0].Name() == "nodeMirror")
}

// --- the artifacts part (qits-3004): the container --------------------------------------------

func TestBothOnCreatesOneMirrorWithBothVolumesBothFlagsAndBothUrls(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()

	f.on(both())

	create := f.fake.CallsOf("create")[0]
	truth(t, contains(create, stateVol+":/var/lib/qits-mirror-node"), create)
	truth(t, contains(create, artsVol+":/var/lib/qits-mirror-node-artifacts"), create)
	for _, env := range []string{"QITS_MIRROR_NODE_GIT=true", "QITS_MIRROR_NODE_ARTIFACTS=true",
		"QITS_MIRROR_NODE_REGISTRY_URL=" + registryURL, "QITS_MIRROR_NODE_MIRROR_URL=" + mirrorURL,
		"QITS_MIRROR_NODE_ARTIFACTS_DIR=/var/lib/qits-mirror-node-artifacts", "QITS_MIRROR_NODE_GITHOST_URL=" + githost} {
		truth(t, contains(create, env), env, " in ", create)
	}
	eq(t, map[string]string{"qits.system.runner.mirror": "state"}, f.fake.Volumes()[stateVol])
	eq(t, map[string]string{"qits.system.runner.mirror": "artifacts"}, f.fake.Volumes()[artsVol])
}

func TestAGitOnlyMirrorCarriesNoArtifactsKeyAndNoArtifactsVolume(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()

	f.on(on())

	create := strings.Join(f.fake.CallsOf("create")[0], " ")
	truth(t, !strings.Contains(create, "ARTIFACTS"), create)
	truth(t, !strings.Contains(create, "QITS_MIRROR_NODE_GIT="), create)
	_, arts := f.fake.Volumes()[artsVol]
	truth(t, !arts)
}

func TestTurningArtifactsOffKeepsItsVolumeEmptiesItsFileAndReplacesTheMirror(t *testing.T) {
	f := newFixture(t)
	f.mirrorIs(f.stamp(both(), gateway), "running", "healthy")
	f.fake.Volume(artsVol, map[string]string{"qits.system.runner.mirror": "artifacts"})
	f.on(both())
	eq(t, artifactsEnv, written(t, f.a.WrittenArtifacts()))

	f.on(on())

	truth(t, f.has("rm", "-f", mirrorName), "another stamp: ", f.fake.Calls())
	eq(t, 1, len(f.fake.CallsOf("create")))
	_, arts := f.fake.Volumes()[artsVol]
	truth(t, arts, "turned off, the cache stays")
	eq(t, "", written(t, f.a.WrittenArtifacts()))
	eq(t, "", f.lastWrittenArtifacts())
	eq(t, map[string]string{}, f.a.LeaseArtifacts())
	truth(t, !contains(f.fake.CallsOf("create")[0], artsVol+":/var/lib/qits-mirror-node-artifacts"),
		"an off option's volume is not mounted")
}

func TestTheStampMovesWithEitherOptionAndBothUrls(t *testing.T) {
	f := newFixture(t)
	b := f.stamp(both(), gateway)
	truth(t, f.stamp(on(), gateway) != b)
	truth(t, f.stamp(artifactsOnly(), gateway) != b)
	otherRegistry := both()
	otherRegistry.RegistryURL = p("https://registry.qits.example.org")
	otherMirror := both()
	otherMirror.MirrorURL = p("https://mirror.qits.example.org")
	truth(t, b != f.stamp(otherRegistry, gateway))
	truth(t, b != f.stamp(otherMirror, gateway))
	eq(t, b, f.stamp(both(), gateway))
}

func TestAnArtifactsOptionWithoutPlainHttpsBasesIsRefused(t *testing.T) {
	noRegistry := both()
	noRegistry.RegistryURL = nil
	hostile := artifactsOnly()
	hostile.MirrorURL = p("https://mirror.qits.example.eu\nX=1")
	truth(t, nodemirror.Refusal(noRegistry) != "")
	truth(t, nodemirror.Refusal(hostile) != "")
	eq(t, "", nodemirror.Refusal(both()))
}

func TestAnArtifactsResetEmptiesTheRoutingRemovesOnlyTheArtifactsVolumeAndKeepsTheGitState(t *testing.T) {
	f := newFixture(t)
	f.fake.VolumeAt(stateVol, nodemirror.GitDirectory, map[string]string{"qits.system.runner.mirror": "state"})
	f.fake.Volume(artsVol, map[string]string{"qits.system.runner.mirror": "artifacts"})
	f.fake.Volume(nodeGitVol, map[string]string{"qits.system.runner": target})
	f.mirrorIs(f.stamp(both(), gateway), "running", "healthy")
	f.on(both())
	eq(t, artifactsEnv, written(t, f.a.WrittenArtifacts()))
	// what the reconcile after the reset finds: gone stale, so it is created afresh
	f.mirrorIs(staleStamp, "running", "healthy")
	before := len(f.fake.Calls())
	cfg := both()

	f.converge(&cfg, resets(0, 1, 0))

	calls := f.since(before)
	e := indexOf(calls, func(c []string) bool {
		return contains(c, nodemirror.ArtifactsArg0) && contains(c, nodemirror.ArtifactsEnv+"=")
	})
	stopped := indexOf(calls, is("stop", "-t", "10", mirrorName))
	volumeGone := indexOf(calls, is("volume", "rm", artsVol))
	created := indexOf(calls, func(c []string) bool { return c[0] == "create" })
	truth(t, e >= 0 && e < stopped && stopped < volumeGone, calls)
	truth(t, volumeGone < created, calls)
	eq(t, -1, indexOf(calls, is("volume", "rm", stateVol)), "git kept")
	eq(t, -1, indexOf(calls, is("volume", "rm", nodeGitVol)))
	vols := f.fake.Volumes()
	_, state := vols[stateVol]
	_, routed := vols[nodeGitVol]
	_, arts := vols[artsVol]
	truth(t, state, "the git mirror keeps its clones")
	truth(t, routed, "running leases mount the routing volume")
	truth(t, arts, "a fresh, empty artifacts volume")
	eq(t, *resets(0, 1, 0), f.a.Applied())
	eq(t, "{\"git\":0,\"artifacts\":1}\n", f.readResets())
	eq(t, "", written(t, f.a.WrittenArtifacts()), "the platform until the fresh mirror is ready")
	eq(t, map[string]string{}, f.a.LeaseArtifacts())
	eq(t, map[string]any{"git": int64(0), "artifacts": int64(1), "images": int64(0)}, f.check(&cfg).Data["resets"])

	again := len(f.fake.Calls())
	f.converge(&cfg, resets(0, 1, 0))
	truth(t, !anyVolumeRm(f.since(again)), "an applied generation is not applied again")
}

func TestAGitResetNeverTouchesTheArtifactsVolumeAndKeepsTheArtifactsGeneration(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, map[string]string{"qits.system.runner.mirror": "state"})
	f.fake.Volume(artsVol, map[string]string{"qits.system.runner.mirror": "artifacts"})
	f.mirrorAbsent()
	o := off()
	f.converge(&o, resets(0, 2, 0))
	_, arts := f.fake.Volumes()[artsVol]
	truth(t, !arts)
	f.fake.Volume(artsVol, map[string]string{"qits.system.runner.mirror": "artifacts"})

	f.converge(&o, resets(1, 2, 0))

	vols := f.fake.Volumes()
	_, state := vols[stateVol]
	_, arts = vols[artsVol]
	truth(t, !state, "the git cache is gone")
	truth(t, arts, "the artifacts cache is not")
	eq(t, *resets(1, 2, 0), f.a.Applied())
	eq(t, *resets(1, 2, 0), f.area().Applied(), "both kept across a restart")
}

func TestAnArtifactsResetThatCannotRemoveTheVolumeRecordsNothing(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()
	f.fake.AnswerFor("volume-rm", artsVol, 1, "", "Error response from daemon: volume is in use")
	o := off()

	f.converge(&o, resets(0, 1, 0))

	eq(t, protocol.NodeMirrorResets{}, f.a.Applied())
	truth(t, !f.resetsExist())
}

// --- the image part (qits-3005) ----------------------------------------------------------------

func volumeRemoved(f *fixture, volume string) bool { return f.has("volume", "rm", volume) }

func TestAnImagesOnlyMirrorBindsTheBuildGatewayMountsTheImageCacheAndRoutesNothing(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()

	f.on(imagesOnly())

	create := f.mirrorCreate()
	eq(t, "host", create[indexOfArg(create, "--network")+1], "still the host network")
	truth(t, contains(create, imagesVol+":/var/lib/qits-mirror-node-images"), create)
	truth(t, !contains(create, stateVol+":/var/lib/qits-mirror-node"), "no git state")
	truth(t, !contains(create, artsVol+":/var/lib/qits-mirror-node-artifacts"), "no artifacts cache")
	for _, env := range []string{"QITS_MIRROR_NODE_GIT=false", "QITS_MIRROR_NODE_IMAGES=true",
		"QITS_MIRROR_NODE_REGISTRY_URL=" + registryURL, "QITS_MIRROR_NODE_IMAGE_MIRROR_URL=" + imageMirrorURL,
		"QITS_MIRROR_NODE_IMAGES_BIND_ADDRESS=" + buildGW, "QITS_MIRROR_NODE_IMAGES_PORT=47381",
		"QITS_MIRROR_NODE_IMAGES_DIR=/var/lib/qits-mirror-node-images"} {
		truth(t, contains(create, env), env, " in ", create)
	}
	for _, a := range create {
		truth(t, !strings.HasPrefix(a, "QITS_MIRROR_NODE_GITHOST_URL=") && !strings.HasPrefix(a, "QITS_MIRROR_NODE_ARTIFACTS") &&
			!strings.HasPrefix(a, "QITS_MIRROR_NODE_MIRROR_URL="), "neither git's nor artifacts' keys: ", create)
	}
	eq(t, 1, f.plane.ensures, "the build network is ensured before its gateway is read")
	truth(t, f.has("network", "inspect", "--format", "{{range .IPAM.Config}}{{.Gateway}} {{end}}", buildNet), f.fake.Calls())
	eq(t, map[string]string{"qits.system.runner.mirror": "images"}, f.fake.Volumes()[imagesVol])
	_, state := f.fake.Volumes()[stateVol]
	truth(t, !state)

	// healthy: neither routing file names the mirror, and nothing is probed for them
	f.mirrorIs(f.stamp3(imagesOnly(), gateway, buildGW), "running", "healthy")
	f.on(imagesOnly())
	eq(t, "", written(t, f.a.Written()), "an images-only mirror routes no git")
	eq(t, "", written(t, f.a.WrittenArtifacts()), "nor artifacts")
	eq(t, map[string]string{}, f.a.LeaseArtifacts())
	eq(t, 0, len(f.probe.all()), f.probe.all())
	// Java's nodeCache is NodeCache(gateway, registry host, mirror host); the Go
	// ImageCacheGateway is the gateway alone (the build plane derives the hosts).
	cfg := imagesOnly()
	eq(t, buildGW, f.a.ImageCacheGateway(&cfg))
}

func indexOfArg(call []string, arg string) int {
	for i, a := range call {
		if a == arg {
			return i
		}
	}
	return -1
}

func TestGitAndImagesRunOneContainerWithBothVolumesAndTheGitRouting(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()

	f.on(gitAndImages())

	create := f.mirrorCreate()
	truth(t, contains(create, stateVol+":/var/lib/qits-mirror-node"), create)
	truth(t, contains(create, imagesVol+":/var/lib/qits-mirror-node-images"), create)
	for _, env := range []string{"QITS_MIRROR_NODE_GIT=true", "QITS_MIRROR_NODE_IMAGES=true",
		"QITS_MIRROR_NODE_BIND_ADDRESS=" + gateway, "QITS_MIRROR_NODE_PORT=47380", "QITS_MIRROR_NODE_GITHOST_URL=" + githost,
		"QITS_MIRROR_NODE_IMAGES_BIND_ADDRESS=" + buildGW, "QITS_MIRROR_NODE_IMAGES_PORT=47381"} {
		truth(t, contains(create, env), env, " in ", create)
	}
	eq(t, 1, len(f.fake.CallsOf("create")), "one container serves both")

	f.mirrorIs(f.stamp3(gitAndImages(), gateway, buildGW), "running", "healthy")
	f.on(gitAndImages())
	eq(t, routing, written(t, f.a.Written()), "git still routes through it")
	cfg := gitAndImages()
	truth(t, f.a.ImageCacheGateway(&cfg) != "")
}

func TestAllOffRemovesTheContainerAndKeepsEveryVolume(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, map[string]string{"qits.system.runner.mirror": "state"})
	f.fake.Volume(imagesVol, map[string]string{"qits.system.runner.mirror": "images"})
	f.mirrorIs(f.stamp3(gitAndImages(), gateway, buildGW), "running", "healthy")

	f.on(off())

	truth(t, f.has("rm", "-f", mirrorName), f.fake.Calls())
	vols := f.fake.Volumes()
	_, state := vols[stateVol]
	_, images := vols[imagesVol]
	truth(t, state && images)
	truth(t, len(f.fake.CallsOf("create")) == 0)
	o, gi := off(), gitAndImages()
	eq(t, "", f.a.ImageCacheGateway(&o))
	eq(t, "", f.a.ImageCacheGateway(&gi), "nothing built while off")
}

func TestWithoutImagesTheMirrorNeverAsksForTheBuildNetworkAndTheBuilderGetsNoCache(t *testing.T) {
	f := newFixture(t)
	eq(t, f.stamp(on(), gateway), f.stamp3(on(), gateway, ""))
	f.mirrorAbsent()

	f.on(on())

	eq(t, 0, f.plane.ensures)
	for _, a := range f.mirrorCreate() {
		truth(t, !strings.HasPrefix(a, "QITS_MIRROR_NODE_IMAGES"), a)
	}
	_, images := f.fake.Volumes()[imagesVol]
	truth(t, !images)
	o, b := on(), both()
	eq(t, "", f.a.ImageCacheGateway(&o), "no image cache for the builder while images is off")
	eq(t, "", f.a.ImageCacheGateway(&b), "nor for artifacts")
}

func TestTheStampMovesWhenImagesTogglesAndWithTheBuildGatewayAndTheImageMirror(t *testing.T) {
	f := newFixture(t)
	gitOnly := f.stamp(on(), gateway)
	b := f.stamp3(gitAndImages(), gateway, buildGW)
	truth(t, gitOnly != b, "turning images on replaces the mirror")
	truth(t, b != f.stamp3(imagesOnly(), gateway, buildGW), "git off")
	truth(t, b != f.stamp3(gitAndImages(), gateway, "172.31.9.1"), "a moved gateway")
	otherMirror := gitAndImages()
	otherMirror.ImageMirrorURL = p("https://mirror.qits.example.org")
	truth(t, b != f.stamp3(otherMirror, gateway, buildGW))
	truth(t, !strings.Contains(b, secret))
}

func TestABuildNetworkThatCannotBeMadeRunsNoMirror(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()
	f.plane.answer = "could not create the build network " + buildNet + ": boom"

	f.on(imagesOnly())

	truth(t, len(f.fake.CallsOf("create")) == 0, f.fake.Calls())
	cfg := imagesOnly()
	eq(t, "", f.a.ImageCacheGateway(&cfg))
}

func TestAnImagesResetRemovesOnlyTheImageCacheAndRecordsItsGeneration(t *testing.T) {
	f := newFixture(t)
	f.fake.VolumeAt(stateVol, nodemirror.GitDirectory, map[string]string{"qits.system.runner.mirror": "state"})
	f.fake.Volume(artsVol, map[string]string{"qits.system.runner.mirror": "artifacts"})
	f.fake.Volume(imagesVol, map[string]string{"qits.system.runner.mirror": "images"})
	f.fake.Volume(nodeGitVol, map[string]string{"qits.system.runner": target})
	f.mirrorIs(f.stamp3(gitAndImages(), gateway, buildGW), "running", "healthy")
	f.on(gitAndImages())
	eq(t, routing, written(t, f.a.Written()))
	f.mirrorIs(staleStamp, "running", "healthy")
	before := len(f.fake.Calls())
	cfg := gitAndImages()

	f.converge(&cfg, resets(0, 0, 1))

	calls := f.since(before)
	truth(t, indexOf(calls, is("rm", "-f", mirrorName)) >= 0, calls)
	truth(t, indexOf(calls, is("volume", "rm", imagesVol)) >= 0, calls)
	truth(t, indexOf(calls, is("volume", "rm", stateVol)) < 0, "the git state stays: ", calls)
	truth(t, indexOf(calls, is("volume", "rm", artsVol)) < 0, "and artifacts'")
	eq(t, "", written(t, f.a.Written()), "git goes back to githost while the mirror is replaced")
	_, images := f.fake.Volumes()[imagesVol]
	truth(t, images, "a fresh, empty image cache")
	truth(t, indexOf(calls, func(c []string) bool { return c[0] == "create" }) >= 0, "started again: on")
	eq(t, *resets(0, 0, 1), f.a.Applied())
	eq(t, "{\"git\":0,\"images\":1}\n", f.readResets())
	eq(t, map[string]any{"git": int64(0), "artifacts": int64(0), "images": int64(1)}, f.check(&cfg).Data["resets"])
}

func TestAGitOrArtifactsResetNeverRemovesTheImageCacheAndKeepsItsGeneration(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, map[string]string{"qits.system.runner.mirror": "state"})
	f.fake.Volume(imagesVol, map[string]string{"qits.system.runner.mirror": "images"})
	f.mirrorAbsent()
	o := off()
	f.converge(&o, resets(0, 0, 4))
	truth(t, volumeRemoved(f, imagesVol))
	f.fake.Volume(imagesVol, map[string]string{"qits.system.runner.mirror": "images"})
	before := len(f.fake.Calls())

	f.converge(&o, resets(1, 2, 4))

	calls := f.since(before)
	truth(t, indexOf(calls, is("volume", "rm", stateVol)) >= 0, calls)
	truth(t, indexOf(calls, is("volume", "rm", artsVol)) >= 0, calls)
	truth(t, indexOf(calls, is("volume", "rm", imagesVol)) < 0, "the image cache stays")
	_, images := f.fake.Volumes()[imagesVol]
	truth(t, images)
	eq(t, *resets(1, 2, 4), f.a.Applied(), "images' generation is kept")
	eq(t, "{\"git\":1,\"artifacts\":2,\"images\":4}\n", f.readResets())
}

func TestAnOldRecordReadsImagesAsZero(t *testing.T) {
	f := newFixture(t)
	if err := os.WriteFile(f.resetsFile(), []byte("{\"git\":3,\"artifacts\":1}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.mirrorAbsent()
	f.a = f.area()
	eq(t, *resets(3, 1, 0), f.a.Applied())
	o := off()

	f.converge(&o, resets(3, 1, 1))

	truth(t, !volumeRemoved(f, stateVol), "git generation 3 was applied already")
	truth(t, !volumeRemoved(f, artsVol), "artifacts generation 1 too")
	truth(t, volumeRemoved(f, imagesVol), f.fake.Calls())
	eq(t, "{\"git\":3,\"artifacts\":1,\"images\":1}\n", f.readResets())
}

func TestTheHealthCheckReportsTheImagePart(t *testing.T) {
	f := newFixture(t)
	f.mirrorAbsent()
	f.on(imagesOnly())
	cfg := imagesOnly()

	report := f.check(&cfg)

	truth(t, report.OK)
	images := report.Data["images"].(map[string]any)
	eq(t, true, images["on"])
	eq(t, false, images["ready"], "absent is not ready")
	eq(t, buildGW, images["buildGateway"])
	eq(t, imagesVol, images["volume"])
	eq(t, true, images["builder"], "the builder pulls through it")
	eq(t, map[string]any{"git": int64(0), "artifacts": int64(0), "images": int64(0)}, report.Data["resets"])
	truth(t, strings.Contains(report.Detail, "images not ready"), report.Detail)
	truth(t, !strings.Contains(stringOf(report.Data), secret))

	f.mirrorIs(f.stamp3(imagesOnly(), gateway, buildGW), "running", "healthy")
	healthy := f.check(&cfg).Data["images"].(map[string]any)
	eq(t, true, healthy["ready"])
	o := on()
	eq(t, false, f.check(&o).Data["images"].(map[string]any)["on"])
}

func TestAnImagesOptionWithoutPlainHttpsBasesIsRefusedAndNeedsNoGitUrls(t *testing.T) {
	eq(t, "", nodemirror.Refusal(imagesOnly()), "git urls are git's alone")
	eq(t, "", nodemirror.Refusal(gitAndImages()))
	noImageMirror := imagesOnly()
	noImageMirror.ImageMirrorURL, noImageMirror.MirrorURL = nil, p(mirrorURL)
	truth(t, nodemirror.Refusal(noImageMirror) != "", "mirrorUrl is artifacts'")
	hostile := imagesOnly()
	hostile.ImageMirrorURL = p("https://mirror\"x")
	truth(t, nodemirror.Refusal(hostile) != "")
}

// --- the Go module prefix (qits-3357) -----------------------------------------------------------

func envGet(env []nodemirror.KV, key string) (string, bool) {
	for _, kv := range env {
		if kv.Key == key {
			return kv.Value, true
		}
	}
	return "", false
}

func TestTheGoModulePrefixIsPassedOnlyWhileArtifactsIsOnAndOnlyWhenSent(t *testing.T) {
	key := "QITS_MIRROR_NODE_GO_MODULE_PREFIX"
	v, _ := envGet(nodemirror.Environment(withPrefix(both(), p("qits.example.eu")), gateway, ""), key)
	eq(t, "qits.example.eu", v)
	v, _ = envGet(nodemirror.Environment(withPrefix(artifactsOnly(), p("qits.example.eu")), gateway, ""), key)
	eq(t, "qits.example.eu", v)
	_, has := envGet(nodemirror.Environment(both(), gateway, ""), key)
	truth(t, !has, "a host before it")
	_, has = envGet(nodemirror.Environment(withPrefix(on(), p("qits.example.eu")), gateway, ""), key)
	truth(t, !has, "artifacts off")
	_, has = envGet(nodemirror.Environment(withPrefix(gitAndImages(), p("qits.example.eu")), gateway, buildGW), key)
	truth(t, !has, "images without artifacts")
}

func TestTheStampMovesWithTheGoModulePrefixAndHoldsWithoutIt(t *testing.T) {
	f := newFixture(t)
	before := f.stamp(both(), gateway)
	eq(t, before, f.stamp(withPrefix(both(), nil), gateway), "absent: unchanged")
	with := f.stamp(withPrefix(both(), p("qits.example.eu")), gateway)
	truth(t, before != with)
	truth(t, with != f.stamp(withPrefix(both(), p("qits.example.org")), gateway))
	eq(t, f.stamp(on(), gateway), f.stamp(withPrefix(on(), p("qits.example.eu")), gateway),
		"artifacts off: the prefix shapes nothing")
}

func TestAMalformedGoModulePrefixIsRefused(t *testing.T) {
	for _, bad := range []string{"", "localhost", "Qits.example.eu", "qits.example.eu\nX=1", "https://qits.example.eu"} {
		truth(t, nodemirror.Refusal(withPrefix(both(), p(bad))) != "", bad)
	}
	eq(t, "", nodemirror.Refusal(withPrefix(both(), p("qits.example.eu"))))
	eq(t, "", nodemirror.Refusal(withPrefix(on(), p("not checked while artifacts is off"))))
}

func TestANewGoModulePrefixReplacesTheMirrorWithTheRoutingEmptiedFirst(t *testing.T) {
	f := newFixture(t)
	f.fake.Volume(stateVol, map[string]string{"qits.system.runner.mirror": "state"})
	f.fake.Volume(artsVol, map[string]string{"qits.system.runner.mirror": "artifacts"})
	f.mirrorIs(f.stamp(both(), gateway), "running", "healthy")
	f.on(both())
	eq(t, routing, written(t, f.a.Written()))
	before := len(f.fake.Calls())

	f.on(withPrefix(both(), p("qits.example.eu")))

	calls := f.since(before)
	e := indexOf(calls, emptied)
	s := indexOf(calls, is("stop", "-t", "10", mirrorName))
	truth(t, e >= 0 && e < s, "routing emptied before the mirror stops: ", calls)
	truth(t, indexOf(calls, func(c []string) bool {
		return contains(c, mirrorName) && contains(c, "QITS_MIRROR_NODE_GO_MODULE_PREFIX=qits.example.eu")
	}) >= 0, "the new mirror carries the prefix: ", calls)
}

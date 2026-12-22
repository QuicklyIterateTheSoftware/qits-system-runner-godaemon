package selfupdate

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// The Updater in isolation, ported from the toolkit's SelfUpdateTest: the pull
// is the runner's own client pair, never the bearer; a successor is the
// container contract on the Upgrade's image; it removes its predecessors and
// their images.

const (
	clientID     = "system-runner-r1"
	clientSecret = "s3cr3t-client-secret"
	selfID       = "0123456789ab"
	ownVersion   = "2026.1.1"
	next         = "2026.1.2"
	nextImage    = "registry.example:5000/qits/qits-system-runner:" + next
	oldImage     = "registry.example:5000/qits/qits-system-runner:2026.1.0"
	created      = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
)

var fast = Timing{FirstRetry: 100 * time.Millisecond, MaxRetry: 400 * time.Millisecond,
	Successor: 3 * time.Second, PredecessorWait: 3 * time.Second, Poll: 50 * time.Millisecond}

type rig struct {
	fake *fakeDocker
	said *lines
	env  runner.Env
	u    *Updater
}

func pair() (string, string, bool) { return clientID, clientSecret, true }

func newRig(t *testing.T, fake *fakeDocker, self string, opts ...Option) *rig {
	t.Helper()
	said := &lines{}
	env := runner.Env{
		Settings: settings.Settings{RunnerID: "r1", SelfUpdate: true, StateDir: t.TempDir(), RolloverTimeout: 3 * time.Second},
		Version:  ownVersion, Docker: fake.docker(10 * time.Second), Log: said.logger(),
	}
	u := New(env, func() bool { return true }, nil, append([]Option{WithSelf(self), WithTiming(fast), WithClient(pair)}, opts...)...)
	t.Cleanup(func() {
		u.Halt()
		u.AwaitHalted(10 * time.Second)
	})
	return &rig{fake: fake, said: said, env: env, u: u}
}

func upgrade(version, image string, sha *string) protocol.Upgrade {
	return protocol.Upgrade{Version: &version, Image: &image, SHA256: sha}
}

func TestAPullLogsInWithTheRunnersOwnClientPairNeverAJwt(t *testing.T) {
	fake := newFakeDocker()
	r := newRig(t, fake, "")
	failure := r.u.pull(context.Background(), upgrade(next, nextImage, nil))
	equal(t, "", failure)
	check(t, len(fake.configs) == 1, fake.configs)
	var doc map[string]map[string]map[string]string
	check(t, json.Unmarshal([]byte(fake.configs[0]), &doc) == nil, fake.configs[0])
	got := doc["auths"]["registry.example:5000"]["auth"]
	equal(t, base64.StdEncoding.EncodeToString([]byte(clientID+":"+clientSecret)), got)
	pull := fake.callsOf("--config")[0]
	_, err := os.Stat(pull[1])
	check(t, os.IsNotExist(err), "the throwaway config directory is removed", pull)
	check(t, strings.HasPrefix(filepath.Base(pull[1]), "qits-system-runner-pull-"), pull)
	equal(t, []string{"pull", nextImage}, pull[2:])
}

func TestAPullFailureNeverEchoesTheClientSecret(t *testing.T) {
	fake := newFakeDocker()
	auth := base64.StdEncoding.EncodeToString([]byte(clientID + ":" + clientSecret))
	fake.answer("pull", 1, "", "unauthorized: the identity provider refused "+clientSecret+" ("+auth+")")
	r := newRig(t, fake, "")
	failure := r.u.pull(context.Background(), upgrade(next, nextImage, nil))
	check(t, failure != "" && !strings.Contains(failure, clientSecret) && !strings.Contains(failure, auth), failure)
	check(t, strings.Contains(failure, "[redacted]"), failure)
}

func TestANotRegisteredRunnerHasNoLoginToPullWith(t *testing.T) {
	r := newRig(t, newFakeDocker(), "", WithClient(func() (string, string, bool) { return "", "", false }))
	equal(t, "the runner is not registered yet, so it has no login to pull with",
		r.u.pull(context.Background(), upgrade(next, nextImage, nil)))
	equal(t, 0, len(r.fake.allCalls()))
}

// A cold pull outlives DOCKER_TIMEOUT routinely: it runs under the pull deadline.
func TestThePullRunsUnderThePullDeadlineNotTheGeneralOne(t *testing.T) {
	fake := newFakeDocker()
	r := newRig(t, fake, "")
	r.u.docker.Deadline = time.Second
	r.u.docker.PullDeadline = 30 * time.Minute
	equal(t, "", r.u.pull(context.Background(), upgrade(next, nextImage, nil)))
	equal(t, []time.Duration{30 * time.Minute}, fake.deadlines)
}

func TestADigestIsCheckedWhenTheHostSentOneAndABlankOneIsNone(t *testing.T) {
	fake := newFakeDocker()
	fake.answer("image-inspect", 0, `["registry.example:5000/qits/qits-system-runner@sha256:abc"]`+"\n", "")
	r := newRig(t, fake, "")
	good, bad, blank := "ABC", "sha256:def", "  "
	equal(t, "", r.u.pull(context.Background(), upgrade(next, nextImage, &good)))
	failure := r.u.pull(context.Background(), upgrade(next, nextImage, &bad))
	check(t, strings.HasPrefix(failure, "the pulled image is not sha256:def (docker knows it as ["), failure)
	before := len(fake.callsOf("image"))
	equal(t, "", r.u.pull(context.Background(), upgrade(next, nextImage, &blank)))
	equal(t, before, len(fake.callsOf("image")), "a blank sha256 is no digest to check")
}

func TestASupersededRetirementTouchesNothingButItsOwnRestartPolicy(t *testing.T) {
	fake := newFakeDocker()
	r := newRig(t, fake, "selfid")
	r.u.Leave(context.Background())
	reason := "operator retirement"
	check(t, r.u.Retire(context.Background(), protocol.Retire{Reason: &reason}))
	equal(t, [][]string{{"update", "--restart=no", "selfid"}}, fake.allCalls())
}

func TestARunnerOutsideAContainerLeavesWithoutDocker(t *testing.T) {
	fake := newFakeDocker()
	r := newRig(t, fake, "")
	r.u.Leave(context.Background())
	r.u.Upgrade(context.Background(), upgrade(next, nextImage, nil), nil)
	time.Sleep(50 * time.Millisecond)
	equal(t, 0, len(fake.allCalls()))
	check(t, strings.Contains(r.said.String(), "cannot start a successor; it pulls nothing and serves"), r.said.String())
}

func TestADeployerManagedRunnerIgnoresEveryUpgrade(t *testing.T) {
	fake := newFakeDocker()
	runnerContainer(fake)
	r := newRig(t, fake, selfID)
	r.u.env.Settings.SelfUpdate = false
	r.u.Upgrade(context.Background(), upgrade(next, nextImage, nil), nil)
	time.Sleep(100 * time.Millisecond)
	equal(t, 0, len(fake.allCalls()))
	check(t, strings.Contains(r.said.String(), "QITS_SYSTEM_RUNNER_SELF_UPDATE=false"), r.said.String())
	reason := "x"
	check(t, r.u.Retire(context.Background(), protocol.Retire{Reason: &reason}), "no upgrade was taken up")
}

// With no rollover pending, an Upgrade to its own version is nothing to do, and
// leaves intake alone; an unreadable one starts nothing and stays draining.
func TestWithNothingPendingAnUpgradeToItsOwnVersionOrAnUnreadableOneChangesNothing(t *testing.T) {
	fake := newFakeDocker()
	r := newRig(t, fake, selfID)
	own, unreadable := &fakeIntake{}, &fakeIntake{}
	r.u.Upgrade(context.Background(), upgrade(ownVersion, nextImage, nil), own)
	r.u.Upgrade(context.Background(), upgrade("2;rm", nextImage, nil), unreadable)
	r.u.Upgrade(context.Background(), protocol.Upgrade{Version: protocol.Ptr(next)}, unreadable)
	time.Sleep(100 * time.Millisecond)
	equal(t, 0, len(fake.allCalls()))
	equal(t, [2]int32{0, 0}, own.counts(), "its own version touches intake not at all")
	check(t, unreadable.draining(), "an unreadable Upgrade stays draining, as before")
	check(t, strings.Contains(r.said.String(), "which it already is"), r.said.String())
	reason := "x"
	check(t, r.u.Retire(context.Background(), protocol.Retire{Reason: &reason}))
}

// fakeIntake is the session's intake: drains and serves counted.
type fakeIntake struct{ drains, serves atomic.Int32 }

func (i *fakeIntake) Drain()           { i.drains.Add(1) }
func (i *fakeIntake) Serve()           { i.serves.Add(1) }
func (i *fakeIntake) counts() [2]int32 { return [2]int32{i.drains.Load(), i.serves.Load()} }
func (i *fakeIntake) draining() bool   { return i.drains.Load() > 0 && i.serves.Load() == 0 }

// qits-4786: the pin moved to an image that was deleted and then back. The
// pull fails while the runner still serves (it never drained), and the
// rollover to the deleted tag is called off: no pull, no retry, no frame.
func TestAPinBackAtItsOwnVersionCallsAFailingRolloverOff(t *testing.T) {
	fake := newFakeDocker()
	fake.answer("pull", 1, "", "Error response from daemon: manifest unknown")
	host := &recorder{}
	r := newRig(t, fake, selfID, WithSender(host))
	intake := &fakeIntake{}
	r.u.Upgrade(context.Background(), upgrade(next, nextImage, nil), intake)
	waitFor(t, "the failed rollover", func() bool { return strings.Contains(r.said.String(), "could not roll over to") })
	check(t, strings.Contains(r.said.String(), "still serving, retrying in"), r.said.String())
	equal(t, [2]int32{0, 0}, intake.counts(), "a failing pull never drains")
	r.u.Upgrade(context.Background(), upgrade(ownVersion, oldImage, nil), intake)
	pulls := len(fake.callsOf("--config"))
	time.Sleep(fast.MaxRetry + 2*fast.FirstRetry)
	equal(t, pulls, len(fake.callsOf("--config")), "no pull after the call-off")
	equal(t, 1, strings.Count(r.said.String(), "could not roll over to"), r.said.String())
	check(t, strings.Contains(r.said.String(), "the rollover to "+next+" was called off: the pin is back at "+ownVersion), r.said.String())
	equal(t, [2]int32{0, 0}, intake.counts(), "it never drained, so there is nothing to serve again")
	reason := "x"
	check(t, r.u.Retire(context.Background(), protocol.Retire{Reason: &reason}), "no upgrade is pending any more")
	// The tag coming back is no longer this runner's business.
	fake.answer("pull", 0, "", "")
	time.Sleep(fast.MaxRetry)
	equal(t, 0, len(detachedRuns(fake)))
	equal(t, []string(nil), host.list(), "no UpgradeReady")
}

// recorder is the host and the session's intake in one, in order: the frames
// sent and the drains and serves, plus what the fake docker was asked.
type recorder struct {
	mu     sync.Mutex
	events []string
}

func (r *recorder) add(e string) {
	r.mu.Lock()
	r.events = append(r.events, e)
	r.mu.Unlock()
}

func (r *recorder) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

func (r *recorder) Send(_ context.Context, f protocol.Frame) error {
	if u, ok := f.(protocol.UpgradeReady); ok {
		r.add("upgradeReady " + str(u.Version))
	} else {
		r.add(f.FrameType())
	}
	return nil
}
func (r *recorder) Drain() { r.add("drain") }
func (r *recorder) Serve() { r.add("serve") }

// watch records the pulls and the successor's run into r.
func (r *recorder) watch(fake *fakeDocker) {
	fake.wrap = func(args []string, s docker.Separated) docker.Separated {
		switch {
		case len(args) == 2 && args[0] == "pull":
			r.add(fmt.Sprintf("pull %s %d", args[1], s.ExitCode))
		case len(args) > 1 && args[0] == "run" && args[1] == "-d":
			r.add("run successor")
		}
		return s
	}
}

// qits-4786: it pulls while it serves; only a pull that worked says
// UpgradeReady, once, and then drains; then the successor.
func TestItPullsWhileServingAndSaysUpgradeReadyOnceBeforeItDrains(t *testing.T) {
	fake := newFakeDocker()
	runnerContainer(fake)
	fake.answer("pull", 1, "", "Error response from daemon: manifest unknown")
	host := &recorder{}
	host.watch(fake)
	r := newRig(t, fake, selfID, WithSender(host))
	r.u.Upgrade(context.Background(), upgrade(next, nextImage, nil), host)
	waitFor(t, "the failed pull", func() bool { return strings.Contains(r.said.String(), "still serving, retrying in") })
	equal(t, []string{"pull " + nextImage + " 1"}, host.list(), "serving while the pull fails")
	fake.answer("pull", 0, "", "")
	waitFor(t, "the successor", func() bool { return len(detachedRuns(fake)) > 0 })
	equal(t, []string{"pull " + nextImage + " 1", "pull " + nextImage + " 0", "upgradeReady " + next, "drain", "run successor"},
		host.list())
}

// A replacement while drained stays drained, and says UpgradeReady for the new
// version once that is pulled; a repeat of its Upgrade says it again.
func TestAReplacementWhileDrainedSaysUpgradeReadyForTheNewVersion(t *testing.T) {
	fake := newFakeDocker()
	runnerContainer(fake)
	host := &recorder{}
	r := newRig(t, fake, selfID, WithSender(host))
	r.u.quiescent = func() bool { return false }
	third, thirdImage := "2026.1.3", "registry.example:5000/qits/qits-system-runner:2026.1.3"
	r.u.Upgrade(context.Background(), upgrade(next, nextImage, nil), host)
	waitFor(t, "ready", func() bool { return len(host.list()) == 2 })
	r.u.Upgrade(context.Background(), upgrade(third, thirdImage, nil), host)
	waitFor(t, "ready again", func() bool { return len(host.list()) == 4 })
	r.u.Upgrade(context.Background(), upgrade(third, thirdImage, nil), host) // a reconnect's repeat
	waitFor(t, "said again", func() bool { return len(host.list()) == 6 })
	equal(t, []string{"upgradeReady " + next, "drain", "upgradeReady " + third, "drain", "upgradeReady " + third, "drain"}, host.list())
	equal(t, 0, len(detachedRuns(fake)))
}

// An Upgrade to a third version replaces the pending one: one retry chain, for
// the new target only, its backoff from the start.
func TestTwoUpgradesToDifferentVersionsLeaveExactlyOneRetryChain(t *testing.T) {
	fake := newFakeDocker()
	fake.answer("pull", 1, "", "Error response from daemon: manifest unknown")
	third, thirdImage := "2026.1.3", "registry.example:5000/qits/qits-system-runner:2026.1.3"
	var mu sync.Mutex
	var thirdPulls []time.Time
	fake.wrap = func(args []string, s docker.Separated) docker.Separated {
		if len(args) == 2 && args[0] == "pull" && args[1] == thirdImage {
			mu.Lock()
			thirdPulls = append(thirdPulls, time.Now())
			mu.Unlock()
		}
		return s
	}
	r := newRig(t, fake, selfID)
	r.u.Upgrade(context.Background(), upgrade(next, nextImage, nil), nil)
	waitFor(t, "the first failure", func() bool { return strings.Contains(r.said.String(), "could not roll over to "+next) })
	pulledNext := func() int {
		n := 0
		for _, c := range fake.callsOf("--config") {
			if c[len(c)-1] == nextImage {
				n++
			}
		}
		return n
	}
	r.u.Upgrade(context.Background(), upgrade(third, thirdImage, nil), nil)
	before := pulledNext()
	time.Sleep(time.Second)
	check(t, strings.Contains(r.said.String(), "rollover to "+next+" is replaced by one to "+third), r.said.String())
	equal(t, 1, strings.Count(r.said.String(), "could not roll over to "+next), r.said.String())
	equal(t, before, pulledNext(), "the old target is never pulled again")
	mu.Lock()
	defer mu.Unlock()
	// One chain from 100 ms doubling to 400 ms: about 0, .1, .3, .7 s in the second.
	check(t, len(thirdPulls) >= 2 && len(thirdPulls) <= 5, "pulls of the new target", len(thirdPulls))
	for i := 1; i < len(thirdPulls); i++ {
		gap := thirdPulls[i].Sub(thirdPulls[i-1])
		check(t, gap >= fast.FirstRetry*8/10, "two chains: pulls only", gap, "apart")
	}
}

// Called off while it waits for quiescence: the look that was due starts nothing.
func TestARolloverCalledOffWhileWaitingForQuiescenceStartsNoSuccessor(t *testing.T) {
	fake := newFakeDocker()
	runnerContainer(fake)
	r := newRig(t, fake, selfID)
	var quiet atomic.Bool
	r.u.quiescent = quiet.Load
	intake := &fakeIntake{}
	r.u.Upgrade(context.Background(), upgrade(next, nextImage, nil), intake)
	waitFor(t, "the pull", func() bool { return strings.Contains(r.said.String(), "pulled "+nextImage) })
	r.u.Upgrade(context.Background(), upgrade(ownVersion, oldImage, nil), intake)
	quiet.Store(true)
	time.Sleep(5 * fast.Poll)
	equal(t, 0, len(detachedRuns(fake)))
	equal(t, [2]int32{1, 1}, intake.counts())
}

// A successor already starting is not called off: too late, said so.
func TestAPinBackAtItsOwnVersionIsTooLateOnceTheSuccessorStarts(t *testing.T) {
	fake := newFakeDocker()
	runnerContainer(fake)
	r := rollOver(t, fake, nil, func() bool { return len(detachedRuns(fake)) > 0 })
	intake := &fakeIntake{}
	r.u.Upgrade(context.Background(), upgrade(ownVersion, oldImage, nil), intake)
	check(t, strings.Contains(r.said.String(), "too late to call off the rollover to "+next), r.said.String())
	check(t, r.u.Successor() != "", "the successor is still watched")
	equal(t, [2]int32{0, 0}, intake.counts())
}

func TestTheSuccessorRemovesItsPredecessorsImageOnceTheContainerIsGone(t *testing.T) {
	fake := newFakeDocker()
	fake.answerFor("ps", "label=qits.system.runner.process=r1", 0,
		selfID+"|"+ownVersion+"|running|registry.example:5000/qits/qits-system-runner:"+ownVersion+"\n"+
			"aaaaaaaaaaaa|2026.1.0|exited|"+oldImage+"\n", "")
	fake.answerFor("inspect", selfID, 0, "sha256:own\n", "")
	fake.answerFor("image-inspect", oldImage, 0, "sha256:old\n", "")
	fake.container("aaaaaaaaaaaa", map[string]string{"qits.system.runner.process": "r1"})
	r := newRig(t, fake, selfID)
	r.u.RemovePredecessors(context.Background())
	r.u.RemovePredecessors(context.Background()) // once per process

	calls := fake.allCalls()
	removedContainer := index(calls, []string{"rm", "-f", "aaaaaaaaaaaa"})
	removedImage := index(calls, []string{"image", "rm", oldImage})
	check(t, removedContainer >= 0, calls)
	check(t, removedImage > removedContainer, "the image goes after its container", calls)
	check(t, index(calls, []string{"ps", "-a", "-q", "--filter", "ancestor=sha256:old"}) >= 0, calls)
	check(t, index(calls, []string{"rm", "-f", selfID}) < 0, "never itself")
	equal(t, 1, len(fake.callsOf("ps"))-1, "listed once, asked once about the image")
}

func TestARunningPredecessorIsGivenTimeToExitFirst(t *testing.T) {
	fake := newFakeDocker()
	fake.answerFor("ps", "label=qits.system.runner.process=r1", 0, "aaaaaaaaaaaa|2026.1.0|running|"+oldImage+"\n", "")
	fake.answerFor("inspect", "aaaaaaaaaaaa", 0, "exited\n", "")
	r := newRig(t, fake, selfID)
	r.u.RemovePredecessors(context.Background())
	calls := fake.allCalls()
	waited := index(calls, []string{"inspect", "--format", "{{.State.Status}}", "aaaaaaaaaaaa"})
	check(t, waited >= 0 && waited < index(calls, []string{"rm", "-f", "aaaaaaaaaaaa"}), calls)
	check(t, strings.Contains(r.said.String(), "removed its predecessor aaaaaaaaaaaa (2026.1.0, exited)"), r.said.String())
}

func TestAPredecessorImageDockerRefusesToRemoveIsLeftAndNothingFails(t *testing.T) {
	fake := newFakeDocker()
	fake.answerFor("ps", "label=qits.system.runner.process=r1", 0, "aaaaaaaaaaaa|2026.1.0|exited|"+oldImage+"\n", "")
	fake.answerFor("inspect", selfID, 0, "sha256:own\n", "")
	fake.answerFor("image-inspect", oldImage, 0, "sha256:old\n", "")
	fake.answer("image-rm", 1, "", "conflict: unable to remove repository reference")
	r := newRig(t, fake, selfID)
	r.u.RemovePredecessors(context.Background())
	check(t, index(fake.allCalls(), []string{"image", "rm", oldImage}) >= 0)
}

func TestAPredecessorOnTheRunningImageKeepsIt(t *testing.T) {
	fake := newFakeDocker()
	fake.answerFor("ps", "label=qits.system.runner.process=r1", 0, "aaaaaaaaaaaa|2026.1.0|exited|"+oldImage+"\n", "")
	fake.answerFor("inspect", selfID, 0, "sha256:same\n", "")
	fake.answerFor("image-inspect", oldImage, 0, "sha256:same\n", "")
	r := newRig(t, fake, selfID)
	r.u.RemovePredecessors(context.Background())
	check(t, index(fake.allCalls(), []string{"rm", "-f", "aaaaaaaaaaaa"}) >= 0)
	for _, c := range fake.callsOf("image") {
		check(t, c[1] != "rm", "never the running image", c)
	}
}

// runnerContainer is the runner's own container as docker answers its inspect:
// with HostConfig.Dns set, as on a predecessor itself started with resolvers,
// and the registration token the install gave it.
func runnerContainer(fake *fakeDocker) {
	systemContainer(fake, nil, []string{"/var/run/docker.sock:/var/run/docker.sock"})
}

func systemContainer(fake *fakeDocker, devices []any, binds []string) {
	host := map[string]any{"Binds": binds, "Dns": []string{"100.96.0.1", "192.168.188.1"},
		"RestartPolicy": map[string]any{"Name": "unless-stopped"}, "NetworkMode": "default"}
	if devices != nil {
		host["Devices"] = devices
	}
	doc, _ := json.Marshal([]any{map[string]any{
		"Id": selfID + strings.Repeat("0", 52), "Image": "sha256:old",
		"Config": map[string]any{
			"Env":    []string{"QITS_SYSTEM_RUNNER_ID=r1", "QITS_SYSTEM_RUNNER_REGISTRATION_TOKEN=qits_tok_SPENT", "PATH=/usr/bin"},
			"Labels": map[string]string{"qits.system.runner.process": "r1"}},
		"HostConfig": host}})
	fake.answerFor("inspect", selfID, 0, string(doc)+"\n", "")
	img, _ := json.Marshal([]any{map[string]any{"Id": "sha256:old", "Config": map[string]any{"Env": []string{"PATH=/usr/bin"}}}})
	fake.answerFor("image-inspect", "sha256:old", 0, string(img)+"\n", "")
}

func detachedRuns(f *fakeDocker) [][]string {
	var out [][]string
	for _, c := range f.callsOf("run") {
		if c[1] == "-d" {
			out = append(out, c)
		}
	}
	return out
}

func probes(f *fakeDocker) [][]string {
	var out [][]string
	for _, c := range f.callsOf("run") {
		if c[1] == "--rm" {
			out = append(out, c)
		}
	}
	return out
}

// rollOver drives one upgrade until docker sees verb, with the seam's answer.
func rollOver(t *testing.T, fake *fakeDocker, seam func(context.Context) runner.SuccessorNetworking, until func() bool) *rig {
	t.Helper()
	r := newRig(t, fake, selfID)
	r.u.networking = seam
	r.u.Upgrade(context.Background(), upgrade(next, nextImage, nil), nil)
	waitFor(t, "the rollover", until)
	return r
}

func successorRun(t *testing.T, fake *fakeDocker, seam func(context.Context) runner.SuccessorNetworking) []string {
	t.Helper()
	_, run := successorRig(t, fake, seam)
	return run
}

func successorRig(t *testing.T, fake *fakeDocker, seam func(context.Context) runner.SuccessorNetworking) (*rig, []string) {
	t.Helper()
	runnerContainer(fake)
	r := rollOver(t, fake, seam, func() bool { return len(detachedRuns(fake)) > 0 })
	return r, detachedRuns(fake)[0]
}

func resolvers(dns ...string) func(context.Context) runner.SuccessorNetworking {
	return func(context.Context) runner.SuccessorNetworking { return runner.SuccessorNetworking{DNS: dns} }
}

// The whole successor, as a Java runner would start it: a Go runner hands
// over to whatever image the Upgrade names, a Java one included, with the
// same argv the toolkit's LifecycleArgv writes.
func TestTheSuccessorIsTheContainerContractOnTheUpgradesImage(t *testing.T) {
	fake := newFakeDocker()
	fake.answer("run-rm", 125, "", "no such device")
	r, run := successorRig(t, fake, nil)
	equal(t, []string{"run", "-d", "--name", "qits-system-runner-r1-" + next, "--restart", "unless-stopped",
		"--label", "qits.system.runner.process=r1", "--label", "qits.system.runner.version=" + next,
		"-v", "/var/run/docker.sock:/var/run/docker.sock", "-v", "/sys/fs/cgroup:/qits/host-cgroup:ro",
		"-e", "QITS_SYSTEM_RUNNER_ID=r1", nextImage}, run)
	calls := fake.allCalls()
	check(t, index(calls, []string{"rm", "-f", "qits-system-runner-r1-" + next}) < index(calls, run),
		"a leftover under the name goes first", calls)
	for _, c := range calls {
		for _, el := range c {
			check(t, !strings.Contains(el, "qits_tok_SPENT"), "the registration token is never carried", c)
		}
	}
	check(t, !strings.Contains(fake.allString(), clientSecret), "the client secret is in no argv")
	waitFor(t, "the start's line", func() bool {
		return strings.Contains(r.said.String(), "started its successor qits-system-runner-r1-"+next+" on "+nextImage+"; waiting up to 3s")
	})
	check(t, !strings.Contains(r.said.String(), clientSecret) && !strings.Contains(r.said.String(), "qits_tok_SPENT"),
		"no secret is logged", r.said.String())
}

// qits-2090: the seam's answer, asked at the rollover, is the successor's resolvers.
func TestTheSeamsResolversReachTheSuccessorInOrder(t *testing.T) {
	asked := 0
	run := successorRun(t, newFakeDocker(), func(ctx context.Context) runner.SuccessorNetworking {
		asked++
		return runner.SuccessorNetworking{DNS: []string{"100.96.0.1", "fd00::53"}}
	})
	equal(t, []string{"--restart", "unless-stopped", "--dns", "100.96.0.1", "--dns", "fd00::53"}, run[4:10])
	equal(t, 1, asked, "asked once, when the successor's argv is built")
}

// A predecessor started with resolvers does not hand them on.
func TestAPredecessorsResolversAreNeverInherited(t *testing.T) {
	run := successorRun(t, newFakeDocker(), resolvers())
	check(t, !contains(run, "--dns"), run)
	equal(t, nextImage, run[len(run)-1])
	run = successorRun(t, newFakeDocker(), func(context.Context) runner.SuccessorNetworking {
		return runner.SuccessorNetworking{None: true, DNS: []string{"1.1.1.1"}}
	})
	check(t, !contains(run, "--dns"), "None is docker's defaults", run)
}

func TestASeamThatPanicsStartsTheSuccessorWithNoResolvers(t *testing.T) {
	run := successorRun(t, newFakeDocker(), func(context.Context) runner.SuccessorNetworking {
		panic("the tunnel's state is unreadable")
	})
	check(t, !contains(run, "--dns"), run)
	equal(t, "qits-system-runner-r1-"+next, run[3], "the rollover went ahead")
	equal(t, nextImage, run[len(run)-1])
}

// qits-2775: a seam that names a network makes the successor a create, joined
// to each network in order, and only then started: no docker run -d at all.
func TestASuccessorThatJoinsANetworkIsCreatedJoinedThenStarted(t *testing.T) {
	fake := newFakeDocker()
	fake.answer("create", 0, created+"\n", "")
	runnerContainer(fake)
	asked := 0
	r := rollOver(t, fake, func(context.Context) runner.SuccessorNetworking {
		asked++
		return runner.SuccessorNetworking{DNS: []string{"10.231.2.106", "185.12.64.1"}, Networks: []string{"qits-private"}}
	}, func() bool { return len(fake.callsOf("start")) > 0 })
	name := "qits-system-runner-r1-" + next
	calls := fake.allCalls()
	create := fake.callsOf("create")[0]
	join := []string{"network", "connect", "qits-private", created}
	start := []string{"start", created}
	equal(t, []string{"create", "--name", name, "--restart", "unless-stopped", "--dns", "10.231.2.106", "--dns", "185.12.64.1"}, create[:9])
	equal(t, nextImage, create[len(create)-1])
	check(t, !contains(create, "--network"), "its own network stays the default bridge")
	check(t, index(calls, create) < index(calls, join) && index(calls, join) < index(calls, start), calls)
	equal(t, 0, len(detachedRuns(fake)), calls)
	equal(t, 1, asked)
	equal(t, name, r.u.Successor())
}

// A join docker refuses removes the successor, which never started, and retries.
func TestARefusedJoinRemovesTheSuccessorUnstarted(t *testing.T) {
	fake := newFakeDocker()
	fake.answer("create", 0, created+"\n", "")
	fake.answer("network-connect", 1, "", "Error: No such network: qits-private")
	runnerContainer(fake)
	name := "qits-system-runner-r1-" + next
	rm := []string{"rm", "-f", name}
	r := rollOver(t, fake, func(context.Context) runner.SuccessorNetworking {
		return runner.SuccessorNetworking{DNS: []string{"10.231.2.106"}, Networks: []string{"qits-private"}}
	}, func() bool {
		n := 0
		for _, c := range fake.allCalls() {
			if equalArgs(c, rm) {
				n++
			}
		}
		return n >= 2
	})
	equal(t, 0, len(fake.callsOf("start")))
	waitFor(t, "the retry's line", func() bool {
		return strings.Contains(r.said.String(), "docker could not join its successor to qits-private: Error: No such network: qits-private; still draining, retrying in 1s")
	})
}

// No Retire within the watch: the successor is removed and the rollover tried again.
func TestASuccessorThatDoesNotTakeOverIsRemovedAndTheRolloverRetried(t *testing.T) {
	fake := newFakeDocker()
	runnerContainer(fake)
	timing := fast
	timing.Successor = 200 * time.Millisecond
	r := newRig(t, fake, selfID, WithTiming(timing))
	r.u.Upgrade(context.Background(), upgrade(next, nextImage, nil), nil)
	waitFor(t, "a second successor", func() bool { return len(detachedRuns(fake)) >= 2 })
	check(t, strings.Contains(r.said.String(), "did not take over within 0s and was removed"), r.said.String())
	equal(t, 1, len(fake.callsOf("--config")), "pulled once; a retry does not pull again")
}

// Retire: an upgrade without a successor alive is not one to leave on; with one, it is.
func TestARetireIsActedOnOnlyWithItsSuccessorRunning(t *testing.T) {
	fake := newFakeDocker()
	runnerContainer(fake)
	r := newRig(t, fake, selfID)
	var quiet atomic.Bool
	r.u.quiescent = quiet.Load
	r.u.Upgrade(context.Background(), upgrade(next, nextImage, nil), nil)
	waitFor(t, "the pull", func() bool { return len(fake.callsOf("--config")) > 0 })
	reason := "superseded"
	check(t, !r.u.Retire(context.Background(), protocol.Retire{Reason: &reason}), "no successor yet")
	check(t, strings.Contains(r.said.String(), "ignored a Retire (superseded): its upgrade to "+next+" has no successor running"))
	equal(t, 0, len(detachedRuns(fake)), "it waits for its domain to be quiescent")
	quiet.Store(true) // quiescent now; the poll finds it
	waitFor(t, "the successor", func() bool { return len(detachedRuns(fake)) > 0 })
	check(t, r.u.Retire(context.Background(), protocol.Retire{Reason: &reason}))
	// A repeat of the same Upgrade (the host sends one on every reconnect) changes nothing.
	r.u.Upgrade(context.Background(), upgrade(next, nextImage, nil), nil)
	r.u.Upgrade(context.Background(), upgrade("2026.1.3", nextImage, nil), nil)
	time.Sleep(100 * time.Millisecond)
	equal(t, 1, len(detachedRuns(fake)))
}

func TestAHaltedRolloverStartsNoSuccessor(t *testing.T) {
	fake := newFakeDocker()
	runnerContainer(fake)
	r := newRig(t, fake, selfID)
	var quiet atomic.Bool
	r.u.quiescent = quiet.Load
	r.u.Upgrade(context.Background(), upgrade(next, nextImage, nil), nil)
	waitFor(t, "the pull", func() bool { return len(fake.callsOf("--config")) > 0 })
	r.u.Halt()
	check(t, r.u.AwaitHalted(5*time.Second))
	quiet.Store(true)
	r.u.Poke()
	time.Sleep(150 * time.Millisecond)
	equal(t, 0, len(detachedRuns(fake)))
}

// ---- the kernel log (qits-3206) and kvm (qits-2397) ----------------------------------------------

var (
	probe     = []string{"run", "--rm", "--network", "none", "--device", "/dev/kmsg:/dev/kmsg:r", "--cap-add", "SYSLOG", "-e", "QITS_SYSTEM_RUNNER_PRINT_VERSION=true", nextImage}
	kvmProbe  = []string{"run", "--rm", "--network", "none", "--device", "/dev/kvm", "-e", "QITS_SYSTEM_RUNNER_PRINT_VERSION=true", nextImage}
	fullBinds = []string{"/var/run/docker.sock:/var/run/docker.sock", "qits-system-runner-state-r1:/var/lib/qits-system-runner", "/sys/fs/cgroup:/qits/host-cgroup:ro"}
)

func systemSuccessor(t *testing.T, fake *fakeDocker) (*rig, []string) {
	t.Helper()
	r := rollOver(t, fake, nil, func() bool { return len(detachedRuns(fake)) > 0 })
	return r, detachedRuns(fake)[0]
}

func afterBind(run []string, n int) []string {
	bind := -1
	for i, el := range run {
		if el == HostCgroupBind {
			bind = i
		}
	}
	if bind < 0 || bind+1+n > len(run) {
		return nil
	}
	return run[bind+1 : bind+1+n]
}

func TestAProbeThatRunsGivesTheSuccessorTheKernelLogAndKvm(t *testing.T) {
	fake := newFakeDocker()
	systemContainer(fake, nil, fullBinds)
	_, run := systemSuccessor(t, fake)
	equal(t, [][]string{probe, kvmProbe}, probes(fake), "probed once each, with the pulled image")
	calls := fake.allCalls()
	pulled := index(calls, fake.callsOf("--config")[0])
	check(t, pulled >= 0 && pulled < index(calls, probe) && index(calls, probe) < index(calls, kvmProbe) &&
		index(calls, kvmProbe) < index(calls, run), "pull, probes, successor", calls)
	equal(t, []string{"--device", "/dev/kmsg:/dev/kmsg:r", "--cap-add", "SYSLOG", "--device", "/dev/kvm"}, afterBind(run, 6))
}

// A node docker refuses the device on rolls over all the same, without it, and says why in one line.
func TestARefusedProbeStartsTheSuccessorWithoutTheDeviceAndSaysWhy(t *testing.T) {
	fake := newFakeDocker()
	systemContainer(fake, []any{}, fullBinds)
	fake.answer("run-rm", 125, "", "docker: Error response from daemon: error gathering device information while adding"+
		" custom device \"/dev/kmsg\": no such file or directory.\nSee 'docker run --help'.\n")
	r, run := systemSuccessor(t, fake)
	equal(t, [][]string{probe, kvmProbe}, probes(fake))
	check(t, !contains(run, "--device") && !contains(run, "--cap-add"), run)
	equal(t, nextImage, run[len(run)-1])
	check(t, strings.Contains(r.said.String(), "targets-runner's node gives no kernel log (docker: Error response from daemon: error"+
		" gathering device information while adding custom device \\\"/dev/kmsg\\\": no such"+
		" file or directory.); its successor starts without /dev/kmsg"), r.said.String())
}

// A probe that outlives the docker deadline is a no.
func TestAProbeThatHangsIsANo(t *testing.T) {
	fake := newFakeDocker()
	systemContainer(fake, nil, fullBinds)
	fake.hang("run-rm")
	_, run := systemSuccessor(t, fake)
	equal(t, [][]string{probe, kvmProbe}, probes(fake))
	check(t, !contains(run, "--device"), run)
}

// A container that already has the device hands it on: no probe for it.
func TestAContainerThatHasTheKernelLogIsNotProbedAndHandsItOn(t *testing.T) {
	fake := newFakeDocker()
	systemContainer(fake, []any{map[string]any{"PathOnHost": "/dev/kmsg", "PathInContainer": "/dev/kmsg", "CgroupPermissions": "r"}}, fullBinds)
	fake.answer("run-rm", 125, "", "no /dev/kvm here")
	_, run := systemSuccessor(t, fake)
	equal(t, [][]string{kvmProbe}, probes(fake), "kvm, which it lacks, is still asked")
	equal(t, []string{"--device", "/dev/kmsg:/dev/kmsg:r", "--cap-add", "SYSLOG"}, afterBind(run, 4))
	check(t, !contains(run, "/dev/kvm"), run)
}

// The two probes are independent: kvm alone, right after the cgroup bind.
func TestTheKvmProbeIsDecidedApartFromTheKernelLog(t *testing.T) {
	fake := newFakeDocker()
	systemContainer(fake, nil, fullBinds)
	fake.wrap = func(args []string, s docker.Separated) docker.Separated {
		if contains(args, "--rm") && contains(args, KernelLogDevice) {
			return docker.Separated{ExitCode: 125, StderrTail: "docker: no /dev/kmsg"}
		}
		return s
	}
	r, run := systemSuccessor(t, fake)
	equal(t, [][]string{probe, kvmProbe}, probes(fake))
	equal(t, []string{"--device", "/dev/kvm"}, afterBind(run, 2))
	check(t, !contains(run, "--cap-add") && !contains(run, KernelLogDevice), run)
	check(t, strings.Contains(r.said.String(), "targets-runner's node gives kvm: its successor starts with --device /dev/kvm"), r.said.String())
}

func TestAContainerThatHasKvmIsNotProbedForItAndHandsItOn(t *testing.T) {
	fake := newFakeDocker()
	systemContainer(fake, []any{map[string]any{"PathOnHost": "/dev/kvm", "PathInContainer": "/dev/kvm", "CgroupPermissions": "rwm"}}, fullBinds)
	fake.answer("run-rm", 125, "", "no /dev/kmsg here")
	_, run := systemSuccessor(t, fake)
	equal(t, [][]string{probe}, probes(fake))
	equal(t, []string{"--device", "/dev/kvm"}, afterBind(run, 2))
}

// --- helpers ---------------------------------------------------------------------------------------

func equalArgs(x, y []string) bool {
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

func (f *fakeDocker) allString() string {
	var b strings.Builder
	for _, c := range f.allCalls() {
		b.WriteString(strings.Join(c, " "))
		b.WriteByte('\n')
	}
	return b.String()
}

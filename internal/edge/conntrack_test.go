package edge

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// UdpConntrackSweepTest (qits-3554): the helper's argv, the ports read off
// odd and hostile inspect output, the three runs per port, the sweep at
// (re)subscribe, and no effect on a node without docker_gwbridge or without a
// UDP publish.

const (
	sweepRunner = "28272007-0418-45c1-97f3-6505a89c6502"
	sweepImage  = "registry.qits.example.eu/qits/qits-system-runner:2026.1208.1"
)

var (
	gatewayID = strings.Repeat("a", 64)
	otherID   = strings.Repeat("b", 64)
)

type sweepFixture struct {
	fake          *scripted
	scheduled     []time.Duration
	tasks         []func()
	streams       [][]string
	streamResults []docker.Result
	streamLines   [][]string
	now           time.Time
	helpers       int
	sweep         *ConntrackSweep
}

func newSweepFixture() *sweepFixture {
	f := &sweepFixture{fake: newScripted(), now: time.UnixMilli(1_765_000_000_000)}
	f.fake.fallback = failed(1, "Error: No such object")
	f.sweep = NewConntrackSweep(f.fake.docker(7*time.Second), func(context.Context) string { return sweepImage }, sweepRunner,
		ConntrackOptions{
			Stream: func(_ context.Context, argv []string, hold time.Duration, line func(string)) docker.Result {
				f.streams = append(f.streams, argv)
				i := len(f.streams) - 1
				if i < len(f.streamLines) {
					for _, l := range f.streamLines[i] {
						line(l)
					}
				}
				if i < len(f.streamResults) {
					return f.streamResults[i]
				}
				return docker.Result{ExitCode: 1, Output: "Cannot connect"}
			},
			Schedule: func(delay time.Duration, task func()) {
				f.scheduled = append(f.scheduled, delay)
				f.tasks = append(f.tasks, task)
			},
			Pause: func(context.Context, time.Duration) error { return nil },
			Now:   func() time.Time { return f.now },
			Suffix: func() string {
				f.helpers++
				return strconv.Itoa(f.helpers)
			},
		}, nil)
	return f
}

func (f *sweepFixture) answer(part string, r runner.DockerResult) { f.fake.contains(part, r) }

func (f *sweepFixture) runTasks() {
	for _, task := range f.tasks {
		task()
	}
}

// gatewayNode is a swarm node whose gateway publishes 47812/udp in host mode, as docker 29 inspects it.
func (f *sweepFixture) gatewayNode() {
	f.answer("ps -q", ok(gatewayID+"\n"+otherID+"\n"))
	f.answer(gatewayID, ok("47812/udp=47812 47812 ;8080/tcp=;"))
	f.answer(otherID, ok("8080/tcp=8080 ;"))
	f.answer("docker_gwbridge", ok("172.18.0.0/16\n"))
	f.answer("/bin/sh", ok("qits-conntrack 47812 0 conntrack v1.4.9 (conntrack-tools): 2 flow entries have been deleted.\n"))
}

func (f *sweepFixture) helperCalls() [][]string { return f.fake.callsWith("/bin/sh") }

func helperArgv(t *testing.T, suffix string, ports []int, subnet string) []string {
	t.Helper()
	argv, err := ConntrackHelperArgv(docker.Argv{Binary: "docker"}, sweepRunner, sweepImage, suffix, ports, subnet)
	if err != nil {
		t.Fatal(err)
	}
	return argv
}

func TestTheHelperIsTheRunnersImageOnTheHostNetworkWithSubnetAndPortsAsSeparateArguments(t *testing.T) {
	eq(t, []string{"docker", "run", "--rm", "--name", "qits-system-runner-conntrack-28272007-3",
		"--label", identity.OwnerLabel() + "=" + sweepRunner, "--privileged", "--network", "host",
		"--entrypoint", "/bin/sh", sweepImage, "-c", ConntrackScript, "sh", "172.18.0.0/16", "47812", "5353"},
		helperArgv(t, "3", []int{47812, 5353}, "172.18.0.0/16"))
	check(t, !strings.Contains(ConntrackScript, "172.18"), "values never enter the script")
	check(t, strings.Contains(ConntrackScript, "conntrack -D -p udp --orig-port-src"), "conntrack -D from this image")
}

func portRange(from, to int) []int {
	var out []int
	for p := from; p <= to; p++ {
		out = append(out, p)
	}
	return out
}

func TestTheHelperRefusesAPortOrSubnetThatIsNotOne(t *testing.T) {
	a := docker.Argv{Binary: "docker"}
	for _, ports := range [][]int{{0}, {-1}, {65536}, {}, portRange(1, 17)} {
		_, err := ConntrackHelperArgv(a, sweepRunner, sweepImage, "1", ports, "10.0.0.0/8")
		check(t, err != nil, ports)
	}
	for _, subnet := range []string{"", "172.18.0.0", "172.18.0.0/33", "300.1.1.1/8", "172.18.0.0/16; rm -rf /",
		"-F", "172.18.0.0/16 -D", "fd00::/129", "::::::::::/64", "$(id)/8", "::ffff:1.2.3.4/96"} {
		_, err := ConntrackHelperArgv(a, sweepRunner, sweepImage, "1", []int{47812}, subnet)
		check(t, err != nil, subnet)
	}
	check(t, CIDR("fd00:1::/64"))
	check(t, CIDR("0.0.0.0/0"))
}

func TestTheHostPortsOfUdpKeysAreReadOnceEachAndInOrder(t *testing.T) {
	eq(t, []int{47812}, UDPHostPorts("47812/udp=47812 47812 ;8080/tcp=;"))
	eq(t, []int{53, 5353}, UDPHostPorts("53/udp=5353 ;53/tcp=53 ;5300/udp=53 ;"), "the host port, not the container port; tcp ignored")
	eq(t, []int{}, UDPHostPorts("53/udp=;"), "exposed, not published")
	eq(t, []int{}, UDPHostPorts(""))
}

func TestOddOrHostileInspectOutputYieldsNoPort(t *testing.T) {
	eq(t, []int{}, UDPHostPorts("47812/udp=0 65536 99999999999 -1 +53 053 4e4 47812x ;"+
		"x/udp=53 ;/udp=53 ;53/udpx=53 ;53/UDP=53 ;"+"53/udp53 ;<no value>;=;;;"))
	eq(t, []int{500}, UDPHostPorts("500/udp=500 $(reboot) ;`id`/udp=1 ;"), "only the well-formed host port survives")
	p, ok := Port("65535")
	check(t, ok && p == 65535)
	_, ok = Port("65536")
	check(t, !ok)
	_, ok = Port("0")
	check(t, !ok)
}

func TestTheOutcomeIsReadPerPortIncludingConntracksExitOneForNone(t *testing.T) {
	outcome := ConntrackOutcomeOf(ok(
		"qits-conntrack 47812 0 conntrack v1.4.9 (conntrack-tools): 3 flow entries have been deleted.\n"+
			"qits-conntrack 5353 1 conntrack v1.4.9 (conntrack-tools): 0 flow entries have been deleted.\n"+
			"qits-conntrack 9999 1 conntrack v1.4.9: Operation failed: not permitted\n"+
			"qits-conntrack 1234 0 9 flow entries have been deleted\n"), []int{47812, 5353, 9999, 4444})
	eq(t, 3, outcome.Deleted, "a port not asked about counts nothing")
	eq(t, []int{47812, 5353}, outcome.Cleared)
	eq(t, []int{9999, 4444}, outcome.Failed, "a failure, and a port with no line")
	eq(t, []int{47812}, ConntrackOutcomeOf(timedOut(), []int{47812}).Failed)
}

func TestAStartedUdpPublisherIsClearedNowAndAfterTenAndSixtySeconds(t *testing.T) {
	f := newSweepFixture()
	f.gatewayNode()

	eq(t, []int{47812}, f.sweep.Started(bg, gatewayID))
	eq(t, []time.Duration{0, 10 * time.Second, 60 * time.Second}, f.scheduled)
	f.runTasks()
	helpers := f.helperCalls()
	eq(t, 3, len(helpers), f.fake.recorded())
	for i := range 3 {
		eq(t, helperArgv(t, strconv.Itoa(i+1), []int{47812}, "172.18.0.0/16"), helpers[i])
	}
}

func TestAContainerWithoutAUdpPublishAsksNothingFurther(t *testing.T) {
	f := newSweepFixture()
	f.gatewayNode()
	eq(t, 0, len(f.sweep.Started(bg, otherID)))
	eq(t, 0, len(f.scheduled))
	eq(t, 0, len(f.fake.callsWith("docker_gwbridge")))
}

func TestANodeWithoutDockerGwbridgeDoesNothing(t *testing.T) {
	f := newSweepFixture()
	f.gatewayNode()
	f.answer("docker_gwbridge", failed(1, "Error response from daemon: network docker_gwbridge not found"))
	eq(t, 0, len(f.sweep.Started(bg, gatewayID)))
	eq(t, 0, len(f.scheduled))
}

func TestAnEventLineThatIsNoContainerIdIsIgnored(t *testing.T) {
	f := newSweepFixture()
	f.gatewayNode()
	eq(t, 0, len(f.sweep.Started(bg, "Cannot connect to the Docker daemon")))
	eq(t, 0, len(f.sweep.Started(bg, gatewayID+" --rm")))
	eq(t, 0, len(f.fake.recorded()))
}

func TestAFailingHelperIsAWarningAndTheOtherRunsStillHappen(t *testing.T) {
	f := newSweepFixture()
	f.gatewayNode()
	f.answer("/bin/sh", failed(125, "docker: Error response from daemon: no such image"))
	f.sweep.Started(bg, gatewayID)
	f.runTasks()
	eq(t, 3, len(f.helperCalls()))
}

func TestAHelperDockerDidNotAnswerForIsRemovedByItsNameInTheBackground(t *testing.T) {
	f := newSweepFixture()
	f.gatewayNode()
	f.answer("/bin/sh", timedOut())
	f.sweep.Started(bg, gatewayID)
	f.tasks[0]()
	waitFor(t, func() bool { return len(f.fake.callsWith("rm -f qits-system-runner-conntrack-28272007-1")) == 1 })
	f.tasks[1]()
	eq(t, "qits-system-runner-conntrack-28272007-2", f.helperCalls()[1][4], "the next helper has a name of its own")
}

func TestAPortRangeIsCappedToItsLowestPortsInOneHelperPerSlot(t *testing.T) {
	f := newSweepFixture()
	f.gatewayNode()
	var b strings.Builder
	for p := 10000; p <= 20000; p++ {
		fmt.Fprintf(&b, "%d/udp=%d ;", p, p)
	}
	f.answer(gatewayID, ok(b.String()))

	acted := f.sweep.Started(bg, gatewayID)

	eq(t, portRange(10000, 10015), acted, "the lowest ", ConntrackMaxPorts)
	eq(t, 3, len(f.scheduled), "one helper per slot, not one per port")
	f.runTasks()
	helpers := f.helperCalls()
	eq(t, 3, len(helpers))
	var want []string
	for _, p := range portRange(10000, 10015) {
		want = append(want, strconv.Itoa(p))
	}
	eq(t, want, helpers[0][len(helpers[0])-16:])
}

func TestAPortAlreadyQueuedForASlotIsNotQueuedAgain(t *testing.T) {
	f := newSweepFixture()
	f.gatewayNode()
	f.answer(otherID, ok("47812/udp=47812 ;5353/udp=5353 ;"))

	f.sweep.Started(bg, gatewayID)
	second := f.sweep.Started(bg, otherID)

	eq(t, []int{5353}, second, "47812 waits in every slot already")
	eq(t, 6, len(f.scheduled))
	f.runTasks()
	helpers := f.helperCalls()
	eq(t, "47812", helpers[0][len(helpers[0])-1])
	eq(t, "5353", helpers[3][len(helpers[3])-1])
	check(t, !slices.Contains(helpers[3], "47812"), helpers[3])

	// Run, the keys are free again.
	f.now = f.now.Add(ConntrackMinInterval)
	eq(t, []int{47812}, f.sweep.Started(bg, gatewayID))
}

func TestTheQueueIsBoundedAndASlotBeyondItIsDropped(t *testing.T) {
	f := newSweepFixture()
	f.gatewayNode()
	containers := ConntrackMaxQueued/3 + 2
	for i := range containers {
		id := fmt.Sprintf("%064x", i+1)
		f.answer(id, ok(fmt.Sprintf("%d/udp=%d ;", 20000+i, 20000+i)))
		f.sweep.Started(bg, id)
	}
	eq(t, ConntrackMaxQueued, len(f.scheduled))
}

func TestACrashLoopingContainerIsActedOnAtMostOncePerInterval(t *testing.T) {
	f := newSweepFixture()
	f.gatewayNode()

	eq(t, []int{47812}, f.sweep.Started(bg, gatewayID))
	f.runTasks()
	for i := range 5 {
		f.now = f.now.Add(time.Second)
		eq(t, 0, len(f.sweep.Started(bg, gatewayID)), "start ", i, " within the interval")
	}
	eq(t, 3, len(f.scheduled))
	eq(t, 1, len(f.fake.callsWith(gatewayID)), "not even inspected again")

	f.now = f.now.Add(ConntrackMinInterval)
	eq(t, []int{47812}, f.sweep.Started(bg, gatewayID))
	eq(t, 6, len(f.scheduled))
}

func TestAFirstStreamSweepsEveryRunningContainerThenActsOnEachStartItDelivers(t *testing.T) {
	f := newSweepFixture()
	f.gatewayNode()
	f.streamLines = append(f.streamLines, []string{gatewayID})
	f.streamResults = append(f.streamResults, docker.Result{ExitCode: 1, Output: "Cannot connect"})

	check(t, !f.sweep.Once(bg), "a stream that failed is no renewal")

	eq(t, []string{"docker", "events", "--filter", "type=container", "--filter", "event=start", "--format", "{{.Actor.ID}}"}, f.streams[0])
	eq(t, []string{"docker", "ps", "-q", "--no-trunc"}, f.fake.recorded()[0])
	eq(t, 3, len(f.scheduled), "the sweep's three runs; the event right after it is rate-limited")
	f.runTasks()
	f.now = f.now.Add(ConntrackMinInterval)
	f.streamLines = append(f.streamLines, []string{gatewayID})
	f.streamResults = append(f.streamResults, docker.Result{ExitCode: 1, Output: "Cannot connect"})
	f.sweep.Once(bg)
	eq(t, 6, len(f.scheduled), "a later start is acted on")
}

func TestAStreamEndedByItsHoldIsRenewedFromItsEndWithoutASweepAndAFailedOneSweepsAgain(t *testing.T) {
	f := newSweepFixture()
	f.gatewayNode()
	f.streamResults = append(f.streamResults, docker.Result{ExitCode: -1, TimedOut: true},
		docker.Result{ExitCode: 1, Output: "Cannot connect"})

	check(t, f.sweep.Once(bg), "ended by its hold")
	psAfterFirst := len(f.fake.callsWith("ps -q"))
	check(t, !f.sweep.Once(bg))
	eq(t, []string{"docker", "events", "--filter", "type=container", "--filter", "event=start",
		"--since", "1764999999", "--format", "{{.Actor.ID}}"}, f.streams[1])
	eq(t, psAfterFirst, len(f.fake.callsWith("ps -q")), "no sweep before a renewed stream")
	f.sweep.Once(bg)
	eq(t, psAfterFirst+1, len(f.fake.callsWith("ps -q")), "a sweep after a failed one")
	check(t, !slices.Contains(f.streams[2], "--since"))
}

func TestTheSweepRunsOnItsOwnGoroutineUntilClosed(t *testing.T) {
	f := newSweepFixture()
	streams := make(chan struct{}, 100)
	f.sweep.stream = func(ctx context.Context, _ []string, _ time.Duration, _ func(string)) docker.Result {
		streams <- struct{}{}
		<-ctx.Done()
		return docker.Result{ExitCode: -1}
	}
	f.sweep.Start()
	f.sweep.Start()
	<-streams
	f.sweep.Close()
	time.Sleep(20 * time.Millisecond)
	eq(t, 0, len(streams), "one stream, ended by the close")
}

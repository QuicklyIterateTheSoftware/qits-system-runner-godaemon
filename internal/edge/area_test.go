package edge

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

type areaFixture struct {
	fake       *scripted
	resolvConf string
	answers    atomic.Bool
	area       *Area
	log        *logBuffer
}

func newAreaFixture(t *testing.T) *areaFixture {
	dir := t.TempDir()
	f := &areaFixture{fake: newScripted(), resolvConf: filepath.Join(dir, "resolv.conf")}
	f.fake.fallback = failed(1, "Error response from daemon: network qits-private not found")
	write(t, f.resolvConf, "nameserver 192.168.188.1\n")
	log, buf := newLog()
	f.log = buf
	env := runner.Env{
		Settings: settings.Settings{URL: "https://system.qits.example.eu", RunnerID: "r1", StateDir: dir},
		Docker:   f.fake.docker(7 * time.Second), Log: log,
	}
	f.area = New(env, Options{
		ResolvConf: f.resolvConf,
		Probe:      func(netip.AddrPort, string, time.Duration) bool { return f.answers.Load() },
		OwnImage:   func(context.Context) string { return "registry.qits.example.eu/qits/qits-system-runner:1" },
		Conntrack: ConntrackOptions{Stream: func(ctx context.Context, _ []string, _ time.Duration, _ func(string)) docker.Result {
			<-ctx.Done()
			return docker.Result{ExitCode: -1}
		}},
	})
	t.Cleanup(f.area.Stop)
	return f
}

func TestTheChecksAreNetworkAndResolversInThatOrder(t *testing.T) {
	f := newAreaFixture(t)
	var names []string
	for _, c := range f.area.Checks() {
		names = append(names, c.Name())
	}
	eq(t, []string{"network", "resolvers"}, names)
}

func TestAnAbsentBuilderAndNetworkAreOkUntilTheFirstImageBuild(t *testing.T) {
	f := newScripted()
	f.prefix("docker network inspect", failed(1, "Error: No such network: qits-system-runner-build-r1"))
	f.prefix("docker inspect", failed(1, "Error: No such object: qits-system-runner-buildkitd-r1"))
	r := NetworkCheck(f.docker(time.Second), "r1").Run(bg)
	check(t, r.OK, r.Detail)
	eq(t, map[string]any{"network": "qits-system-runner-build-r1", "presence": "ABSENT", "driver": nil, "builder": "ABSENT"}, r.Data)
	eq(t, "not needed yet: qits-system-runner-build-r1 is created with the builder", r.Detail)
	eq(t, []string{"docker", "network", "inspect", "--format", "{{.Driver}}", "qits-system-runner-build-r1"}, f.recorded()[0])
	eq(t, []string{"docker", "inspect", "--type", "container", "--format",
		`{{index .Config.Labels "qits.system.runner.buildkitd"}}|{{.State.Status}}`, "qits-system-runner-buildkitd-r1"}, f.recorded()[1])
	eq(t, 0, len(f.callsWith("docker run")), "a check never starts anything")
}

func TestAMissingNetworkBesideABuilderFailsAndAPresentOneIsOk(t *testing.T) {
	f := newScripted()
	f.prefix("docker network inspect", failed(1, "Error: No such network: qits-system-runner-build-r1"))
	f.prefix("docker inspect", ok("0123456789abcdef|running\n"))
	check := NetworkCheck(f.docker(time.Second), "r1")
	r := check.Run(bg)
	eq(t, false, r.OK)
	eq(t, "qits-system-runner-build-r1 is missing while qits-system-runner-buildkitd-r1 is present; the next image build lease recreates it", r.Detail)
	eq(t, "PRESENT", r.Data["builder"])

	f.prefix("docker inspect", ok("<no value>|running\n"))
	eq(t, "FOREIGN", check.Run(bg).Data["builder"])

	f.prefix("docker network inspect", ok("bridge\n"))
	r = check.Run(bg)
	eq(t, true, r.OK)
	eq(t, "qits-system-runner-build-r1 exists (bridge)", r.Detail)
	eq(t, "bridge", r.Data["driver"])

	f.prefix("docker network inspect", timedOut())
	r = check.Run(bg)
	eq(t, false, r.OK)
	eq(t, "UNKNOWN", r.Data["presence"])
	check2 := strings.HasPrefix(r.Detail, "docker did not answer an inspect of qits-system-runner-build-r1: ")
	eq(t, true, check2, r.Detail)
}

func TestTheResolversCheckListsTheRunnersOwnNameserversInOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resolv.conf")
	write(t, path, "nameserver 100.96.0.1\nnameserver 192.168.188.1\n# ExtServers: [1.1.1.1]\n")
	r := ResolversCheck(path).Run(bg)
	check(t, r.OK, r.Detail)
	eq(t, []any{"100.96.0.1", "192.168.188.1"}, r.Data["own"])
	eq(t, "this runner resolves through [100.96.0.1, 192.168.188.1]", r.Detail)
}

func TestTheResolversCheckIsOkWithAnEmptyListWhenTheFileCannotBeRead(t *testing.T) {
	r := ResolversCheck(filepath.Join(t.TempDir(), "missing")).Run(bg)
	check(t, r.OK, r.Detail)
	eq(t, []any{}, r.Data["own"])
}

// --- the successor (qits-2775) ------------------------------------------------------------------

func TestTheSuccessorJoinsQitsPrivateWithQitsDnsOnThePlatformHost(t *testing.T) {
	f := newAreaFixture(t)
	write(t, f.resolvConf, "# ExtServers: [185.12.64.1]\n")
	f.fake.answer(networkInspect, netID+"\n")
	f.fake.answer(subnetsInspect, "10.231.0.0/20\n")
	f.fake.answer(serviceLs, dnsService+"\n")
	f.fake.answer(serviceInspect, netID+" 10.231.0.110/20\n")
	f.answers.Store(true)

	eq(t, runner.SuccessorNetworking{DNS: []string{"10.231.0.110", "185.12.64.1"}, Networks: []string{"qits-private"}},
		f.area.SuccessorNetworking(bg), "the overlay wins over the tunnel")
	check(t, strings.Contains(f.log.String(), "system-runner starts its successor on qits-private, resolvers [10.231.0.110, 185.12.64.1]"), f.log)

	f.fake.answer(serviceLs, "")
	eq(t, runner.SuccessorNetworking{None: true}, f.area.SuccessorNetworking(bg), "never the tunnel's on the overlay")
	check(t, strings.Contains(f.log.String(), "level=ERROR"), f.log)
}

func TestOffThePlatformHostTheSuccessorGetsTheTunnelsResolversOrNone(t *testing.T) {
	f := newAreaFixture(t)
	eq(t, runner.SuccessorNetworking{None: true}, f.area.SuccessorNetworking(bg))
	f.answers.Store(true)
	eq(t, runner.SuccessorNetworking{DNS: []string{"100.96.0.1", "192.168.188.1"}}, f.area.SuccessorNetworking(bg))
	check(t, strings.Contains(f.log.String(), "system-runner starts its successor via the node tunnel, resolvers [100.96.0.1, 192.168.188.1]"), f.log)
}

// --- a lease's create (the leases area's port) -------------------------------------------------

func TestALeaseIsNetworkedByQitsDnsFirstAndTheTunnelOtherwise(t *testing.T) {
	f := newAreaFixture(t)
	f.answers.Store(true)
	spec, refusal := f.area.ApplyNetworking(bg, leaseSpec(), leaseName)
	eq(t, "", refusal)
	eq(t, []string{"100.96.0.1", "192.168.188.1"}, spec.DNS)

	f.fake.answer(networkInspect, netID+"\n")
	f.fake.answer(serviceLs, "")
	spec, refusal = f.area.ApplyNetworking(bg, leaseSpec(), leaseName)
	check(t, strings.Contains(refusal, "found 0"), refusal)
	eq(t, leaseSpec(), spec)

	f.fake.answer(serviceLs, dnsService+"\n")
	f.fake.answer(serviceInspect, netID+" 10.231.0.110/20\n")
	spec, refusal = f.area.ApplyNetworking(bg, leaseSpec(), leaseName)
	eq(t, "", refusal)
	eq(t, []string{"10.231.0.110", "192.168.188.1"}, spec.DNS, "qits-dns first, and the tunnel not asked")
	eq(t, []string{"qits-private"}, spec.ExtraNetworks)
}

// --- the node's resolver choice: never waits ---------------------------------------------------

func TestResolversNeverWaitAndAreAskedOnTheAreasOwnGoroutine(t *testing.T) {
	f := newAreaFixture(t)
	f.answers.Store(true)
	release := make(chan struct{})
	f.fake.put(networkInspect, rule{prefix: true, fn: func([]string) runner.DockerResult {
		<-release
		return failed(1, "network qits-private not found")
	}})

	started := time.Now()
	eq(t, 0, len(f.area.Resolvers(bg)), "nothing before the first answer")
	f.area.Resolvers(bg)
	check(t, time.Since(started) < 500*time.Millisecond, "Resolvers waited on docker")
	close(release)
	waitFor(t, func() bool { return len(f.area.Resolvers(bg)) > 0 })
	eq(t, []string{"100.96.0.1", "192.168.188.1"}, f.area.Resolvers(bg))
	eq(t, 1, len(f.fake.callsWith("network inspect")), "asked once, then kept a minute")
}

// --- leaving the private network (qits-4390) ---------------------------------------------------

func TestADecommissionReachesTheNodesTunnel(t *testing.T) {
	f := newAreaFixture(t)
	f.fake.prefix("docker ps", ok("r1\n"))
	f.fake.prefix("docker run", ok("left\n"))
	f.area.Start(bg)

	f.area.LeaveNetwork(bg)

	eq(t, 1, len(f.fake.callsWith("ps --format {{.Label \"qits.system.runner.process\"}} --filter label=qits.system.runner.process")), f.fake.recorded())
	runs := f.fake.callsWith("docker run --rm --name qits-system-runner-node-tunnel-r1")
	eq(t, 1, len(runs))
	eq(t, "leave", runs[0][len(runs[0])-1])
	check(t, strings.Contains(f.log.String(), "system-runner took its node off the private network: left"), f.log)
}

func TestTheStubIsReplacedWithoutTouchingTheStateDir(t *testing.T) {
	f := newAreaFixture(t)
	f.area.Start(bg)
	f.area.Start(bg)
	f.area.Stop()
	entries, _ := os.ReadDir(filepath.Dir(f.resolvConf))
	eq(t, 1, len(entries), "nothing staged by starting and stopping")
}

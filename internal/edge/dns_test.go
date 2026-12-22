package edge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
)

// PlatformDnsTest (qits-3261): on the platform host a lease gets qits-dns's
// VIP first and the runner's upstreams after, less loopback and less
// qits-private's subnets; any miss there is a refusal with the reason, never
// the spec unchanged; off the platform host the spec is unchanged and nothing
// past the network is asked.

const (
	dnsDeadline    = 7 * time.Second
	netID          = "0a1b2c3d4e5f"
	dnsService     = "svc9dns"
	leaseName      = "qits-system-runner-lease-l1-r1"
	networkInspect = "docker network inspect --format {{.Id}} qits-private"
	subnetsInspect = "docker network inspect --format {{range .IPAM.Config}}"
	serviceLs      = "docker service ls -q --filter label=qits.platform.deployments.app-name=qits-dns"
	serviceInspect = "docker service inspect --format "
)

type dnsFixture struct {
	fake       *scripted
	resolvConf string
	dns        *PlatformDNS
}

func newDNSFixture(t *testing.T) *dnsFixture {
	f := &dnsFixture{fake: newScripted(), resolvConf: filepath.Join(t.TempDir(), "resolv.conf")}
	f.fake.fallback = failed(1, "Error response from daemon: network qits-private not found")
	// The platform host's runner as it runs today: on qits-private, created with the overlay
	// edge's VIP first, so docker's ExtServers line still names it.
	write(t, f.resolvConf, "nameserver 127.0.0.11\noptions ndots:0\n# ExtServers: [10.231.2.106 185.12.64.1]\n# Overrides: [nameservers]\n")
	f.dns = NewPlatformDNS(f.fake.docker(dnsDeadline), f.resolvConf, nil)
	return f
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// platformHost is the overlay and its subnet, one qits-dns service, its VIP on the overlay.
func (f *dnsFixture) platformHost() {
	f.fake.answer(networkInspect, netID+"\n")
	f.fake.answer(subnetsInspect, "10.231.0.0/20 \n")
	f.fake.answer(serviceLs, dnsService+"\n")
	f.fake.answer(serviceInspect, "ingress00 10.0.0.7/24\n"+netID+" 10.231.0.110/20\n")
}

func leaseSpec() docker.ContainerSpec {
	return docker.ContainerSpec{
		Image: "registry.example:5000/qits/workspace:1", ExplicitName: leaseName, Network: "bridge", User: "1000",
		Env:          map[string]string{"QITS_TOKEN": "qits_tok_LEASE"},
		VolumeMounts: []docker.VolumeMount{{VolumeName: "qits-system-runner-work-ws-42-r1", ContainerPath: "/workspace"}},
	}
}

var bg = context.Background()

func TestOnThePlatformHostTheLeaseJoinsQitsPrivateWithQitsDnsFirstAndNoEdge(t *testing.T) {
	f := newDNSFixture(t)
	f.platformHost()
	spec := leaseSpec()

	resolved, refusal := f.dns.Apply(bg, spec, leaseName)

	eq(t, "", refusal)
	eq(t, []string{"qits-private"}, resolved.ExtraNetworks)
	eq(t, []string{"10.231.0.110", "185.12.64.1"}, resolved.DNS, "qits-dns, then the public upstream; the old edge VIP in ExtServers is dropped")
	eq(t, spec, With(resolved, nil, nil), "every other component copied as it was")
	eq(t, [][]string{
		{"docker", "network", "inspect", "--format", "{{.Id}}", "qits-private"},
		{"docker", "service", "ls", "-q", "--filter", "label=qits.platform.deployments.app-name=qits-dns"},
		{"docker", "service", "inspect", "--format", `{{range .Endpoint.VirtualIPs}}{{.NetworkID}} {{.Addr}}{{"\n"}}{{end}}`, dnsService},
		{"docker", "network", "inspect", "--format", "{{range .IPAM.Config}}{{.Subnet}} {{end}}", "qits-private"},
	}, f.fake.recorded(), "only qits-dns is asked after: no edge application")
	eq(t, []time.Duration{dnsDeadline, dnsDeadline, dnsDeadline, dnsDeadline}, f.fake.deadlines)
}

func TestTheChoiceIsTheVipApplyPutsFirst(t *testing.T) {
	f := newDNSFixture(t)
	f.platformHost()

	choice := f.dns.Choice(bg)

	check(t, choice.Found())
	eq(t, "10.231.0.110", choice.VIP)
	applied, _ := f.dns.Apply(bg, leaseSpec(), leaseName)
	eq(t, choice.VIP, applied.DNS[0])
	eq(t, []string{"10.231.0.110", "185.12.64.1"}, f.dns.SuccessorResolvers(bg).DNS())
}

func TestASpecAlreadyOnQitsPrivateIsNotJoinedToItTwice(t *testing.T) {
	f := newDNSFixture(t)
	f.platformHost()
	primary := docker.ContainerSpec{Image: "registry.example:5000/qits/workspace:1", Network: "qits-private"}
	listed := docker.ContainerSpec{Image: "registry.example:5000/qits/workspace:1", Network: "bridge", ExtraNetworks: []string{"qits-private"}}

	p, _ := f.dns.Apply(bg, primary, leaseName)
	l, _ := f.dns.Apply(bg, listed, leaseName)
	eq(t, 0, len(p.ExtraNetworks))
	eq(t, []string{"qits-private"}, l.ExtraNetworks)
}

func TestASubnetInspectThatFailsDropsNothingButTheVip(t *testing.T) {
	f := newDNSFixture(t)
	f.platformHost()
	f.fake.prefix(subnetsInspect, failed(1, "Error: no answer"))
	write(t, f.resolvConf, "nameserver 10.231.0.110\nnameserver 192.168.188.1\n")

	applied, _ := f.dns.Apply(bg, leaseSpec(), leaseName)
	eq(t, []string{"10.231.0.110", "192.168.188.1"}, applied.DNS)
}

// refused asserts nothing of the spec was changed and the reason names the overlay.
func (f *dnsFixture) refused(t *testing.T, expectedPart string) string {
	t.Helper()
	spec := leaseSpec()
	applied, refusal := f.dns.Apply(bg, spec, leaseName)
	check(t, refusal != "", "refused")
	eq(t, spec, applied)
	check(t, strings.Contains(refusal, "this node has the qits-private network"), refusal)
	check(t, strings.Contains(refusal, expectedPart), refusal, " lacks ", expectedPart)
	choice := f.dns.Choice(bg)
	check(t, choice.Overlay && !choice.Found(), "no choice, and the overlay said")
	return refusal
}

func TestNoQitsDnsServiceIsRefusedEvenWhereAnEdgeRuns(t *testing.T) {
	f := newDNSFixture(t)
	f.platformHost()
	f.fake.answer(serviceLs, "")
	// An edge still deployed is never asked: the walk names one application.
	f.fake.answer("docker service ls -q --filter label=qits.platform.deployments.app-name=qits-edge-overlay", "svc8edge\n")

	f.refused(t, "found 0")
	check(t, len(f.fake.callsWith("qits-edge")) == 0, f.fake.recorded())
}

func TestTwoQitsDnsServicesAreRefused(t *testing.T) {
	f := newDNSFixture(t)
	f.platformHost()
	f.fake.answer(serviceLs, dnsService+"\nsvc2other\n")

	f.refused(t, "found 2")
}

func TestNoSingleVipOnTheOverlayIsRefused(t *testing.T) {
	f := newDNSFixture(t)
	f.platformHost()
	f.fake.answer(serviceInspect, "ingress00 10.0.0.7/24\n")
	f.refused(t, "no single virtual IP on qits-private")
	f.fake.answer(serviceInspect, netID+" 10.231.0.110/20\n"+netID+" 10.231.0.111/20\n")
	f.refused(t, "no single virtual IP")
	f.fake.answer(serviceInspect, netID+" dns/20\n")
	f.refused(t, "no single virtual IP")
}

func TestNoUpstreamBesidesLoopbackAndTheOverlayIsRefusedRatherThanAVipOnlyList(t *testing.T) {
	f := newDNSFixture(t)
	f.platformHost()
	write(t, f.resolvConf, "nameserver 127.0.0.53\nnameserver ::1\n")
	f.refused(t, "names no upstream resolver")
	write(t, f.resolvConf, "# ExtServers: [10.231.2.106 10.231.0.110]\n")
	f.refused(t, "names no upstream resolver")
	_ = os.Remove(f.resolvConf)
	f.refused(t, "names no upstream resolver")
}

func TestDockerFailingOrTimingOutAtAnyQuestionOnTheOverlayIsRefused(t *testing.T) {
	f := newDNSFixture(t)
	notManager := failed(1, "Error response from daemon: This node is not a swarm manager")

	f.fake.prefix(networkInspect, timedOut())
	f.refused(t, "docker could not say whether qits-private exists")
	f.fake.prefix(networkInspect, failed(1, "Error response from daemon: rpc error: code = Unavailable"))
	f.refused(t, "docker could not say whether qits-private exists")

	f.platformHost()
	f.fake.prefix(serviceLs, notManager)
	f.refused(t, "not a swarm manager")
	f.fake.prefix(serviceLs, timedOut())
	f.refused(t, "docker service ls answered")

	f.platformHost()
	f.fake.prefix(serviceInspect, notManager)
	f.refused(t, "docker service inspect "+dnsService)
}

func TestADockerCommandThatPanicsIsRefused(t *testing.T) {
	f := newDNSFixture(t)
	f.fake.panics = "no docker here"

	_, refusal := f.dns.Apply(bg, leaseSpec(), leaseName)

	check(t, strings.Contains(refusal, "no docker here"), refusal)
	s := f.dns.SuccessorResolvers(bg)
	check(t, !s.Found())
	check(t, s.Overlay, "a node that cannot tell is refused")
}

func TestWithoutTheNetworkTheSpecIsUnchangedNothingElseIsAskedAndTheTunnelDecides(t *testing.T) {
	f := newDNSFixture(t)
	spec := leaseSpec()

	applied, refusal := f.dns.Apply(bg, spec, leaseName)

	eq(t, "", refusal)
	eq(t, spec, applied)
	eq(t, 1, len(f.fake.recorded()))
	choice := f.dns.Choice(bg)
	check(t, !choice.Overlay)
	check(t, !choice.Found())
	eq(t, "", choice.Why)
}

func TestANetworkInspectThatAnswersNoIdIsNoNetwork(t *testing.T) {
	f := newDNSFixture(t)
	spec := leaseSpec()
	f.fake.answer(networkInspect, "")
	applied, _ := f.dns.Apply(bg, spec, leaseName)
	eq(t, spec, applied)
	f.fake.answer(networkInspect, "Not An Id!\n")
	_, refusal := f.dns.Apply(bg, spec, leaseName)
	eq(t, "", refusal)
	eq(t, 2, len(f.fake.recorded()))
}

func TestARefusalIsLoggedAtErrorOncePerChangeOfReason(t *testing.T) {
	f := newDNSFixture(t)
	log, buf := newLog()
	f.dns = NewPlatformDNS(f.fake.docker(dnsDeadline), f.resolvConf, log)
	f.platformHost()
	f.fake.answer(serviceLs, "")
	f.dns.Apply(bg, leaseSpec(), leaseName)
	f.dns.Apply(bg, leaseSpec(), leaseName)
	eq(t, 1, strings.Count(buf.String(), "level=ERROR"), buf.String())
	check(t, !strings.Contains(buf.String(), "qits_tok_LEASE"), "the spec's env is never logged")
}

func TestTheExtServersLineWinsOverTheNameserversWithHostFormsUnwrapped(t *testing.T) {
	eq(t, []string{"192.168.188.1", "1.1.1.1", "2606:4700:4700::1111"}, Upstreams(`# Generated by Docker Engine.
nameserver 127.0.0.11
options ndots:0

# Based on host file: '/etc/resolv.conf' (internal resolver)
# ExtServers: [host(192.168.188.1) 1.1.1.1 host(127.0.0.53) 2606:4700:4700::1111]
# ExtServers: [9.9.9.9]
# Overrides: []
`))
}

func TestWithoutAnExtServersLineTheNameserversAreTheUpstreamsInOrder(t *testing.T) {
	eq(t, []string{"192.168.188.1", "8.8.8.8", "2001:4860:4860::8888"}, Upstreams(`nameserver 192.168.188.1
nameserver 127.0.0.53
nameserver ::1
nameserver 8.8.8.8 # a trailing comment
nameserver 192.168.188.1
nameserver resolver.example
nameserver 2001:4860:4860::8888
search fritz.box
`))
}

func TestAnAddressInsideTheOverlaySubnetIsNoUpstream(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resolv.conf")
	write(t, path, "# ExtServers: [10.231.2.106 185.12.64.1 2a01:4ff:ff00::add:1 10.232.0.1]\n")

	eq(t, []string{"185.12.64.1", "2a01:4ff:ff00::add:1", "10.232.0.1"},
		UpstreamsBesides(path, "10.231.0.110", []string{"10.231.0.0/20"}, nil))
	eq(t, []string{"10.231.2.106", "185.12.64.1", "2a01:4ff:ff00::add:1", "10.232.0.1"},
		UpstreamsBesides(path, "10.231.0.110", []string{"not a subnet"}, nil), "a subnet that does not parse drops nothing")
}

func TestInsideIsAnIpv4CidrTest(t *testing.T) {
	check(t, Inside("10.231.2.106", "10.231.0.0/20"))
	check(t, !Inside("10.231.16.1", "10.231.0.0/20"))
	check(t, !Inside("2a01::1", "10.231.0.0/20"))
	check(t, !Inside("10.231.2.106", "10.231.0.0"))
}

func TestTheVipIsTheOneLineOnTheOverlayWithItsPrefixStripped(t *testing.T) {
	vip, ok := VIPOn("ingress00 10.0.0.7/24\n"+netID+" 10.231.0.110/20\n", netID)
	check(t, ok && vip == "10.231.0.110", vip)
	vip, ok = VIPOn(netID+" 10.231.0.110\n", netID)
	check(t, ok && vip == "10.231.0.110", vip)
	_, ok = VIPOn("", netID)
	check(t, !ok)
	_, ok = VIPOn("ingress00 10.0.0.7/24\n", netID)
	check(t, !ok)
}

func TestTheResolversAndNetworksAreReplacedAndAKvmLeasesDeviceAndGroupKept(t *testing.T) {
	kvm := docker.ContainerSpec{Image: "img:1", Devices: []string{"/dev/kvm"}, GroupAdd: []string{"994"}}
	resolved := With(kvm, []string{"10.0.0.2"}, []string{"qits-private"})
	eq(t, []string{"/dev/kvm"}, resolved.Devices, "qits-4172")
	eq(t, []string{"994"}, resolved.GroupAdd)
	eq(t, []string{"10.0.0.2"}, resolved.DNS)
	eq(t, []string{"qits-private"}, resolved.ExtraNetworks)
	eq(t, 0, len(kvm.DNS), "the spec given is not changed")
}

package edge

import (
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// NodeTunnelTest: the tunnel's address first and the runner's upstreams after
// it only when the probe hears an answer and an upstream is there, the spec
// unchanged in every other case, and UDPAnswers against an in-process DNS
// server on 127.0.0.1.

const probeHost = "system.qits.example"

type asked struct {
	server  netip.AddrPort
	name    string
	timeout time.Duration
}

type tunnelFixture struct {
	mu         sync.Mutex
	asked      []asked
	answers    bool
	resolvConf string
	tunnel     *NodeTunnel
}

func newTunnelFixture(t *testing.T) *tunnelFixture {
	f := &tunnelFixture{resolvConf: filepath.Join(t.TempDir(), "resolv.conf")}
	write(t, f.resolvConf, "nameserver 192.168.188.1\nsearch fritz.box\n")
	f.tunnel = NewNodeTunnel(func(server netip.AddrPort, name string, timeout time.Duration) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.asked = append(f.asked, asked{server, name, timeout})
		return f.answers
	}, probeHost, f.resolvConf, nil)
	return f
}

var theQuestion = asked{netip.MustParseAddrPort("100.96.0.1:53"), probeHost, time.Second}

func TestAnAnsweringTunnelPutsItsAddressFirstThenTheUpstreamOnBridgeAlone(t *testing.T) {
	f := newTunnelFixture(t)
	f.answers = true
	spec := leaseSpec()

	resolved := f.tunnel.Apply(spec, leaseName)

	eq(t, []string{"100.96.0.1", "192.168.188.1"}, resolved.DNS)
	eq(t, "bridge", resolved.Network)
	eq(t, 0, len(resolved.ExtraNetworks), "no network joined")
	eq(t, spec, With(resolved, nil, resolved.ExtraNetworks), "every other component copied as it was")
	check(t, OnTunnel(resolved.DNS))
}

func TestTheProbeAsksTheServerUrlsHostAtTheTunnelsDnsWithinOneSecond(t *testing.T) {
	f := newTunnelFixture(t)
	f.answers = true
	f.tunnel.Apply(leaseSpec(), leaseName)
	eq(t, []asked{theQuestion}, f.asked)
}

func TestTheChoiceIsTheTunnelsAddressOnlyWhereItAnswersAndAnUpstreamIsThere(t *testing.T) {
	f := newTunnelFixture(t)
	eq(t, "", f.tunnel.Choice())
	f.answers = true
	eq(t, "100.96.0.1", f.tunnel.Choice())
	eq(t, []asked{theQuestion}, f.asked[1:2], "the same question apply asks")
	write(t, f.resolvConf, "nameserver 100.96.0.1\n")
	eq(t, "", f.tunnel.Choice(), "only the tunnel: no choice")
}

func TestASilentTunnelLeavesTheSpecUnchanged(t *testing.T) {
	f := newTunnelFixture(t)
	spec := leaseSpec()
	eq(t, spec, f.tunnel.Apply(spec, leaseName))
	eq(t, 1, len(f.asked))
}

func TestAnAnsweringTunnelWithoutAnUpstreamLeavesTheSpecUnchanged(t *testing.T) {
	f := newTunnelFixture(t)
	f.answers = true
	spec := leaseSpec()

	write(t, f.resolvConf, "search fritz.box\n")
	eq(t, spec, f.tunnel.Apply(spec, leaseName), "no nameserver at all")
	write(t, f.resolvConf, "nameserver 127.0.0.53\nnameserver ::1\n")
	eq(t, spec, f.tunnel.Apply(spec, leaseName), "loopback only")
	write(t, f.resolvConf, "nameserver 100.96.0.1\n")
	eq(t, spec, f.tunnel.Apply(spec, leaseName), "only the tunnel itself")
	_ = os.Remove(f.resolvConf)
	eq(t, spec, f.tunnel.Apply(spec, leaseName), "no file to read")
}

func TestTheTunnelsAddressIsNotRepeatedWhenTheResolvConfListsIt(t *testing.T) {
	f := newTunnelFixture(t)
	f.answers = true
	write(t, f.resolvConf, "nameserver 100.96.0.1\nnameserver 192.168.188.1\nnameserver 1.1.1.1\n")
	eq(t, []string{"100.96.0.1", "192.168.188.1", "1.1.1.1"}, f.tunnel.Apply(leaseSpec(), leaseName).DNS)
}

func TestTheExtServersLineIsReadAsPlatformDnsReadsIt(t *testing.T) {
	f := newTunnelFixture(t)
	f.answers = true
	write(t, f.resolvConf, "nameserver 127.0.0.11\n# ExtServers: [host(192.168.188.1) 1.1.1.1]\n# Overrides: []\n")
	eq(t, []string{"100.96.0.1", "192.168.188.1", "1.1.1.1"}, f.tunnel.Apply(leaseSpec(), leaseName).DNS)
}

func TestASpecWithResolversAlreadyIsTheOverlaysAndIsNeverProbed(t *testing.T) {
	f := newTunnelFixture(t)
	f.answers = true
	onOverlay := With(leaseSpec(), []string{"10.231.0.2", "192.168.188.1"}, []string{"qits-private"})

	eq(t, onOverlay, f.tunnel.Apply(onOverlay, leaseName))
	eq(t, 0, len(f.asked), "never probed")
	check(t, !OnTunnel(onOverlay.DNS))
}

func panickingTunnel(resolvConf string) *NodeTunnel {
	return NewNodeTunnel(func(netip.AddrPort, string, time.Duration) bool { panic("boom") }, probeHost, resolvConf, nil)
}

func TestAPanickingProbeLeavesTheSpecUnchanged(t *testing.T) {
	f := newTunnelFixture(t)
	spec := leaseSpec()
	eq(t, spec, panickingTunnel(f.resolvConf).Apply(spec, leaseName))
}

func TestResolversAreTheTunnelThenTheUpstreamsWhenTheProbeHearsAnAnswer(t *testing.T) {
	f := newTunnelFixture(t)
	f.answers = true
	eq(t, []string{"100.96.0.1", "192.168.188.1"}, f.tunnel.Resolvers())
	eq(t, []asked{theQuestion}, f.asked, "one probe per question, never cached")
	f.tunnel.Resolvers()
	eq(t, 2, len(f.asked), "asked afresh")
}

func TestResolversAreNoneWhenTheProbeHearsNothing(t *testing.T) {
	f := newTunnelFixture(t)
	eq(t, 0, len(f.tunnel.Resolvers()))
	eq(t, 1, len(f.asked))
}

func TestResolversAreNoneWithoutAnUpstream(t *testing.T) {
	f := newTunnelFixture(t)
	f.answers = true
	write(t, f.resolvConf, "nameserver 127.0.0.53\n")
	eq(t, 0, len(f.tunnel.Resolvers()), "loopback only")
	write(t, f.resolvConf, "nameserver 100.96.0.1\n")
	eq(t, 0, len(f.tunnel.Resolvers()), "only the tunnel itself")
	_ = os.Remove(f.resolvConf)
	eq(t, 0, len(f.tunnel.Resolvers()), "no file to read")
}

func TestResolversAreNoneWhenTheProbePanics(t *testing.T) {
	f := newTunnelFixture(t)
	eq(t, 0, len(panickingTunnel(f.resolvConf).Resolvers()))
}

func TestResolversStayTheSameOnceTheRunnersOwnResolvConfListsTheTunnelFirst(t *testing.T) {
	f := newTunnelFixture(t)
	f.answers = true
	before := f.tunnel.Resolvers()
	// The runner's successor started with --dns 100.96.0.1 --dns 192.168.188.1, on bridge.
	write(t, f.resolvConf, "nameserver 100.96.0.1\nnameserver 192.168.188.1\nsearch fritz.box\n")
	eq(t, []string{"100.96.0.1", "192.168.188.1"}, f.tunnel.Resolvers())
	eq(t, before, f.tunnel.Resolvers(), "no second 100.96.0.1, so no new builder stamp")
}

func TestTheProbeNameIsTheServerUrlsHost(t *testing.T) {
	eq(t, "system.qits.wohlben.eu", HostOf("https://system.qits.wohlben.eu"))
	eq(t, "127.0.0.1", HostOf("http://127.0.0.1:8080/"))
	eq(t, "", HostOf("not a url"))
	eq(t, "", HostOf(""))
}

// --- the UDP probe ------------------------------------------------------------------------------

// serve is a one-shot DNS server on 127.0.0.1: it answers the first query with
// what reply makes of it, or not at all when that is nil.
func serve(t *testing.T, reply func(q []byte) []byte) netip.AddrPort {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	go func() {
		buf := make([]byte, 512)
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if r := reply(append([]byte(nil), buf[:n]...)); r != nil {
			_, _ = conn.WriteToUDP(r, from)
		}
	}()
	return conn.LocalAddr().(*net.UDPAddr).AddrPort()
}

// response is the query turned into a response: QR set, RD kept, RA set, this RCODE, no answer.
func response(q []byte, rcode byte) []byte {
	r := append([]byte(nil), q...)
	r[2] = q[2] | 0x80
	r[3] = 0x80 | rcode
	return r
}

func TestTheUdpProbeAsksOneAQueryAndCountsANoErrorReplyWithItsId(t *testing.T) {
	queries := make(chan []byte, 1)
	at := serve(t, func(q []byte) []byte { queries <- q; return response(q, 0) })

	check(t, UDPAnswers(at, probeHost, time.Second))
	q := <-queries
	eq(t, byte(0x01), q[2], "a query, recursion desired")
	eq(t, byte(0x00), q[3])
	eq(t, 1, int(q[4])<<8|int(q[5]), "one question")
	name := []byte{6, 's', 'y', 's', 't', 'e', 'm', 4, 'q', 'i', 't', 's', 7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 0}
	eq(t, name, q[12:12+len(name)])
	eq(t, []byte{0, 1, 0, 1}, q[12+len(name):], "A, IN")
}

func TestTheUdpProbeCountsARefusedReplyAsNoAnswer(t *testing.T) {
	at := serve(t, func(q []byte) []byte { return response(q, 5) })
	check(t, !UDPAnswers(at, probeHost, time.Second))
}

func TestTheUdpProbeIgnoresAReplyOfAnotherId(t *testing.T) {
	at := serve(t, func(q []byte) []byte {
		r := response(q, 0)
		r[0] = ^r[0]
		return r
	})
	check(t, !UDPAnswers(at, probeHost, time.Second))
}

func TestTheUdpProbeGivesUpOnSilenceWithinItsTimeout(t *testing.T) {
	at := serve(t, func([]byte) []byte { return nil })
	started := time.Now()
	check(t, !UDPAnswers(at, probeHost, time.Second))
	took := time.Since(started)
	check(t, took >= 900*time.Millisecond && took < 2*time.Second, "took ", took)
}

func TestTheUdpProbeAsksNothingForANameItCannotSpell(t *testing.T) {
	at := netip.MustParseAddrPort("127.0.0.1:9")
	check(t, !UDPAnswers(at, "", 0))
	check(t, !UDPAnswers(at, "a..b", 0))
	check(t, dnsQuery(1, "a..b") == nil && dnsQuery(1, "") == nil && dnsQuery(1, "ä.example") == nil)
}

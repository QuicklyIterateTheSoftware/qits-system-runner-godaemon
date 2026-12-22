package edge

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
)

// A lease resolving through the node tunnel where the node has one
// (qits-2068): off the platform host, where the node tunnel's DNS at
// 100.96.0.1 answers, a lease keeps its run network and gets --dns 100.96.0.1
// followed by the runner's own upstreams. Asked at every create, after
// PlatformDNS, never cached: a spec that already has resolvers (the overlay
// won) is returned unchanged without a probe; else one UDP A query for the
// host of the runner's server URL to 100.96.0.1:53 within a second (only a
// NOERROR answer with the query's id counts); then the upstreams from the
// runner's resolv.conf without 100.96.0.1 (none: the spec unchanged, with a
// WARN). Resolvers answers the same list without a spec, for the successor
// and the builder. Never panics. Java: NodeTunnel.

const (
	// TunnelDNSAddress is the tunnel's DNS address: qits-gateway's own tunnel address.
	TunnelDNSAddress = "100.96.0.1"
	// TunnelDNSPort is the port of TunnelDns's bind.
	TunnelDNSPort = 53
	// ProbeTimeout is how long the probe waits for the answer.
	ProbeTimeout = time.Second
)

// Probe reports whether a DNS server answers a name within timeout; the seam
// a test scripts. Never panics. Java: NodeTunnel.Probe.
type Probe func(server netip.AddrPort, name string, timeout time.Duration) bool

// NeverProbe never hears an answer: a node without the tunnel.
func NeverProbe(netip.AddrPort, string, time.Duration) bool { return false }

// TunnelDNS is the tunnel's DNS server address and port.
var TunnelDNS = netip.AddrPortFrom(netip.MustParseAddr(TunnelDNSAddress), TunnelDNSPort)

// NodeTunnel decides a lease's resolvers off the platform host.
type NodeTunnel struct {
	probe      Probe
	probeHost  string
	resolvConf string
	log        *slog.Logger
}

// NewNodeTunnel asks probe for probeHost (the runner's server URL's host) and
// reads the runner's own resolvers from resolvConf.
func NewNodeTunnel(probe Probe, probeHost, resolvConf string, log *slog.Logger) *NodeTunnel {
	if probe == nil {
		probe = UDPAnswers
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &NodeTunnel{probe: probe, probeHost: probeHost, resolvConf: resolvConf, log: log}
}

type tunnelLookup struct {
	answers bool
	dns     []string
}

func (t *NodeTunnel) lookup() (out tunnelLookup, err error) {
	defer func() {
		if r := recover(); r != nil {
			out, err = tunnelLookup{}, fmt.Errorf("%v", r)
		}
	}()
	if !t.probe(TunnelDNS, t.probeHost, ProbeTimeout) {
		return tunnelLookup{}, nil
	}
	upstreams := UpstreamsBesides(t.resolvConf, TunnelDNSAddress, nil, t.log)
	if len(upstreams) == 0 {
		return tunnelLookup{answers: true}, nil
	}
	return tunnelLookup{answers: true, dns: append([]string{TunnelDNSAddress}, upstreams...)}, nil
}

// Apply is spec with 100.96.0.1 first among its resolvers, or spec itself.
func (t *NodeTunnel) Apply(spec docker.ContainerSpec, name string) docker.ContainerSpec {
	if len(spec.DNS) > 0 {
		return spec
	}
	l, err := t.lookup()
	switch {
	case err != nil:
		t.log.Warn(fmt.Sprintf("system-runner runs %s off the node tunnel: %s", name, err))
		return spec
	case !l.answers:
		t.log.Debug(fmt.Sprintf("system-runner runs %s off the node tunnel: %s does not answer", name, TunnelDNSAddress))
		return spec
	case len(l.dns) == 0:
		t.log.Warn(fmt.Sprintf("system-runner runs %s off the node tunnel although %s answers: no upstream resolver in %s",
			name, TunnelDNSAddress, t.resolvConf))
		return spec
	}
	t.log.Debug(fmt.Sprintf("system-runner puts %s on the node tunnel: resolvers %s", name, javaList(l.dns)))
	return With(spec, l.dns, spec.ExtraNetworks)
}

// Choice is the resolver this node would put first on a lease off the
// overlay created now: 100.96.0.1 when the probe answers and an upstream
// follows it, else "". Logged at DEBUG only.
func (t *NodeTunnel) Choice() string {
	l, err := t.lookup()
	if err != nil {
		t.log.Debug("system-runner's node offers no node tunnel resolver: " + err.Error())
		return ""
	}
	if len(l.dns) == 0 {
		why := TunnelDNSAddress + " does not answer"
		if l.answers {
			why = "no upstream resolver in " + t.resolvConf
		}
		t.log.Debug("system-runner's node offers no node tunnel resolver: " + why)
		return ""
	}
	return l.dns[0]
}

// Resolvers is the node tunnel's resolvers as of now: 100.96.0.1 followed by
// the runner's own upstreams, nil when the probe hears nothing or no upstream
// is left. Asked afresh each time (qits-2090).
func (t *NodeTunnel) Resolvers() []string {
	l, err := t.lookup()
	switch {
	case err != nil:
		t.log.Warn("system-runner runs its own containers off the node tunnel: " + err.Error())
		return nil
	case !l.answers:
		t.log.Debug(fmt.Sprintf("system-runner runs its own containers off the node tunnel: %s does not answer", TunnelDNSAddress))
	case len(l.dns) == 0:
		t.log.Warn(fmt.Sprintf("system-runner runs its own containers off the node tunnel although %s answers: no upstream resolver in %s",
			TunnelDNSAddress, t.resolvConf))
	}
	return l.dns
}

// HostOf is the host of the runner's server URL, the name the probe asks; ""
// when the URL has none.
func HostOf(raw string) string {
	if raw == "" || strings.ContainsAny(raw, " \t") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// OnTunnel reports whether dns is the node tunnel's: 100.96.0.1 first.
func OnTunnel(dns []string) bool { return len(dns) > 0 && dns[0] == TunnelDNSAddress }

// UDPAnswers is the production probe: one "<name> A IN" query, recursion
// desired, to server; true only for a reply from that server carrying the
// query's id, QR set and RCODE 0 (an empty answer section still counts). A
// reply of another id is ignored and the wait goes on; silence until timeout,
// an I/O failure, a name that cannot be asked or any other RCODE is false.
func UDPAnswers(server netip.AddrPort, name string, timeout time.Duration) bool {
	var idBytes [2]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return false
	}
	id := binary.BigEndian.Uint16(idBytes[:])
	query := dnsQuery(id, name)
	if query == nil || !server.IsValid() {
		return false
	}
	conn, err := net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(server))
	if err != nil {
		return false
	}
	defer conn.Close()
	deadline := time.Now().Add(timeout)
	if err := conn.SetDeadline(deadline); err != nil {
		return false
	}
	if _, err := conn.Write(query); err != nil {
		return false
	}
	buf := make([]byte, 512)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return false
		}
		if n < 12 || binary.BigEndian.Uint16(buf[:2]) != id {
			continue
		}
		return buf[2]&0x80 != 0 && buf[3]&0x0f == 0
	}
}

// dnsQuery is the query's bytes, or nil when name is no askable host name.
func dnsQuery(id uint16, name string) []byte {
	host := strings.TrimSuffix(name, ".")
	if host == "" {
		return nil
	}
	out := make([]byte, 12, 12+len(host)+2+4)
	binary.BigEndian.PutUint16(out[0:], id)
	binary.BigEndian.PutUint16(out[2:], 0x0100) // QR 0, OPCODE QUERY, RD 1
	binary.BigEndian.PutUint16(out[4:], 1)      // QDCOUNT
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 {
			return nil
		}
		for _, c := range []byte(label) {
			if c >= 0x80 {
				return nil
			}
		}
		out = append(out, byte(len(label)))
		out = append(out, label...)
	}
	out = append(out, 0)
	if len(out) > 12+255 {
		return nil
	}
	return append(out, 0, 1, 0, 1) // QTYPE A, QCLASS IN
}


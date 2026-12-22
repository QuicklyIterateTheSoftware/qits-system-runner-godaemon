package edge

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Leases on the platform host resolve through qits-dns (qits-3261). Where the
// node's docker daemon has the qits-private overlay, a lease joins it and
// gets qits-dns's virtual IP as its first --dns, then the runner's own
// upstreams for public names. Off the platform host the node tunnel decides
// and this changes nothing. When the node has the overlay and any step
// misses, there is no list and the lease is refused, never a fallback. A
// network inspect that fails with anything but "not found" counts as the
// overlay. Never panics; nothing of the spec is logged (it carries the
// lease's token). Java: PlatformDns.

const (
	// PrivateNetwork is the overlay qits-dns serves on. Java: PlatformDns.NETWORK.
	PrivateNetwork = "qits-private"
	// DNSApplication is the application whose VIP is the first resolver.
	DNSApplication = "qits-dns"
	// AppNameLabel is qits-deployments' application-name label.
	AppNameLabel = "qits.platform.deployments.app-name"
	// ResolvConf is where the runner's own resolvers are read from.
	ResolvConf = "/etc/resolv.conf"
	// ExtServers is the comment line docker writes naming its upstream servers.
	ExtServers = "# ExtServers:"
	// VIPsFormat is the service inspect's template: one "<NetworkID> <Addr>" line per VIP.
	VIPsFormat = `{{range .Endpoint.VirtualIPs}}{{.NetworkID}} {{.Addr}}{{"\n"}}{{end}}`
	// SubnetsFormat is the network inspect's template for the overlay's subnets.
	SubnetsFormat = "{{range .IPAM.Config}}{{.Subnet}} {{end}}"
)

var (
	dockerID = regexp.MustCompile(`^[0-9a-z]{1,128}$`)
	hostForm = regexp.MustCompile(`^host\((.*)\)$`)
	notFound = regexp.MustCompile(`(?i)not found|no such network`)
	spaces   = regexp.MustCompile(`\s+`)
)

// Lookup is one PlatformDns lookup: qits-dns's VIP and the upstreams after
// it, or why not. Overlay is whether the node has qits-private, or could not
// say; only without it may a lease go on.
type Lookup struct {
	VIP       string
	Upstreams []string
	Overlay   bool
	Why       string
}

func offOverlay() Lookup        { return Lookup{} }
func miss(why string) Lookup    { return Lookup{Overlay: true, Why: why} }
func (l Lookup) Found() bool    { return l.VIP != "" }

// DNS is the VIP, then the upstreams: one --dns each. Empty when not found.
func (l Lookup) DNS() []string {
	if !l.Found() {
		return nil
	}
	return append([]string{l.VIP}, l.Upstreams...)
}

// PlatformDNS is the lookup of qits-dns on the node's own docker daemon.
type PlatformDNS struct {
	docker     *runner.Docker
	resolvConf string
	log        *slog.Logger

	mu          sync.Mutex
	lastRefusal string
}

// NewPlatformDNS asks d and reads the runner's resolvers from resolvConf.
func NewPlatformDNS(d *runner.Docker, resolvConf string, log *slog.Logger) *PlatformDNS {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &PlatformDNS{docker: d, resolvConf: resolvConf, log: log}
}

// Apply is spec on qits-private with qits-dns's VIP first among its
// resolvers; spec itself off the platform host; a refusal (non-empty) on the
// platform host when the list cannot be made, spec then unchanged.
func (p *PlatformDNS) Apply(ctx context.Context, spec docker.ContainerSpec, name string) (docker.ContainerSpec, string) {
	lookup := p.lookupSafely(ctx)
	if !lookup.Overlay {
		p.log.Debug(fmt.Sprintf("system-runner leaves %s's resolvers to the node tunnel: this node has no %s network", name, PrivateNetwork))
		return spec, ""
	}
	if !lookup.Found() {
		return spec, p.refuse(name, lookup.Why)
	}
	extra := slices.Clone(spec.ExtraNetworks)
	if spec.Network != PrivateNetwork && !slices.Contains(extra, PrivateNetwork) {
		extra = append(extra, PrivateNetwork)
	}
	resolved := With(spec, lookup.DNS(), extra)
	for _, s := range resolved.DNS {
		if _, err := docker.RequireDNSServer(s); err != nil {
			return spec, p.refuse(name, err.Error())
		}
	}
	p.mu.Lock()
	p.lastRefusal = ""
	p.mu.Unlock()
	p.log.Debug(fmt.Sprintf("system-runner puts %s on %s: resolvers %v", name, PrivateNetwork, javaList(lookup.DNS())))
	return resolved, ""
}

// Choice is the node's answer for the periodic look (qits-2091), logged at
// DEBUG only: the lookup Apply acts on.
func (p *PlatformDNS) Choice(ctx context.Context) Lookup {
	lookup := p.lookupSafely(ctx)
	if lookup.Overlay && !lookup.Found() {
		p.log.Debug("system-runner's node has no qits-dns resolver list: " + lookup.Why)
	}
	return lookup
}

// SuccessorResolvers is the list a successor runner is started with on
// qits-private (qits-2775): the list Apply gives a lease. Not found off the
// platform host; not found with an ERROR when the node has the overlay and
// the list cannot be made.
func (p *PlatformDNS) SuccessorResolvers(ctx context.Context) Lookup {
	lookup := p.lookupSafely(ctx)
	if lookup.Overlay && !lookup.Found() {
		p.log.Error(fmt.Sprintf("system-runner cannot give its successor qits-dns as resolver: %s. It starts it without"+
			" resolvers of its own; if that successor cannot reach its server, the rollover"+
			" times out and this runner stays", lookup.Why))
	}
	return lookup
}

func (p *PlatformDNS) refuse(name, why string) string {
	reason := "this node has the " + PrivateNetwork + " network, but no resolver list with " +
		DNSApplication + " first can be made: " + why
	p.mu.Lock()
	repeat := reason == p.lastRefusal
	p.lastRefusal = reason
	p.mu.Unlock()
	if repeat {
		p.log.Debug(fmt.Sprintf("system-runner refuses to create %s: %s", name, reason))
	} else {
		p.log.Error(fmt.Sprintf("system-runner refuses to create %s: %s", name, reason))
	}
	return reason
}

func (p *PlatformDNS) lookupSafely(ctx context.Context) (out Lookup) {
	defer func() {
		if r := recover(); r != nil {
			out = miss(fmt.Sprintf("the lookup failed: %v", r))
		}
	}()
	return p.lookup(ctx)
}

func (p *PlatformDNS) lookup(ctx context.Context) Lookup {
	a := p.docker.Argv
	network := p.docker.Run(ctx, a.SwarmNetworkInspect(PrivateNetwork, "{{.Id}}"))
	if !network.OK() && (network.TimedOut || !notFound.MatchString(network.Detail())) {
		return miss("docker could not say whether " + PrivateNetwork + " exists: " + brief(network))
	}
	networkID := ""
	if network.OK() {
		networkID = lastLine(network.Stdout)
	}
	if !dockerID.MatchString(networkID) {
		return offOverlay()
	}
	listed := p.docker.Run(ctx, a.ServiceLsQuiet([]string{docker.LabelFilter(AppNameLabel, DNSApplication)}))
	if !listed.OK() {
		return miss("docker service ls answered " + brief(listed))
	}
	services := lines(listed.Stdout)
	if len(services) != 1 || !dockerID.MatchString(services[0]) {
		return miss(fmt.Sprintf("expected exactly one swarm service labelled %s=%s, found %d",
			AppNameLabel, DNSApplication, len(services)))
	}
	service := services[0]
	inspected := p.docker.Run(ctx, a.ServiceInspect(service, VIPsFormat))
	if !inspected.OK() {
		return miss("docker service inspect " + service + " answered " + brief(inspected))
	}
	vip, ok := VIPOn(inspected.Stdout, networkID)
	if !ok {
		return miss(fmt.Sprintf("the %s service %s has no single virtual IP on %s (%s)",
			DNSApplication, service, PrivateNetwork, networkID))
	}
	upstreams := UpstreamsBesides(p.resolvConf, vip, p.subnets(ctx), p.log)
	if len(upstreams) == 0 {
		return miss(p.resolvConf + " names no upstream resolver besides loopback and " + PrivateNetwork +
			"'s own subnet, and a list holding only " + DNSApplication + "'s VIP would answer every public name REFUSED")
	}
	return Lookup{VIP: vip, Upstreams: upstreams, Overlay: true}
}

// subnets is qits-private's subnets; none when the inspect fails, which then drops nothing.
func (p *PlatformDNS) subnets(ctx context.Context) []string {
	inspected := p.docker.Run(ctx, p.docker.Argv.SwarmNetworkInspect(PrivateNetwork, SubnetsFormat))
	if !inspected.OK() {
		return nil
	}
	var out []string
	for _, line := range lines(inspected.Stdout) {
		for _, s := range spaces.Split(line, -1) {
			if strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

// VIPOn is the Addr of the one line whose NetworkID is the overlay's, without
// its prefix; false when no line or more than one names it, or the address
// is not a literal.
func VIPOn(vipLines, networkID string) (string, bool) {
	var found []string
	for _, line := range lines(vipLines) {
		fields := spaces.Split(line, -1)
		if len(fields) == 2 && fields[0] == networkID {
			addr, _, _ := strings.Cut(fields[1], "/")
			found = append(found, addr)
		}
	}
	if len(found) != 1 {
		return "", false
	}
	return dnsServer(found[0])
}

// UpstreamsBesides is the runner's upstream resolvers as Upstreams reads them
// from resolvConf, without first and without every IPv4 address inside one
// of subnets; empty when the file cannot be read. NodeTunnel shares it.
func UpstreamsBesides(resolvConf, first string, subnets []string, log *slog.Logger) []string {
	text, err := os.ReadFile(resolvConf)
	if err != nil {
		if log != nil {
			log.Debug(fmt.Sprintf("system-runner could not read %s: %s", resolvConf, err))
		}
		return nil
	}
	var out []string
	for _, s := range Upstreams(string(text)) {
		if s == first || slices.ContainsFunc(subnets, func(subnet string) bool { return Inside(s, subnet) }) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// Inside reports whether an IPv4 literal lies inside an IPv4 CIDR. An IPv6
// address, or a subnet that does not parse, is never inside.
func Inside(address, cidr string) bool {
	network, ok := ipv4Prefix(cidr)
	value := ipv4Address(address)
	return ok && value >= 0 && network.contains(value)
}

// Upstreams is the servers of the first "# ExtServers: [a b host(c)]" line
// (host(x) is x) when there is one, else every nameserver line's, in order.
// Loopback and anything that is not an address literal are skipped, repeats
// kept once.
func Upstreams(resolvConfText string) []string {
	var all []string
	for _, l := range strings.Split(strings.ReplaceAll(resolvConfText, "\r\n", "\n"), "\n") {
		all = append(all, strings.TrimSpace(l))
	}
	var candidates []string
	ext := slices.IndexFunc(all, func(l string) bool { return strings.HasPrefix(l, ExtServers) })
	if ext >= 0 {
		rest := strings.TrimSpace(all[ext][len(ExtServers):])
		rest = strings.TrimPrefix(rest, "[")
		if i := strings.LastIndex(rest, "]"); i >= 0 {
			rest = rest[:i]
		}
		for _, token := range spaces.Split(strings.TrimSpace(rest), -1) {
			if m := hostForm.FindStringSubmatch(token); m != nil {
				token = m[1]
			}
			candidates = append(candidates, token)
		}
	} else {
		for _, l := range all {
			fields := spaces.Split(l, -1)
			if len(fields) >= 2 && fields[0] == "nameserver" {
				candidates = append(candidates, fields[1])
			}
		}
	}
	var servers []string
	for _, c := range candidates {
		if s, ok := dnsServer(c); ok && !loopback(s) && !slices.Contains(servers, s) {
			servers = append(servers, s)
		}
	}
	return servers
}

func dnsServer(candidate string) (string, bool) {
	if _, err := docker.RequireDNSServer(candidate); err != nil {
		return "", false
	}
	return candidate, true
}

// loopback is 127.0.0.0/8 or ::1; a literal that does not parse counts as one.
func loopback(literal string) bool {
	a, err := netip.ParseAddr(literal)
	return err != nil || a.Unmap().IsLoopback()
}

// With is spec with its resolvers and extra networks replaced and every other
// field as it was (a kvm lease's device and group included, qits-4172).
func With(spec docker.ContainerSpec, dns, extraNetworks []string) docker.ContainerSpec {
	spec.DNS = slices.Clone(dns)
	spec.ExtraNetworks = slices.Clone(extraNetworks)
	return spec
}

// --- small helpers ------------------------------------------------------------------------------

func lines(output string) []string {
	var out []string
	for _, l := range strings.Split(output, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

func lastLine(output string) string {
	ls := lines(output)
	if len(ls) == 0 {
		return ""
	}
	return ls[len(ls)-1]
}

// brief is "exit N: " (unless it timed out) and docker's words, at most their
// last 400 characters. Java: PlatformDns.brief, LeaseLauncher.brief.
func brief(r runner.DockerResult) string {
	prefix := ""
	if !r.TimedOut {
		prefix = "exit " + strconv.Itoa(r.ExitCode) + ": "
	}
	return prefix + briefText(r.Detail())
}

func briefText(text string) string {
	s := []rune(strings.TrimSpace(text))
	if len(s) > 400 {
		return "…" + string(s[len(s)-400:])
	}
	return string(s)
}

// javaList renders a list as Java's List.toString does: [a, b].
func javaList(items []string) string { return "[" + strings.Join(items, ", ") + "]" }

// --- IPv4 as Go's netip parses it: four decimal octets. Java: NodeTunnelFile.Ipv4 ---------------

const octet = `(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])`

var (
	ipv4Re     = regexp.MustCompile(`^` + octet + `\.` + octet + `\.` + octet + `\.` + octet + `$`)
	prefixBits = regexp.MustCompile(`^([0-9]|[12][0-9]|3[0-2])$`)
)

// ipv4Address is the address as an unsigned 32-bit value, or -1.
func ipv4Address(text string) int64 {
	if !ipv4Re.MatchString(text) {
		return -1
	}
	var v int64
	for _, part := range strings.Split(text, ".") {
		n, _ := strconv.ParseInt(part, 10, 64)
		v = v<<8 | n
	}
	return v
}

type ipv4Net struct{ addr, bits int64 }

func ipv4Prefix(text string) (ipv4Net, bool) {
	slash := strings.Index(text, "/")
	if slash < 0 || !prefixBits.MatchString(text[slash+1:]) {
		return ipv4Net{}, false
	}
	a := ipv4Address(text[:slash])
	if a < 0 {
		return ipv4Net{}, false
	}
	bits, _ := strconv.ParseInt(text[slash+1:], 10, 64)
	return ipv4Net{a, bits}, true
}

func mask(bits int64) int64 {
	if bits == 0 {
		return 0
	}
	return (0xFFFFFFFF << (32 - bits)) & 0xFFFFFFFF
}

func (p ipv4Net) masked() bool               { return p.addr&mask(p.bits) == p.addr }
func (p ipv4Net) contains(address int64) bool { return address&mask(p.bits) == p.addr&mask(p.bits) }
func (p ipv4Net) overlaps(o ipv4Net) bool {
	bits := min(p.bits, o.bits)
	return p.addr&mask(bits) == o.addr&mask(bits)
}

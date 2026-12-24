package edge

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// The node's tunnel.json follows network-access (qits-3259). One round runs
// after each NodeTunnelUpdate round, on its goroutine:
//
//  1. GET <network-access>/api/nodes/<targetId>/tunnel with the runner's own
//     bearer. Any answer but a 200 with a valid tunnel leaves the node as it is;
//  2. the host's tunnel.json, read by the helper (mode tunnel-read). Equal to
//     the answer: nothing to do;
//  3. the rule: the answer may change only edge.routedCidrs and edge.mtu;
//  4. the answer, written as qits-node-tunnel writes it, is staged in the
//     state volume and the helper (mode tunnel-install) swaps it in and
//     restarts the unit, putting the old file back when it does not stay up.
//     An answer that was rolled back, or whose old file could not be put back
//     (an ERROR), is not tried again by this process;
//  5. when the tunnel's DNS answered before the restart, it must answer again
//     within TunnelBack; otherwise the helper (mode tunnel-restore) puts the
//     old file back. An answer put back is not tried again by this process. A
//     restore whose helper docker did not run is tried again first thing in
//     the next round, unless the tunnel answers by then (qits-4383).
//
// Each outcome is logged once when it differs from the round before, and at
// DEBUG while it stays the same. Never panics. Java: NodeTunnelFile.

const (
	// StagedTunnelFile is where the staged file sits below the state directory.
	StagedTunnelFile = "node-tunnel/tunnel.json"
	// TunnelBack is how long the tunnel's DNS has to answer again after the restart.
	TunnelBack = 60 * time.Second
	// TunnelProbeEvery is how often it is asked within TunnelBack.
	TunnelProbeEvery = 2 * time.Second
)

// FileHost is the node's side of tunnel.json; the seam a test scripts.
type FileHost interface {
	// ReadTunnel is the host's tunnel.json, "absent" when it has none; ok false when unreadable.
	ReadTunnel(ctx context.Context) (text string, ok bool)
	// InstallTunnel installs the staged file of sha256: the helper's result.
	InstallTunnel(ctx context.Context, sha256 string) runner.DockerResult
	// RestoreTunnel puts tunnel.json.old back and restarts the unit.
	RestoreTunnel(ctx context.Context) runner.DockerResult
}

// Answer is what the server answered. Body is empty on a 304.
type Answer struct {
	Status  int
	Body    []byte
	ETag    string
	Version string
}

// Fetch is the download; the seam a test scripts.
type Fetch func(ctx context.Context, url, bearer string, ifNoneMatch []string) (Answer, error)

// Bearer is the runner's own access token.
type Bearer func(ctx context.Context) (string, error)

// Pause waits d unless ctx ends first; the seam a test skips.
type Pause func(ctx context.Context, d time.Duration) error

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// helperAnswers are tunnel-restore's exits that are its own answer: not joined,
// nothing done, or not staying up.
var helperAnswers = []int{10, 11, 21}

// TunnelFile keeps the node's tunnel.json current.
type TunnelFile struct {
	url       string
	targetID  string
	stateDir  string
	host      FileHost
	fetch     Fetch
	bearer    Bearer
	probe     Probe
	probeName string
	pause     Pause
	// log is where each changed outcome goes; a test counts them.
	log func(level slog.Level, message string)

	// Only the update goroutine touches these.
	state     string
	refused   map[string]bool
	restoring *netip.AddrPort
}

// NewTunnelFile is the refresh against network-access at url for targetID.
func NewTunnelFile(url, targetID, stateDir string, host FileHost, fetch Fetch, bearer Bearer,
	probe Probe, probeName string, pause Pause, log *slog.Logger) *TunnelFile {
	if pause == nil {
		pause = sleep
	}
	if probe == nil {
		probe = UDPAnswers
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &TunnelFile{url: url, targetID: targetID, stateDir: stateDir, host: host, fetch: fetch,
		bearer: bearer, probe: probe, probeName: probeName, pause: pause, refused: map[string]bool{},
		log: func(level slog.Level, message string) { log.Log(context.Background(), level, message) }}
}

// State is the last round's outcome.
func (f *TunnelFile) State() string { return f.state }

// RoundSafely is Round, a panic logged as a failure.
func (f *TunnelFile) RoundSafely(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			f.note(slog.LevelWarn, "failed", fmt.Sprintf("system-runner could not refresh tunnel.json: %v", r))
		}
	}()
	f.Round(ctx)
}

// Round is one round; see the package comment above.
func (f *TunnelFile) Round(ctx context.Context) {
	if f.restoring != nil {
		dns := *f.restoring
		f.restoring = nil
		if !f.probe(dns, f.probeName, ProbeTimeout) {
			f.restore(ctx, dns, "an earlier change")
			return
		}
	}
	bctx, cancel := context.WithTimeout(ctx, time.Minute)
	token, err := f.bearer(bctx)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		f.note(slog.LevelWarn, "no-bearer", "system-runner cannot ask for its tunnel answer: no bearer ("+err.Error()+")")
		return
	}
	answer, err := f.fetch(ctx, f.url+"/api/nodes/"+f.targetID+"/tunnel", token, nil)
	if err != nil {
		f.note(slog.LevelWarn, "unreachable", "system-runner could not ask "+f.url+" for its tunnel answer: "+
			err.Error()+"; tunnel.json is left as it is")
		return
	}
	if answer.Status != 200 {
		hint := ""
		if answer.Status == 403 {
			hint = " (its bearer must name this target: context_id, qits-3282)"
		}
		f.note(slog.LevelWarn, "status-"+strconv.Itoa(answer.Status), "system-runner asked for its tunnel answer and got "+
			strconv.Itoa(answer.Status)+hint+"; tunnel.json is left as it is")
		return
	}
	served, err := ParseTunnel(string(answer.Body))
	if err != nil {
		f.note(slog.LevelWarn, "invalid-answer", "system-runner refuses its tunnel answer: "+err.Error())
		return
	}
	read, ok := f.host.ReadTunnel(ctx)
	if !ok {
		f.note(slog.LevelWarn, "unreadable", "system-runner could not read the node's tunnel.json; it is left as it is")
		return
	}
	if read == "absent" {
		f.note(slog.LevelInfo, "absent", "system-runner's node has no tunnel.json; it writes none (the install line does)")
		return
	}
	current, err := ParseTunnel(read)
	if err != nil {
		f.note(slog.LevelWarn, "invalid-file", "system-runner leaves the node's tunnel.json as it is: "+err.Error())
		return
	}
	if current.Equal(served) {
		f.note(slog.LevelDebug, "current", "system-runner's tunnel.json is current")
		return
	}
	if foreign := current.DiffersBeyondRoutes(served); foreign != "" {
		f.note(slog.LevelWarn, "foreign-"+foreign, "system-runner refuses a tunnel answer with another "+foreign+
			"; tunnel.json is left as it is. Join again with the install line to take it")
		return
	}
	body := []byte(served.Render())
	sha := Sha256(body)
	if f.refused[sha] {
		f.note(slog.LevelDebug, "refused-"+sha, "system-runner does not try again a tunnel answer that did not come up")
		return
	}
	f.apply(ctx, current, served, body, sha)
}

func (f *TunnelFile) apply(ctx context.Context, current, served Tunnel, body []byte, sha string) {
	dns := netip.AddrPortFrom(netip.MustParseAddr(current.DNSAddress), TunnelDNSPort)
	answeredBefore := f.probe(dns, f.probeName, ProbeTimeout)
	staged := filepath.Join(f.stateDir, StagedTunnelFile)
	change := current.DescribeChange(served)
	ok := func() bool {
		defer func() { _ = os.Remove(staged) }()
		if err := os.MkdirAll(filepath.Dir(staged), 0o755); err != nil {
			f.note(slog.LevelWarn, "stage-failed", "system-runner could not stage tunnel.json in "+staged+": "+err.Error())
			return false
		}
		if err := os.WriteFile(staged, body, 0o644); err != nil {
			f.note(slog.LevelWarn, "stage-failed", "system-runner could not stage tunnel.json in "+staged+": "+err.Error())
			return false
		}
		f.log(slog.LevelInfo, "system-runner updates tunnel.json: "+change)
		result := f.host.InstallTunnel(ctx, sha)
		if result.ExitCode == RolledBack {
			f.refused[sha] = true
			f.note(slog.LevelWarn, "rolled-back", "system-runner put tunnel.json back: the unit did not stay up with "+change)
			return false
		}
		if result.ExitCode == NotPutBack {
			f.refused[sha] = true
			f.note(slog.LevelError, "not-put-back-"+sha, "system-runner could not update tunnel.json ("+change+"): "+notBack(result, "the old file")+
				". On the node: "+putBackByHand("/etc/qits/node-tunnel/tunnel.json"))
			return false
		}
		if !result.OK() {
			timed := ""
			if result.TimedOut {
				timed = " (timed out)"
			}
			f.note(slog.LevelError, "install-failed", "system-runner could not update tunnel.json: exit "+
				strconv.Itoa(result.ExitCode)+timed+", "+result.Detail())
			return false
		}
		return true
	}()
	if !ok {
		return
	}
	if !answeredBefore {
		f.note(slog.LevelInfo, "applied", "system-runner updated tunnel.json ("+change+"); the unit stays up. The tunnel's"+
			" DNS did not answer before the change either, so it is not checked")
		return
	}
	if f.backWithin(ctx, dns) {
		f.note(slog.LevelInfo, "applied", "system-runner updated tunnel.json ("+change+"); the tunnel answers again")
		return
	}
	f.refused[sha] = true
	f.restore(ctx, dns, change)
}

func (f *TunnelFile) restore(ctx context.Context, dns netip.AddrPort, change string) {
	restored := f.host.RestoreTunnel(ctx)
	if restored.OK() {
		f.note(slog.LevelWarn, "restored", fmt.Sprintf("system-runner put the previous tunnel.json back: the tunnel did not answer within %d s of %s",
			int64(TunnelBack/time.Second), change))
		return
	}
	again := !slices.Contains(helperAnswers, restored.ExitCode)
	if again {
		f.restoring = &dns
	}
	tries := ""
	if again {
		tries = "; it tries again in the next round"
	}
	f.note(slog.LevelError, "restore-failed", "system-runner could not put the previous tunnel.json back (exit "+
		strconv.Itoa(restored.ExitCode)+", "+restored.Detail()+")"+tries+". On the node: cp -p "+
		"/etc/qits/node-tunnel/tunnel.json.old /etc/qits/node-tunnel/tunnel.json && systemctl restart qits-node-tunnel")
}

func (f *TunnelFile) backWithin(ctx context.Context, dns netip.AddrPort) bool {
	tries := max(1, int64(TunnelBack/TunnelProbeEvery))
	for i := int64(0); i < tries; i++ {
		if f.probe(dns, f.probeName, ProbeTimeout) {
			return true
		}
		if f.pause(ctx, TunnelProbeEvery) != nil {
			return false
		}
	}
	return false
}

// note logs message at level when the outcome is not the last round's, else at DEBUG.
func (f *TunnelFile) note(level slog.Level, next, message string) {
	if next == f.state {
		level = slog.LevelDebug
	}
	f.log(level, message)
	f.state = next
}

// --- the answer ---------------------------------------------------------------------------------

// Tunnel is one tunnel answer, as qits-network-access's TunnelDto and the
// access client's tunnel.Tunnel. RoutedCidrs is empty when the answer leaves it out.
type Tunnel struct {
	PeerID        string
	TunnelIP      string
	PublicKey     string
	PublicAddress string
	ListenPort    int
	DNSAddress    string
	TunnelCidr    string
	MTU           int
	Domain        string
	RoutedCidrs   []string
}

// Equal compares every field.
func (t Tunnel) Equal(o Tunnel) bool {
	return t.PeerID == o.PeerID && t.TunnelIP == o.TunnelIP && t.PublicKey == o.PublicKey &&
		t.PublicAddress == o.PublicAddress && t.ListenPort == o.ListenPort && t.DNSAddress == o.DNSAddress &&
		t.TunnelCidr == o.TunnelCidr && t.MTU == o.MTU && t.Domain == o.Domain && slices.Equal(t.RoutedCidrs, o.RoutedCidrs)
}

type tunnelParseError struct{ msg string }

func (e tunnelParseError) Error() string { return e.msg }

// ParseTunnel reads and validates a tunnel answer; the error names every problem.
func ParseTunnel(text string) (Tunnel, error) {
	dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(text)))
	dec.UseNumber()
	var root map[string]any
	notOne := func(err error) error { return tunnelParseError{"the tunnel answer is not one: " + err.Error()} }
	if err := dec.Decode(&root); err != nil {
		return Tunnel{}, notOne(err)
	}
	if dec.More() {
		return Tunnel{}, notOne(errors.New("more than one JSON value"))
	}
	if root == nil {
		return Tunnel{}, notOne(errors.New("not an object"))
	}
	edge, ok := root["edge"].(map[string]any)
	if !ok {
		if root["edge"] == nil {
			return Tunnel{}, tunnelParseError{"the tunnel answer has no edge"}
		}
		return Tunnel{}, notOne(errors.New("edge is not an object"))
	}
	var problem error
	str := func(o map[string]any, key string) string {
		v, present := o[key]
		if !present || v == nil {
			return ""
		}
		s, isString := v.(string)
		if !isString && problem == nil {
			problem = notOne(fmt.Errorf("%s is not a string", key))
		}
		return s
	}
	integer := func(key string) int {
		n, isNumber := edge[key].(json.Number)
		f, err := n.Float64()
		if !isNumber || err != nil || f != math.Trunc(f) || math.IsInf(f, 0) {
			if problem == nil {
				problem = tunnelParseError{"edge." + key + " is not a whole number"}
			}
			return 0
		}
		return int(f)
	}
	var cidrs []string
	if routed, present := edge["routedCidrs"]; present && routed != nil {
		list, isList := routed.([]any)
		if !isList {
			return Tunnel{}, notOne(errors.New("edge.routedCidrs is not an array"))
		}
		for _, v := range list {
			s, isString := v.(string)
			if !isString && v != nil {
				return Tunnel{}, notOne(errors.New("edge.routedCidrs holds a value that is not a string"))
			}
			cidrs = append(cidrs, s)
		}
	}
	t := Tunnel{
		PeerID:        str(root, "peerId"),
		TunnelIP:      str(root, "tunnelIp"),
		PublicKey:     str(edge, "publicKey"),
		PublicAddress: str(edge, "publicAddress"),
		ListenPort:    integer("listenPort"),
		DNSAddress:    str(edge, "dnsAddress"),
		TunnelCidr:    str(edge, "tunnelCidr"),
		MTU:           integer("mtu"),
		Domain:        str(edge, "domain"),
		RoutedCidrs:   cidrs,
	}
	if problem != nil {
		return Tunnel{}, problem
	}
	if problems := t.Problems(); len(problems) > 0 {
		return Tunnel{}, tunnelParseError{"the tunnel answer is unusable: " + strings.Join(problems, "; ")}
	}
	return t, nil
}

// Problems is the access client's tunnel.Validate, rule for rule.
func (t Tunnel) Problems() []string {
	var problems []string
	if strings.TrimSpace(t.PeerID) == "" {
		problems = append(problems, "no peerId")
	}
	network, netOK := ipv4Prefix(t.TunnelCidr)
	if !netOK {
		problems = append(problems, fmt.Sprintf("edge.tunnelCidr %q is not an IPv4 CIDR", t.TunnelCidr))
	}
	for _, field := range [][2]string{{"tunnelIp", t.TunnelIP}, {"edge.dnsAddress", t.DNSAddress}} {
		address := ipv4Address(field[1])
		if address < 0 {
			problems = append(problems, fmt.Sprintf("%s %q is not an IPv4 address", field[0], field[1]))
		} else if netOK && !network.contains(address) {
			problems = append(problems, field[0]+" "+field[1]+" is outside "+t.TunnelCidr)
		}
	}
	if !isWireGuardKey(t.PublicKey) {
		problems = append(problems, "edge.publicKey is not a WireGuard public key")
	}
	if strings.TrimSpace(t.PublicAddress) == "" {
		problems = append(problems, "no edge.publicAddress")
	}
	if t.ListenPort < 1 || t.ListenPort > 65535 {
		problems = append(problems, "edge.listenPort "+strconv.Itoa(t.ListenPort)+" is not a port")
	}
	if t.MTU < 576 || t.MTU > 9000 {
		problems = append(problems, "edge.mtu "+strconv.Itoa(t.MTU)+" is out of range")
	}
	if strings.TrimSpace(t.Domain) == "" {
		problems = append(problems, "no edge.domain")
	}
	var seen []ipv4Net
	for _, cidr := range t.RoutedCidrs {
		p, ok := ipv4Prefix(cidr)
		if !ok || !p.masked() || p.bits < 8 {
			problems = append(problems, fmt.Sprintf("edge.routedCidrs %q is not an IPv4 network (/8 to /32)", cidr))
			continue
		}
		if netOK && p.overlaps(network) {
			problems = append(problems, "edge.routedCidrs "+cidr+" overlaps the tunnel network "+t.TunnelCidr)
			continue
		}
		for _, other := range seen {
			if p.overlaps(other) {
				problems = append(problems, "edge.routedCidrs "+cidr+" overlaps another routed network")
			}
		}
		seen = append(seen, p)
	}
	return problems
}

func isWireGuardKey(key string) bool {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(key))
	return err == nil && len(b) == 32 && key != ""
}

// DiffersBeyondRoutes is the first field, besides routedCidrs and mtu, in
// which next differs from t; "" when there is none.
func (t Tunnel) DiffersBeyondRoutes(next Tunnel) string {
	switch {
	case t.PeerID != next.PeerID:
		return "peerId"
	case t.TunnelIP != next.TunnelIP:
		return "tunnelIp"
	case t.PublicKey != next.PublicKey:
		return "edge.publicKey"
	case t.PublicAddress != next.PublicAddress:
		return "edge.publicAddress"
	case t.ListenPort != next.ListenPort:
		return "edge.listenPort"
	case t.TunnelCidr != next.TunnelCidr:
		return "edge.tunnelCidr"
	case t.DNSAddress != next.DNSAddress:
		return "edge.dnsAddress"
	case t.Domain != next.Domain:
		return "edge.domain"
	}
	return ""
}

// DescribeChange is what changes from t to next, for the log.
func (t Tunnel) DescribeChange(next Tunnel) string {
	var parts []string
	if !slices.Equal(t.RoutedCidrs, next.RoutedCidrs) {
		parts = append(parts, "routedCidrs "+javaList(t.RoutedCidrs)+" -> "+javaList(next.RoutedCidrs))
	}
	if t.MTU != next.MTU {
		parts = append(parts, "mtu "+strconv.Itoa(t.MTU)+" -> "+strconv.Itoa(next.MTU))
	}
	if len(parts) == 0 {
		return "no field"
	}
	return strings.Join(parts, ", ")
}

// Render is the file as the access client's tunnel.Save writes it: Go's
// json.MarshalIndent(t, "", "  ") and a newline, routedCidrs left out when empty.
func (t Tunnel) Render() string {
	var b bytes.Buffer
	b.WriteString("{\n")
	b.WriteString("  \"peerId\": " + quoteJSON(t.PeerID) + ",\n")
	b.WriteString("  \"tunnelIp\": " + quoteJSON(t.TunnelIP) + ",\n")
	b.WriteString("  \"edge\": {\n")
	b.WriteString("    \"publicKey\": " + quoteJSON(t.PublicKey) + ",\n")
	b.WriteString("    \"publicAddress\": " + quoteJSON(t.PublicAddress) + ",\n")
	b.WriteString("    \"listenPort\": " + strconv.Itoa(t.ListenPort) + ",\n")
	b.WriteString("    \"dnsAddress\": " + quoteJSON(t.DNSAddress) + ",\n")
	b.WriteString("    \"tunnelCidr\": " + quoteJSON(t.TunnelCidr) + ",\n")
	b.WriteString("    \"mtu\": " + strconv.Itoa(t.MTU) + ",\n")
	b.WriteString("    \"domain\": " + quoteJSON(t.Domain))
	if len(t.RoutedCidrs) > 0 {
		b.WriteString(",\n    \"routedCidrs\": [\n")
		for i, c := range t.RoutedCidrs {
			b.WriteString("      " + quoteJSON(c))
			if i+1 < len(t.RoutedCidrs) {
				b.WriteString(",\n")
			} else {
				b.WriteString("\n")
			}
		}
		b.WriteString("    ]")
	}
	b.WriteString("\n  }\n}\n")
	return b.String()
}

// quoteJSON is a JSON string as Go's encoder writes it, HTML characters escaped.
func quoteJSON(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range s {
		switch c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if c < 0x20 || c == '<' || c == '>' || c == '&' || c == '\u2028' || c == '\u2029' {
				fmt.Fprintf(&b, `\u%04x`, c)
			} else {
				b.WriteRune(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

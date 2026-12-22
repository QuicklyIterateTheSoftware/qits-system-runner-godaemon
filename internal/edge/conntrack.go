package edge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Stale UDP conntrack entries go when a container with a host-published UDP
// port starts (qits-3554). On a goroutine of its own: docker events for
// container starts is kept open (every running container swept once before
// the first stream and before each one after a stream that failed; a stream
// renewed after its hold starts with --since the second the last one ended);
// per started container its host UDP ports; docker_gwbridge's first subnet
// (no such network: nothing is done); ONE helper per container and slot from
// the runner's own image, which runs conntrack -D -p udp --orig-port-src
// <port> -s <subnet> per port, at the start and again after ConntrackSchedule's
// delays. Bounded: at most ConntrackMaxPorts ports per container, a (port,
// subnet, slot) already queued is not queued again, at most ConntrackMaxQueued
// slots wait, a container is acted on at most once per ConntrackMinInterval,
// and helpers run one at a time. The ports and the subnet are checked before
// they reach an argv, each one argument after the fixed script. Each helper
// has a name of its own (qits-4386) and one docker did not answer in time is
// removed in the background. Never panics. Java: UdpConntrackSweep.

const (
	// ConntrackPurpose is the helper's name purpose: qits-system-runner-conntrack-<id8>-<suffix>.
	ConntrackPurpose = "conntrack"
	// Gwbridge is the swarm task bridge whose addresses the stale entries come from.
	Gwbridge = "docker_gwbridge"
	// PortsFormat is one "<key>=<host port> <host port> ;" group per exposed port.
	PortsFormat = "{{range $p, $b := .NetworkSettings.Ports}}{{$p}}={{range $b}}{{.HostPort}} {{end}};{{end}}"
	// SubnetFormat is the bridge's first subnet.
	SubnetFormat = "{{(index .IPAM.Config 0).Subnet}}"
	// EventsFormat is one container id per start.
	EventsFormat = "{{.Actor.ID}}"
	// ConntrackMaxPorts is the most ports acted on per container: the lowest this many.
	ConntrackMaxPorts = 16
	// ConntrackMaxQueued is the most helper slots waiting at once.
	ConntrackMaxQueued = 32
	// ConntrackMinInterval is how often one container id is acted on at most.
	ConntrackMinInterval = 10 * time.Second
	// ConntrackHold is how long one events stream is held before it is started again.
	ConntrackHold = time.Hour
	// ConntrackRestartPause is the pause before an events stream that failed is started again.
	ConntrackRestartPause = 5 * time.Second
)

// ConntrackSchedule is when the helper runs after a start: at once, then twice more.
var ConntrackSchedule = []time.Duration{0, 10 * time.Second, 60 * time.Second}

// ConntrackScript is the helper's script: $1 the subnet, the rest the ports.
// One "qits-conntrack <port> <exit> <conntrack's summary>" line per port.
const ConntrackScript = `s=$1; shift
for p in "$@"; do
  out=$(conntrack -D -p udp --orig-port-src "$p" -s "$s" 2>&1 >/dev/null)
  echo "qits-conntrack $p $? $out"
done
`

var (
	containerID = regexp.MustCompile(`^[0-9a-f]{12,64}$`)
	portRe      = regexp.MustCompile(`^[1-9][0-9]{0,4}$`)
	ipv4CIDR    = regexp.MustCompile(`^([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})/([0-9]{1,2})$`)
	ipv6CIDR    = regexp.MustCompile(`^[0-9a-fA-F:]{2,39}/([0-9]{1,3})$`)
	deletedRe   = regexp.MustCompile(`([0-9]+) flow entries have been deleted`)
	resultLine  = regexp.MustCompile(`^qits-conntrack ([0-9]{1,5}) ([0-9]{1,3}) (.*)$`)
)

// EventStream holds argv open for hold, handing each line to line; the seam
// a test scripts. Production: docker.Stream.
type EventStream func(ctx context.Context, argv []string, hold time.Duration, line func(string)) docker.Result

// Scheduler runs task after delay; the seam a test records.
type Scheduler func(delay time.Duration, task func())

// ConntrackSweep clears stale UDP conntrack entries.
type ConntrackSweep struct {
	docker   *runner.Docker
	stream   EventStream
	image    func(ctx context.Context) string
	runnerID string
	schedule Scheduler
	pause    Pause
	now      func() time.Time
	suffix   func() string
	log      *slog.Logger

	closeOnce sync.Once
	closed    chan struct{}
	runMu     sync.Mutex // helpers one at a time
	startMu   sync.Mutex
	started   bool

	mu        sync.Mutex
	queued    map[string]bool
	waiting   int
	lastActed map[string]time.Time

	// since is where the next stream starts; nil for "sweep, then from now".
	// Only the stream goroutine touches it.
	since *int64
}

// ConntrackOptions are the seams; every zero field has its production value.
type ConntrackOptions struct {
	Stream   EventStream
	Schedule Scheduler
	Pause    Pause
	Now      func() time.Time
	// Suffix names one helper call: a short random by default (qits-4386).
	Suffix func() string
}

// NewConntrackSweep sweeps through d with helpers from image.
func NewConntrackSweep(d *runner.Docker, image func(ctx context.Context) string, runnerID string, o ConntrackOptions, log *slog.Logger) *ConntrackSweep {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	s := &ConntrackSweep{docker: d, stream: o.Stream, image: image, runnerID: runnerID, schedule: o.Schedule,
		pause: o.Pause, now: o.Now, suffix: o.Suffix, log: log, closed: make(chan struct{}),
		queued: map[string]bool{}, lastActed: map[string]time.Time{}}
	if s.stream == nil {
		s.stream = func(ctx context.Context, argv []string, hold time.Duration, line func(string)) docker.Result {
			return docker.Stream(ctx, "", argv, nil, nil, hold, line)
		}
	}
	if s.schedule == nil {
		s.schedule = func(delay time.Duration, task func()) {
			time.AfterFunc(delay, func() {
				s.runMu.Lock()
				defer s.runMu.Unlock()
				task()
			})
		}
	}
	if s.pause == nil {
		s.pause = sleep
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.suffix == nil {
		s.suffix = randomSuffix
	}
	return s
}

func randomSuffix() string {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano()%0xffffff, 16)
	}
	return hex.EncodeToString(b[:])
}

// Start runs the reader on a goroutine of its own; a second call does nothing.
func (s *ConntrackSweep) Start() {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if s.started || s.isClosed() {
		return
	}
	s.started = true
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-s.closed
		cancel()
	}()
	go func() {
		defer func() {
			if r := recover(); r != nil {
				s.log.Warn(fmt.Sprintf("system-runner stopped clearing stale UDP conntrack entries: %v", r))
			}
		}()
		s.run(ctx)
	}()
}

// Close ends the reader; no queued helper runs after it.
func (s *ConntrackSweep) Close() { s.closeOnce.Do(func() { close(s.closed) }) }

func (s *ConntrackSweep) isClosed() bool {
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

func (s *ConntrackSweep) run(ctx context.Context) {
	for !s.isClosed() {
		renewed := s.Once(ctx)
		if s.isClosed() {
			return
		}
		if !renewed && s.pause(ctx, ConntrackRestartPause) != nil {
			return
		}
	}
}

// Once is one subscription: the sweep of every running container unless the
// last stream ended by its hold, then the stream until it ends. It answers
// whether the stream ended by its hold.
func (s *ConntrackSweep) Once(ctx context.Context) bool {
	from := s.since
	if from == nil {
		s.sweepRunning(ctx)
	}
	var result docker.Result
	argv, err := EventsArgv(s.docker.Argv, from)
	if err != nil {
		result = docker.Result{ExitCode: -1, Output: err.Error()}
	} else {
		result = s.streamSafely(ctx, argv)
	}
	if result.TimedOut {
		since := s.now().Unix() - 1
		s.since = &since
		return true
	}
	s.since = nil
	if !s.isClosed() {
		s.log.Debug(fmt.Sprintf("system-runner's docker events stream for UDP publishes ended: exit %d, %s", result.ExitCode, result.Output))
	}
	return false
}

func (s *ConntrackSweep) streamSafely(ctx context.Context, argv []string) (out docker.Result) {
	defer func() {
		if r := recover(); r != nil {
			out = docker.Result{ExitCode: -1, Output: fmt.Sprint(r)}
		}
	}()
	return s.stream(ctx, argv, ConntrackHold, func(line string) { s.startedSafely(ctx, line) })
}

// EventsArgv is the stream's argv; since a Unix second, or nil for "from now".
func EventsArgv(a docker.Argv, since *int64) ([]string, error) {
	var from *string
	if since != nil {
		v := strconv.FormatInt(*since, 10)
		from = &v
	}
	return a.Events([]string{"start"}, from, EventsFormat)
}

func (s *ConntrackSweep) sweepRunning(ctx context.Context) {
	listed := s.docker.Run(ctx, []string{s.docker.Binary, "ps", "-q", "--no-trunc"})
	if !listed.OK() {
		s.log.Warn("system-runner could not list containers for UDP publishes: " + briefText(listed.Detail()))
		return
	}
	for _, line := range lines(listed.Stdout) {
		s.startedSafely(ctx, line)
	}
}

func (s *ConntrackSweep) startedSafely(ctx context.Context, line string) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Warn(fmt.Sprintf("system-runner could not check %s for UDP publishes: %v", line, r))
		}
	}()
	s.Started(ctx, line)
}

// Started is one started container: its host UDP ports (at most
// ConntrackMaxPorts), the bridge's subnet, and one helper per schedule slot
// for the ports not already queued there. It answers the ports acted on.
func (s *ConntrackSweep) Started(ctx context.Context, line string) []int {
	id := strings.TrimSpace(line)
	if !containerID.MatchString(id) {
		return nil
	}
	short := id[:12]
	if !s.admit(id) {
		s.log.Debug(fmt.Sprintf("system-runner skips %s for UDP publishes: acted on it less than %ds ago",
			short, int64(ConntrackMinInterval/time.Second)))
		return nil
	}
	argv, err := s.docker.Argv.InspectTypeContainerFormat(id, PortsFormat)
	if err != nil {
		return nil
	}
	inspected := s.docker.Run(ctx, argv)
	if !inspected.OK() {
		s.log.Debug(fmt.Sprintf("system-runner could not inspect %s for UDP publishes: %s", id, inspected.Detail()))
		return nil
	}
	all := UDPHostPorts(inspected.Stdout)
	if len(all) == 0 {
		return nil
	}
	ports := all
	if len(all) > ConntrackMaxPorts {
		ports = slices.Clone(all[:ConntrackMaxPorts])
		s.log.Warn(fmt.Sprintf("system-runner clears stale UDP conntrack entries of container %s for its lowest %d of"+
			" %d published UDP ports only (%d-%d)", short, ConntrackMaxPorts, len(all), ports[0], ports[len(ports)-1]))
	}
	subnet, ok := s.gwbridgeSubnet(ctx)
	if !ok {
		return nil
	}
	var acted []int
	for slot := range ConntrackSchedule {
		for _, p := range s.enqueue(short, ports, subnet, slot) {
			if !slices.Contains(acted, p) {
				acted = append(acted, p)
			}
		}
	}
	return acted
}

func (s *ConntrackSweep) admit(container string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if last, ok := s.lastActed[container]; ok && now.Sub(last) < ConntrackMinInterval {
		return false
	}
	if len(s.lastActed) > 256 {
		for id, at := range s.lastActed {
			if now.Sub(at) >= ConntrackMinInterval {
				delete(s.lastActed, id)
			}
		}
	}
	s.lastActed[container] = now
	return true
}

func conntrackKey(port int, subnet string, slot int) string {
	return strconv.Itoa(port) + "|" + subnet + "|" + strconv.Itoa(slot)
}

func (s *ConntrackSweep) enqueue(container string, ports []int, subnet string, slot int) []int {
	var fresh []int
	s.mu.Lock()
	for _, p := range ports {
		if !s.queued[conntrackKey(p, subnet, slot)] {
			fresh = append(fresh, p)
		}
	}
	if len(fresh) == 0 {
		s.mu.Unlock()
		return nil
	}
	if s.waiting >= ConntrackMaxQueued {
		waiting := s.waiting
		s.mu.Unlock()
		s.log.Warn(fmt.Sprintf("system-runner drops a UDP conntrack sweep of container %s (ports %s): %d sweeps already wait",
			container, intList(fresh), waiting))
		return nil
	}
	s.waiting++
	for _, p := range fresh {
		s.queued[conntrackKey(p, subnet, slot)] = true
	}
	s.mu.Unlock()
	run := slices.Clone(fresh)
	s.schedule(ConntrackSchedule[slot], func() { s.runSlot(container, run, subnet, slot) })
	return run
}

func (s *ConntrackSweep) runSlot(container string, ports []int, subnet string, slot int) {
	s.mu.Lock()
	s.waiting--
	for _, p := range ports {
		delete(s.queued, conntrackKey(p, subnet, slot))
	}
	s.mu.Unlock()
	if s.isClosed() {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			s.log.Warn(fmt.Sprintf("system-runner could not clear UDP conntrack entries from ports %s: %v", intList(ports), r))
		}
	}()
	s.clear(context.Background(), container, ports, subnet)
}

func (s *ConntrackSweep) gwbridgeSubnet(ctx context.Context) (string, bool) {
	inspected := s.docker.Run(ctx, s.docker.Argv.SwarmNetworkInspect(Gwbridge, SubnetFormat))
	if !inspected.OK() {
		s.log.Debug(fmt.Sprintf("system-runner's node has no %s: %s", Gwbridge, inspected.Detail()))
		return "", false
	}
	subnet := strings.TrimSpace(inspected.Stdout)
	if !CIDR(subnet) {
		s.log.Warn(fmt.Sprintf("system-runner read no usable subnet of %s: %q", Gwbridge, first60(subnet)))
		return "", false
	}
	return subnet, true
}

func (s *ConntrackSweep) clear(ctx context.Context, container string, ports []int, subnet string) {
	image := s.image(ctx)
	if image == "" {
		s.log.Warn(fmt.Sprintf("system-runner cannot clear UDP conntrack entries from ports %s: it knows no image of its own", intList(ports)))
		return
	}
	argv, err := ConntrackHelperArgv(s.docker.Argv, s.runnerID, image, s.suffix(), ports, subnet)
	if err != nil {
		s.log.Warn(fmt.Sprintf("system-runner could not clear UDP conntrack entries from ports %s: %s", intList(ports), err))
		return
	}
	result := s.docker.Run(ctx, argv)
	if result.TimedOut {
		// qits-4386: a helper docker did not answer for is removed in the background and blocks no next one.
		name := argv[slices.Index(argv, "--name")+1]
		go s.docker.Run(context.Background(), []string{s.docker.Binary, "rm", "-f", name})
	}
	outcome := ConntrackOutcomeOf(result, ports)
	if outcome.Deleted > 0 || len(outcome.Failed) == 0 {
		s.log.Info(fmt.Sprintf("system-runner cleared %d UDP conntrack entries from ports %s in %s (container %s)",
			outcome.Deleted, intList(outcome.Cleared), subnet, container))
	}
	if len(outcome.Failed) > 0 {
		timed := ""
		if result.TimedOut {
			timed = " (timed out)"
		}
		s.log.Warn(fmt.Sprintf("system-runner could not clear UDP conntrack entries from ports %s in %s: exit %d%s, %s",
			intList(outcome.Failed), subnet, result.ExitCode, timed, briefText(result.Detail())))
	}
}

// ConntrackOutcome is what one helper did: entries deleted, ports cleared, ports that failed.
type ConntrackOutcome struct {
	Deleted int
	Cleared []int
	Failed  []int
}

// ConntrackOutcomeOf reads the helper's qits-conntrack lines per port: a port
// counts as cleared on exit 0 with its count, or exit 1 with "0 flow entries
// have been deleted"; every port asked without such a line has failed.
func ConntrackOutcomeOf(result runner.DockerResult, ports []int) ConntrackOutcome {
	var out ConntrackOutcome
	if !result.TimedOut {
		for _, l := range strings.Split(result.Stdout, "\n") {
			m := resultLine.FindStringSubmatch(strings.TrimSpace(l))
			if m == nil {
				continue
			}
			port, _ := strconv.Atoi(m[1])
			exit, _ := strconv.Atoi(m[2])
			count := deletedRe.FindStringSubmatch(m[3])
			if !slices.Contains(ports, port) || slices.Contains(out.Cleared, port) || count == nil {
				continue
			}
			n, err := strconv.Atoi(count[1])
			if err != nil {
				continue
			}
			if exit == 0 || (exit == 1 && n == 0) {
				out.Cleared = append(out.Cleared, port)
				out.Deleted += n
			}
		}
	}
	for _, p := range ports {
		if !slices.Contains(out.Cleared, p) {
			out.Failed = append(out.Failed, p)
		}
	}
	return out
}

// ConntrackHelperArgv is docker run --rm --name <helper>-<suffix> --label
// <owner> --privileged --network host --entrypoint /bin/sh <image> -c
// <ConntrackScript> sh <subnet> <port>...; an error for no port, more than
// ConntrackMaxPorts, or a port or a subnet that is not one.
func ConntrackHelperArgv(a docker.Argv, runnerID, image, suffix string, ports []int, subnet string) ([]string, error) {
	if len(ports) == 0 || len(ports) > ConntrackMaxPorts {
		return nil, fmt.Errorf("between 1 and %d ports, not %s", ConntrackMaxPorts, intList(ports))
	}
	if !CIDR(subnet) {
		return nil, fmt.Errorf("not a subnet: %s", first60(subnet))
	}
	args := []string{"-c", ConntrackScript, "sh", subnet}
	for _, p := range ports {
		if p < 1 || p > 65535 {
			return nil, fmt.Errorf("not a port: %d", p)
		}
		args = append(args, strconv.Itoa(p))
	}
	return a.HostRun(docker.HostRunRemovedSpec(image).
		Name(identity.MustNodeName(runnerID, ConntrackPurpose) + "-" + suffix).
		Label(identity.OwnerLabel(), runnerID).
		Privileged().
		Network("host").
		Entrypoint("/bin/sh").
		Args(args...).
		Build())
}

// UDPHostPorts is the host ports of every "<port>/udp" key in PortsFormat's
// output, each once and in order; anything not exactly that shape is skipped.
func UDPHostPorts(output string) []int {
	set := map[int]bool{}
	for _, group := range strings.Split(output, ";") {
		eq := strings.Index(group, "=")
		if eq < 0 {
			continue
		}
		key := strings.TrimSpace(group[:eq])
		if !strings.HasSuffix(key, "/udp") {
			continue
		}
		if _, ok := Port(key[:len(key)-4]); !ok {
			continue
		}
		for _, h := range spaces.Split(strings.TrimSpace(group[eq+1:]), -1) {
			if p, ok := Port(h); ok {
				set[p] = true
			}
		}
	}
	out := make([]int, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Ints(out)
	return out
}

// Port is an integer 1-65535 written plainly.
func Port(text string) (int, bool) {
	if !portRe.MatchString(text) {
		return 0, false
	}
	v, _ := strconv.Atoi(text)
	return v, v <= 65535
}

// CIDR reports an IPv4 CIDR with octets 0-255 and a prefix 0-32, or an IPv6 one with a prefix 0-128.
func CIDR(text string) bool {
	if m := ipv4CIDR.FindStringSubmatch(text); m != nil {
		for _, o := range m[1:5] {
			if n, _ := strconv.Atoi(o); n > 255 {
				return false
			}
		}
		bits, _ := strconv.Atoi(m[5])
		return bits <= 32
	}
	m := ipv6CIDR.FindStringSubmatch(text)
	if m == nil {
		return false
	}
	if bits, _ := strconv.Atoi(m[1]); bits > 128 {
		return false
	}
	a, err := netip.ParseAddr(text[:strings.Index(text, "/")])
	return err == nil && a.Is6() && !a.Is4In6()
}

func intList(ports []int) string {
	parts := make([]string, len(ports))
	for i, p := range ports {
		parts[i] = strconv.Itoa(p)
	}
	return javaList(parts)
}

func first60(text string) string {
	if r := []rune(text); len(r) > 60 {
		return string(r[:60])
	}
	return text
}

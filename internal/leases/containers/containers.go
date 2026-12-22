// Package containers is what docker says about this runner's lease
// containers: one by name, or all of them by the runner's own labels. Java:
// LeaseContainers. One inspect format for every read (the convergence, the
// inventory, the session start's held list, the periodic look), so they can
// never disagree.
//
// Its own inspect, not the driver's: the driver's carries no labels; a docker
// that did not answer is an error here, so "could not read" never reads as
// "not there"; and it says --type container, so a volume of the same name is
// never answered for a container that is gone.
//
// One container cannot hold a listing up (qits-4383): an inspect not answered
// within InspectDeadline is reported as last read, never left out. The only
// shared state is the last listing's reads, behind a short mutex: no docker
// call runs under it.
package containers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// NetworksFormat is the names of the networks a container is on, each followed by a space.
const NetworksFormat = "{{range $net, $endpoint := .NetworkSettings.Networks}}{{$net}} {{end}}"

// InspectDeadline is how long one container's inspect may hold up a report or a convergence.
const InspectDeadline = 10 * time.Second

// UnansweredMax is how many inspects of one listing may go unanswered before
// the rest is not asked any more.
const UnansweredMax = 3

// Reading is what a Seen was read from (qits-4383).
type Reading int

const (
	// Now is docker's answer to this listing's inspect.
	Now Reading = iota
	// Earlier is an earlier listing's, repeated without its memory limit.
	Earlier
	// Never is docker ps alone: its lease and state.
	Never
)

// Seen is one lease container as docker reported it. Java: LeaseContainers.Seen.
type Seen struct {
	ID       string
	LeaseID  string
	Status   string
	ExitCode int
	// SlotType, SpecHash and Mounts are the labels, "" when absent.
	SlotType string
	SpecHash string
	Mounts   string
	// OOMKilled is docker's State.OOMKilled, nil when docker did not say.
	OOMKilled *bool
	// DNS is its --dns servers in order, empty when none or unreadable.
	DNS []string
	// Generation is its generation label, 0 when none.
	Generation int64
	// Networks is the networks it is on, empty when docker did not say.
	Networks []string
	// MemoryBytes is its memory limit, nil for none.
	MemoryBytes *int64
	Reading     Reading
}

// Repeated is s while docker does not answer: without the memory limit, with status.
func (s Seen) Repeated(status string) Seen {
	s.Status = status
	s.MemoryBytes = nil
	s.Reading = Earlier
	return s
}

// Answered reports whether docker answered for it in this listing.
func (s Seen) Answered() bool { return s.Reading == Now }

// Running is status running.
func (s Seen) Running() bool { return s.Status == "running" }

// Starting is neither running nor exited: created, removing and dead may never have run.
func (s Seen) Starting() bool { return !s.Running() && s.Status != "exited" }

// Goes reports whether docker removes it, or tried to.
func (s Seen) Goes() bool { return s.Status == "removing" || s.Status == "dead" }

// Stopped reports whether nothing of it runs (not so for paused and restarting).
func (s Seen) Stopped() bool { return s.Status == "created" || s.Status == "exited" || s.Goes() }

// Containers reads the lease containers of one target.
type Containers struct {
	targetID string
	docker   *runner.Docker
	format   string
	log      *slog.Logger

	mu         sync.Mutex
	known      map[string]Seen
	unanswered map[string]int64
	asked      int64
}

// New is the reads of targetID's lease containers through d.
func New(targetID string, d *runner.Docker, log *slog.Logger) *Containers {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Containers{
		targetID: targetID, docker: d, log: log,
		format: "{{.Id}}|{{.State.Status}}|{{.State.ExitCode}}|{{index .Config.Labels \"" + identity.WorkLabel() +
			"\"}}|{{index .Config.Labels \"" + names.SlotTypeLabel() +
			"\"}}|{{index .Config.Labels \"" + names.SpecHashLabel() +
			"\"}}|{{index .Config.Labels \"" + names.MountsLabel() +
			"\"}}|{{.State.OOMKilled}}|{{json .HostConfig.Dns}}|{{index .Config.Labels \"" + names.GenerationLabel() +
			"\"}}|" + NetworksFormat + "|{{.HostConfig.Memory}}",
		known:      map[string]Seen{},
		unanswered: map[string]int64{},
	}
}

// Format is the inspect's --format template.
func (c *Containers) Format() string { return c.format }

// InspectArgv is the inspect every read here makes.
func (c *Containers) InspectArgv(nameOrID string) ([]string, error) {
	return c.docker.Argv.InspectTypeContainerFormat(nameOrID, c.format)
}

// Deadline is InspectDeadline, or docker's own deadline when shorter.
func (c *Containers) Deadline() time.Duration {
	if c.docker.Deadline > 0 && c.docker.Deadline < InspectDeadline {
		return c.docker.Deadline
	}
	return InspectDeadline
}

// ErrUnreadable is an inspect docker answered with something this cannot read.
var ErrUnreadable = errors.New("docker answered an unreadable inspect")

// Inspect is the container under name; ok false when docker has none. An
// error when docker did not answer, or answered something unreadable.
func (c *Containers) Inspect(ctx context.Context, name string) (Seen, bool, error) {
	argv, err := c.InspectArgv(name)
	if err != nil {
		return Seen{}, false, err
	}
	r := c.docker.RunWithin(ctx, argv, c.Deadline())
	if !r.OK() {
		if !r.TimedOut && names.Absent(r.Detail()) {
			return Seen{}, false, nil
		}
		return Seen{}, false, fmt.Errorf("docker did not answer an inspect of %s: %s", name, r.Detail())
	}
	line := strings.TrimSpace(r.Stdout)
	if line == "" {
		return Seen{}, false, nil
	}
	s, ok := Parse(line)
	if !ok {
		return Seen{}, false, fmt.Errorf("%w of %s", ErrUnreadable, name)
	}
	return s, true, nil
}

// Exists reports whether docker has any container under name at all (a
// retired runner's, which carries none of this runner's labels).
func (c *Containers) Exists(ctx context.Context, name string) (bool, error) {
	argv, err := c.docker.Argv.InspectTypeContainerFormat(name, "{{.Id}}")
	if err != nil {
		return false, err
	}
	r := c.docker.RunWithin(ctx, argv, c.Deadline())
	if r.OK() {
		return strings.TrimSpace(r.Stdout) != "", nil
	}
	if !r.TimedOut && names.Absent(r.Detail()) {
		return false, nil
	}
	return false, fmt.Errorf("docker did not answer an inspect of %s: %s", name, r.Detail())
}

// List is every lease container of this runner, running or not, each
// inspected. One not answered within the deadline is never left out: it is
// answered as last read, or as docker ps lists it; after UnansweredMax the
// rest is answered that way without being asked, and those that did not answer
// are asked last next time. An error when docker did not answer the listing or
// refused an inspect: never read as an empty node.
func (c *Containers) List(ctx context.Context) ([]Seen, error) {
	lines, err := c.ps(ctx, identity.WorkLabel(), "{{.ID}}|{{.State}}|{{.Label \""+identity.WorkLabel()+"\"}}")
	if err != nil {
		return nil, err
	}
	listed := map[string][]string{}
	var ids []string
	for _, line := range lines {
		fields := strings.Split(line, "|")
		if _, dup := listed[fields[0]]; !dup {
			ids = append(ids, fields[0])
		}
		listed[fields[0]] = fields
	}
	c.mu.Lock()
	order := make(map[string]int64, len(c.unanswered))
	for k, v := range c.unanswered {
		order[k] = v
	}
	c.mu.Unlock()
	sort.SliceStable(ids, func(i, j int) bool { return order[ids[i]] < order[ids[j]] })
	deadline := c.Deadline()
	var seen []Seen
	silent := 0
	for _, id := range ids {
		if silent < UnansweredMax {
			argv, err := c.InspectArgv(id)
			if err != nil {
				return nil, err
			}
			r := c.docker.RunWithin(ctx, argv, deadline)
			if !r.TimedOut {
				if !r.OK() && !names.Absent(r.Detail()) {
					return nil, fmt.Errorf("docker did not answer an inspect of %s: %s", id, r.Detail())
				}
				var read Seen
				ok := false
				if r.OK() {
					read, ok = Parse(strings.TrimSpace(r.Stdout))
				}
				c.mu.Lock()
				delete(c.unanswered, id)
				if ok {
					c.known[id] = read
				} else {
					delete(c.known, id)
				}
				c.mu.Unlock()
				if ok {
					seen = append(seen, read)
				}
				continue
			}
			silent++
			c.mu.Lock()
			c.asked++
			_, before := c.unanswered[id]
			c.unanswered[id] = c.asked
			c.mu.Unlock()
			if !before {
				c.log.Warn(fmt.Sprintf("system-runner reports container %s as last known: %s", id, r.Detail()))
			}
		}
		s, err := c.notAnswered(id, listed[id])
		if err != nil {
			return nil, err
		}
		seen = append(seen, s)
	}
	c.mu.Lock()
	for id := range c.known {
		if _, ok := listed[id]; !ok {
			delete(c.known, id)
		}
	}
	for id := range c.unanswered {
		if _, ok := listed[id]; !ok {
			delete(c.unanswered, id)
		}
	}
	c.mu.Unlock()
	return seen, nil
}

func (c *Containers) notAnswered(id string, fields []string) (Seen, error) {
	running := len(fields) > 1 && value(fields[1]) == "running"
	c.mu.Lock()
	defer c.mu.Unlock()
	if before, ok := c.known[id]; ok && before.Reading != Never {
		status := before.Status
		if running {
			status = "running"
		}
		r := before.Repeated(status)
		c.known[id] = r
		return r, nil
	}
	leaseID := ""
	if len(fields) > 2 {
		leaseID = value(fields[2])
	}
	if leaseID == "" {
		return Seen{}, fmt.Errorf("docker did not say whose container %s is", id)
	}
	status := "created"
	if running {
		status = "running"
	}
	s := Seen{ID: id, LeaseID: leaseID, Status: status, ExitCode: -1, Reading: Never}
	c.known[id] = s
	return s, nil
}

// LastSeenRunning reports whether the last listing had a running container of leaseID.
func (c *Containers) LastSeenRunning(leaseID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.known {
		if s.Running() && s.LeaseID == leaseID {
			return true
		}
	}
	return false
}

// Of is the ids of leaseID's containers, as docker lists them.
func (c *Containers) Of(ctx context.Context, leaseID string) ([]string, error) {
	return c.ps(ctx, identity.WorkLabel()+"="+leaseID, "{{.ID}}")
}

// OutsideLeases is the ids of this runner's containers that belong to no lease.
func (c *Containers) OutsideLeases(ctx context.Context) (map[string]bool, error) {
	all, err := c.ps(ctx, "", "{{.ID}}")
	if err != nil {
		return nil, err
	}
	leases, err := c.ps(ctx, identity.WorkLabel(), "{{.ID}}")
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for _, id := range all {
		ids[id] = true
	}
	for _, id := range leases {
		delete(ids, id)
	}
	return ids, nil
}

// ps lists this runner's containers, running or not, with label too when not
// "" (a bare key, or key=value).
func (c *Containers) ps(ctx context.Context, label, format string) ([]string, error) {
	owner, err := docker.RequireReferenceOf("runner", c.targetID)
	if err != nil {
		return nil, err
	}
	filters := []string{docker.LabelFilter(identity.OwnerLabel(), owner)}
	if label != "" {
		filters = append(filters, "label="+label)
	}
	argv, err := c.docker.Argv.PsFiltered(true, filters, format)
	if err != nil {
		return nil, err
	}
	r := c.docker.Run(ctx, argv)
	if !r.OK() {
		return nil, fmt.Errorf("could not list the lease containers: %s", r.Detail())
	}
	var out []string
	for _, l := range strings.Split(r.Stdout, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out, nil
}

// Parse reads one inspect line:
// <id>|<status>|<exitCode>|<leaseId>|<slotType>|<specHash>|<mounts>|<oomKilled>|<dns>|<generation>|<networks>|<memory>;
// ok false when it is not a lease container. Fields missing at the end read as none.
func Parse(line string) (Seen, bool) {
	f := strings.Split(line, "|")
	if len(f) < 4 {
		return Seen{}, false
	}
	leaseID := value(f[3])
	if leaseID == "" {
		return Seen{}, false
	}
	return Seen{
		ID:          value(f[0]),
		LeaseID:     leaseID,
		Status:      strings.ToLower(value(f[1])),
		ExitCode:    exitCode(value(f[2])),
		SlotType:    nullable(f, 4),
		SpecHash:    nullable(f, 5),
		Mounts:      nullable(f, 6),
		OOMKilled:   boolOf(nullable(f, 7)),
		DNS:         DNS(nullable(f, 8)),
		Generation:  Generation(nullable(f, 9)),
		Networks:    Networks(nullable(f, 10)),
		MemoryBytes: MemoryBytes(nullable(f, 11)),
		Reading:     Now,
	}, true
}

// MemoryBytes is {{.HostConfig.Memory}}: nil for none (0), absent or not a number.
func MemoryBytes(v string) *int64 {
	if v == "" {
		return nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return nil
	}
	return &n
}

// DNS reads {{json .HostConfig.Dns}} by hand: null, [] or ["a","b"]; anything else is none.
func DNS(js string) []string {
	s := strings.TrimSpace(js)
	if !strings.HasPrefix(s, "[") || !strings.HasSuffix(s, "]") || len(s) < 2 {
		return nil
	}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	if inner == "" {
		return nil
	}
	var out []string
	for _, el := range strings.Split(inner, ",") {
		e := strings.TrimSpace(el)
		if len(e) < 2 || !strings.HasPrefix(e, `"`) || !strings.HasSuffix(e, `"`) {
			return nil
		}
		server := e[1 : len(e)-1]
		if server == "" || strings.ContainsAny(server, `"\`) {
			return nil
		}
		out = append(out, server)
	}
	return out
}

// Networks reads NetworksFormat's space-separated names.
func Networks(v string) []string {
	var out []string
	for _, n := range strings.Fields(v) {
		dup := false
		for _, o := range out {
			dup = dup || o == n
		}
		if !dup {
			out = append(out, n)
		}
	}
	return out
}

// Generation is the generation label: absent, not a number or negative is 0.
func Generation(v string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func boolOf(v string) *bool {
	switch strings.ToLower(v) {
	case "true":
		t := true
		return &t
	case "false":
		f := false
		return &f
	}
	return nil
}

func nullable(f []string, at int) string {
	if len(f) <= at {
		return ""
	}
	return value(f[at])
}

func value(field string) string {
	v := strings.TrimSpace(field)
	if v == "<no value>" {
		return ""
	}
	return v
}

func exitCode(v string) int {
	if v == "" {
		return -1
	}
	if n, err := strconv.Atoi(v); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return int(f)
	}
	return -1
}

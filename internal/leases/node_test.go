package leases

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/execs"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/pulls"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// The suite's node: the leases test docker with containers that are made,
// started, stopped, inspected and listed as docker does, so a convergence
// meets a node rather than a script. A test scripts one call's answer with
// node.answer (it wins over the model) or makes it hang with fake.Hang.

const (
	target       = "r1"
	registry     = "registry.example:5000/qits/"
	wsImage      = registry + "workspace:2026.1023.1"
	wsNext       = registry + "workspace:2026.1024.1"
	deskImage    = registry + "project-agent:2026.1023.1"
	releaseImage = registry + "build-images/ci-slot:2026.1207.1"
	leaseNet     = "qits-system-runner-leases-r1"
	h1, h2       = "sha256-hash-one", "sha256-hash-two"
	rr           = "rel-qrels-rr-1"
	l1           = "8273c743-e0bb-4d93-90d4-391aa10d9151"
	l2           = "5ca0e7e9-7dd8-4128-bbdd-58aa40d9b397"
	deskID       = "9d6f1c2a-1b2c-4d5e-8f90-0a1b2c3d4e5f"
	dotClaude    = "qits-system-runner-dot-claude-r1"
	m2           = "qits-system-runner-m2-r1"
	pnpm         = "qits-system-runner-pnpm-r1"
	nodeGit      = "qits-system-runner-node-git-r1"
	releaseWork  = "qits-system-runner-release-work-r1"
)

var slotImages = protocol.SlotImages{Workspace: str(registry + "workspace"), Desk: str(registry + "project-agent"),
	Release: str(registry + "build-images")}

type ctr struct {
	id, name, status, image string
	exitCode                int
	labels                  map[string]string
	memory                  int64
	dns, networks           []string
	oomKilled               bool
	args                    []string
}

type node struct {
	t    *testing.T
	fake *fakedocker.Fake

	mu         sync.Mutex
	containers map[string]*ctr
	images     map[string]bool
	logs       map[string]string
	answers    map[string]fakedocker.Answer
	seq        int
	format     string
	// shrink is what the look before a smaller memory limit answers (execs.Shrink).
	shrink string
}

func (n *node) shrinkLook(out string) {
	n.mu.Lock()
	n.shrink = out
	n.mu.Unlock()
}

func newNode(t *testing.T) *node {
	n := &node{t: t, fake: fakedocker.New(), containers: map[string]*ctr{}, images: map[string]bool{},
		logs: map[string]string{}, answers: map[string]fakedocker.Answer{}}
	n.fake.Func(n.answer)
	return n
}

// script makes key (fakedocker.Key, optionally "+<last argument>") answer a.
func (n *node) script(key string, code int, out, err string) {
	n.mu.Lock()
	n.answers[key] = fakedocker.Answer{Code: code, Out: out, Err: err}
	n.mu.Unlock()
}

func (n *node) unscript(key string) {
	n.mu.Lock()
	delete(n.answers, key)
	n.mu.Unlock()
}

func (n *node) image(images ...string) {
	n.mu.Lock()
	for _, i := range images {
		n.images[i] = true
	}
	n.mu.Unlock()
}

func (n *node) get(name string) *ctr {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.find(name)
}

func (n *node) find(ref string) *ctr {
	if c, ok := n.containers[ref]; ok {
		return c
	}
	for _, c := range n.containers {
		if c.id == ref || strings.HasPrefix(c.id, ref) && len(ref) >= 12 {
			return c
		}
	}
	return nil
}

// put seeds a container as another runner (or this one, earlier) left it.
func (n *node) put(c *ctr) *ctr {
	n.mu.Lock()
	defer n.mu.Unlock()
	if c.id == "" {
		n.seq++
		c.id = strings.Repeat(strconv.Itoa(n.seq%10), 12) + "0000"
	}
	if c.labels == nil {
		c.labels = map[string]string{}
	}
	n.containers[c.name] = c
	return c
}

func (n *node) answer(args []string) (fakedocker.Answer, bool) {
	plain := fakedocker.WithoutConfig(args)
	if len(plain) == 0 {
		return fakedocker.Answer{}, false
	}
	key := fakedocker.Key(args)
	n.mu.Lock()
	defer n.mu.Unlock()
	if a, ok := n.answers[key+"+"+fakedocker.Safe(plain[len(plain)-1])]; ok {
		return a, true
	}
	if a, ok := n.answers[key]; ok {
		return a, true
	}
	last := plain[len(plain)-1]
	// a container the fake's own model runs (the release work keeper's run -d, qits-5028)
	ref := last
	if key == "exec" && len(plain) > 1 {
		ref = plain[1]
	}
	if n.find(ref) == nil && n.fake.Holds(ref) {
		return fakedocker.Answer{}, false
	}
	switch key {
	case "create":
		return n.create(plain[1:]), true
	case "start":
		c := n.find(last)
		if c == nil {
			return noSuch(last), true
		}
		c.status = "running"
		return fakedocker.Answer{Out: last + "\n"}, true
	case "stop":
		c := n.find(last)
		if c == nil {
			return noSuch(last), true
		}
		if c.status == "running" {
			c.status, c.exitCode = "exited", 143
		}
		return fakedocker.Answer{Out: last + "\n"}, true
	case "rm":
		code, errs := 0, ""
		for _, a := range plain[1:] {
			if strings.HasPrefix(a, "-") {
				continue
			}
			if c := n.find(a); c != nil {
				delete(n.containers, c.name)
			} else {
				code, errs = 1, errs+"Error response from daemon: No such container: "+a+"\n"
			}
		}
		return fakedocker.Answer{Code: code, Err: errs}, true
	case "inspect":
		c := n.find(last)
		if c == nil {
			return fakedocker.Answer{Code: 1, Err: "Error: No such container: " + last + "\n"}, true
		}
		format := plain[len(plain)-2]
		switch format {
		case "{{.Id}}":
			return fakedocker.Answer{Out: c.id + "\n"}, true
		case "{{.Config.Image}}":
			return fakedocker.Answer{Out: c.image + "\n"}, true
		}
		return fakedocker.Answer{Out: c.line() + "\n"}, true
	case "ps":
		return fakedocker.Answer{Out: n.ps(plain[1:])}, true
	case "network-connect":
		c := n.find(last)
		if c == nil {
			return noSuch(last), true
		}
		c.networks = append(c.networks, plain[2])
		return fakedocker.Answer{}, true
	case "network-inspect":
		return fakedocker.Answer{Out: "bridge\n"}, true
	case "update":
		c := n.find(last)
		if c == nil {
			return noSuch(last), true
		}
		for i, a := range plain {
			if a == "--memory" {
				c.memory, _ = strconv.ParseInt(plain[i+1], 10, 64)
			}
		}
		return fakedocker.Answer{Out: last + "\n"}, true
	case "image-inspect":
		if n.images[last] {
			return fakedocker.Answer{Out: "sha256:" + strings.Repeat("a", 64) + "\n"}, true
		}
		return fakedocker.Answer{Code: 1, Err: "Error: No such image: " + last + "\n"}, true
	case "pull":
		n.images[last] = true
		return fakedocker.Answer{Out: "pulled\n"}, true
	case "logs":
		c := n.find(last)
		if c == nil {
			return noSuch(last), true
		}
		return fakedocker.Answer{Out: n.logs[c.id]}, true
	case "exec":
		// the shrink's look into a container: nothing runs, nothing holds the memory
		if n.shrink == "" {
			return fakedocker.Answer{Out: "need 1048576\ndone\n"}, true
		}
		return fakedocker.Answer{Out: n.shrink}, true
	case "volume-inspect":
		vols := n.fake.Volumes()
		if _, ok := vols[last]; !ok {
			return fakedocker.Answer{Code: 1, Err: "Error response from daemon: get " + last + ": no such volume\n"}, true
		}
		if slices.Contains(plain, "{{.CreatedAt}}") {
			return fakedocker.Answer{Out: "made-" + strconv.Itoa(n.fake.VolumeMade(last)) + "\n"}, true
		}
		if slices.Contains(plain, "{{.Mountpoint}}") {
			return fakedocker.Answer{Out: "/var/lib/docker/volumes/" + last + "/_data\n"}, true
		}
		if strings.Contains(plain[len(plain)-2], `.Options "device"`) {
			return fakedocker.Answer{Out: last + "|" + n.fake.VolumeOptions(last)["device"] + "\n"}, true
		}
		return fakedocker.Answer{Out: last + "\n"}, true
	}
	return fakedocker.Answer{}, false
}

func noSuch(name string) fakedocker.Answer {
	return fakedocker.Answer{Code: 1, Err: "Error response from daemon: No such container: " + name + "\n"}
}

func (n *node) create(args []string) fakedocker.Answer {
	c := &ctr{status: "created", labels: map[string]string{}, exitCode: 0}
	image := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		next := func() string {
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}
		switch {
		case a == "--name":
			c.name = next()
		case a == "--label":
			kv := next()
			k, v, _ := strings.Cut(kv, "=")
			c.labels[k] = v
		case a == "--memory":
			c.memory, _ = Bytes(next())
		case a == "--dns":
			c.dns = append(c.dns, next())
		case a == "--network":
			c.networks = append(c.networks, next())
		case strings.HasPrefix(a, "--") && !strings.Contains(a, "=") && takesValue(a):
			next()
		case strings.HasPrefix(a, "-"):
		default:
			if image == "" {
				image = a
				c.args = args[i+1:]
				i = len(args)
			}
		}
	}
	if _, taken := n.containers[c.name]; taken {
		return fakedocker.Answer{Code: 125, Err: "Error response from daemon: Conflict. The container name \"/" + c.name + "\" is already in use\n"}
	}
	c.image = image
	n.seq++
	c.id = strconv.Itoa(1000000+n.seq) + strings.Repeat("c", 57)
	if len(c.networks) == 0 {
		c.networks = []string{"bridge"}
	}
	n.containers[c.name] = c
	return fakedocker.Answer{Out: c.id + "\n"}
}

// takesValue is every create flag the slot policies render with a separate value.
func takesValue(flag string) bool {
	switch flag {
	case "--init", "--read-only", "--rm", "-d", "-i", "-t", "--privileged":
		return false
	}
	return true
}

func (c *ctr) line() string {
	dns, _ := json.Marshal(c.dns)
	if c.dns == nil {
		dns = []byte("null")
	}
	mem := strconv.FormatInt(c.memory, 10)
	nets := ""
	for _, n := range c.networks {
		nets += n + " "
	}
	l := c.labels
	return strings.Join([]string{c.id, c.status, strconv.Itoa(c.exitCode), l[identity.WorkLabel()], l[names.SlotTypeLabel()],
		l[names.SpecHashLabel()], l[names.MountsLabel()], strconv.FormatBool(c.oomKilled), string(dns),
		l[names.GenerationLabel()], nets, mem}, "|")
}

func (n *node) ps(args []string) string {
	var filters []string
	format := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--filter":
			filters = append(filters, args[i+1])
			i++
		case "--format":
			format = args[i+1]
			i++
		}
	}
	var out []string
	var all []*ctr
	for _, c := range n.containers {
		all = append(all, c)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].id < all[j].id })
	for _, c := range all {
		ok := true
		for _, f := range filters {
			if !strings.HasPrefix(f, "label=") {
				ok = false
				continue
			}
			k, v, hasV := strings.Cut(strings.TrimPrefix(f, "label="), "=")
			got, has := c.labels[k]
			if !has || hasV && got != v {
				ok = false
			}
		}
		if !ok {
			continue
		}
		switch {
		case strings.HasPrefix(format, "{{.ID}}|{{.State}}|"):
			out = append(out, c.id+"|"+c.status+"|"+c.labels[identity.WorkLabel()])
		case format == "{{.Names}}":
			out = append(out, c.name)
		default:
			out = append(out, c.id)
		}
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n") + "\n"
}

// --- the domain over the node -------------------------------------------------------------------

type session struct {
	mu     sync.Mutex
	held   []runner.LeaseID
	frames []protocol.Frame
}

func (s *session) Send(_ context.Context, f protocol.Frame) error {
	s.mu.Lock()
	s.frames = append(s.frames, f)
	s.mu.Unlock()
	return nil
}
func (s *session) Taken(id runner.LeaseID) {
	s.mu.Lock()
	if !slices.Contains(s.held, id) {
		s.held = append(s.held, id)
	}
	s.mu.Unlock()
}
func (s *session) Released(id runner.LeaseID) {
	s.mu.Lock()
	s.held = slices.DeleteFunc(s.held, func(h runner.LeaseID) bool { return h == id })
	s.mu.Unlock()
}
func (s *session) Held() []runner.LeaseID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.held)
}
func (s *session) Quarantined() bool                      { return false }
func (s *session) Connected() bool                        { return true }
func (s *session) Bearer(context.Context) (string, error) { return "", nil }

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type logs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.buf.Write(p) }
func (l *logs) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.buf.String() }

type fixture struct {
	t       *testing.T
	node    *node
	fake    *fakedocker.Fake
	clock   *clock
	session *session
	logs    *logs
	d       *Domain
	kicks   chan []runner.LeaseID
	images  protocol.SlotImages
	estate  protocol.Estate
}

type option func(*runner.Env, *Deps, *Seams)

func withDeps(fn func(*Deps)) option { return func(_ *runner.Env, d *Deps, _ *Seams) { fn(d) } }

func withEnv(fn func(*runner.Env)) option { return func(e *runner.Env, _ *Deps, _ *Seams) { fn(e) } }

func withSeams(fn func(*Seams)) option { return func(_ *runner.Env, _ *Deps, s *Seams) { fn(s) } }

func newFixture(t *testing.T, opts ...option) *fixture {
	t.Helper()
	n := newNode(t)
	fx := &fixture{t: t, node: n, fake: n.fake, clock: &clock{now: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)},
		session: &session{}, logs: &logs{}, kicks: make(chan []runner.LeaseID, 100)}
	env := runner.Env{
		Settings: settings.Settings{RunnerID: target, StateDir: t.TempDir(), DockerTimeout: 10 * time.Second},
		Docker:   n.fake.Docker(10 * time.Second),
		Log:      slog.New(slog.NewTextHandler(fx.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Session:  fx.session,
		Now:      fx.clock.Now,
		Kick: func(ids ...runner.LeaseID) {
			select {
			case fx.kicks <- ids:
			default:
			}
		},
		Report: func(bool) {},
	}
	env.Docker.PullDeadline = 20 * time.Second
	deps := Deps{OwnImage: func(context.Context) string { return "registry.example/qits-system-runner:1" }}
	seams := Seams{Room: pulls.NewRoom(nil, nil, settings.Reserve{}, nil), Pulls: pulls.Config{NoPause: true},
		NoTicker: true,
		Execs:    func(d *execs.Deps) { d.WatchRun = nil }}
	for _, o := range opts {
		o(&env, &deps, &seams)
	}
	d, err := NewWith(env, deps, seams)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	fx.d = d
	fx.images = slotImages
	return fx
}

func (fx *fixture) converge(entry protocol.LeaseEntry) Outcome {
	fx.t.Helper()
	return fx.d.Converge(context.Background(), entry, fx.images)
}

// apply is the dispatcher's estate: the node part, then every lease.
func (fx *fixture) apply(e protocol.Estate) map[string]Outcome {
	fx.t.Helper()
	fx.estate = e
	ctx := context.Background()
	if err := fx.d.Estate(ctx, e); err != nil {
		fx.t.Fatal(err)
	}
	if err := fx.d.HoldWorkVolumes(ctx, e); err != nil {
		fx.t.Fatal(err)
	}
	out := map[string]Outcome{}
	for _, entry := range e.Leases {
		out[entry.LeaseID] = fx.converge(entry)
	}
	return out
}

func (fx *fixture) look() map[string]protocol.LeaseReport {
	fx.t.Helper()
	l, err := fx.d.Look(context.Background())
	if err != nil {
		fx.t.Fatal(err)
	}
	out := map[string]protocol.LeaseReport{}
	for _, r := range l.Leases {
		out[r.LeaseID] = r
	}
	return out
}

func str(s string) *string { return &s }

func env() map[string]string { return map[string]string{"TZ": "UTC", "QITS_TOKEN": "qits_tok_LEASE"} }

func spec(image string) *protocol.LeaseSpec {
	pids, adj := int64(512), 800
	return &protocol.LeaseSpec{Image: image, Env: env(), User: str("1000"),
		Limits: protocol.Limits{Memory: str("4g"), MemorySwap: str("4g"), PidsLimit: &pids, CPUs: str("2"), OOMScoreAdj: &adj}}
}

func workspace(id, hash string) protocol.LeaseEntry {
	return protocol.LeaseEntry{LeaseID: id, SlotType: protocol.SlotWorkspace, Desired: protocol.DesiredRunning,
		Spec: spec(wsImage), SpecHash: str(hash), WorkVolume: str("ws-42")}
}

func desk(id, hash string) protocol.LeaseEntry {
	return protocol.LeaseEntry{LeaseID: id, SlotType: protocol.SlotDesk, Desired: protocol.DesiredRunning,
		Spec: spec(deskImage), SpecHash: str(hash), WorkVolume: str("desk-" + deskID)}
}

func release(id, hash string) protocol.LeaseEntry {
	e := env()
	e["QITS_RELEASE_STEP"] = "./mvnw -B verify"
	return protocol.LeaseEntry{LeaseID: id, SlotType: protocol.SlotRelease, Desired: protocol.DesiredRunning,
		Spec:     &protocol.LeaseSpec{Image: releaseImage, Env: e, User: str("1001"), Limits: protocol.Limits{Memory: str("4000m")}},
		SpecHash: str(hash), WorkVolume: str(rr)}
}

func ended(id string) protocol.LeaseEntry {
	return protocol.LeaseEntry{LeaseID: id, SlotType: protocol.SlotWorkspace, Desired: protocol.DesiredEnded}
}

func lease(id string) string { return "qits-system-runner-lease-" + id + "-r1" }

func work(key string) string { return "qits-system-runner-work-" + key + "-r1" }

// mounts is an agent type's mounts label over workVolume.
func mounts(workVolume string) string {
	return volumes.New(target, settings.ExternalVolumes{}).AgentMountsHash(workVolume)
}

func releaseMounts(workVolume string) string {
	return volumes.New(target, settings.ExternalVolumes{}).MountsHash(
		volumes.Shape{Type: protocol.SlotRelease, WorkVolume: true}, workVolume, nil)
}

// seen puts a lease container on the node as an earlier runner left it.
func (n *node) seen(leaseID, status string, exitCode int, slotType, specHash, mounts string) *ctr {
	return n.put(&ctr{name: lease(leaseID), id: "c-" + leaseID, status: status, exitCode: exitCode, image: wsImage,
		labels: map[string]string{identity.OwnerLabel(): target, identity.WorkLabel(): leaseID,
			names.SlotTypeLabel(): slotType, names.SpecHashLabel(): specHash, names.MountsLabel(): mounts},
		networks: []string{leaseNet}})
}

// runsOf is every create of name.
func (fx *fixture) runsOf(name string) [][]string {
	var out [][]string
	for _, c := range fx.fake.Calls() {
		c = fakedocker.WithoutConfig(c)
		if len(c) > 0 && (c[0] == "create" || c[0] == "run") && slices.Contains(c, name) {
			out = append(out, c)
		}
	}
	return out
}

func (fx *fixture) has(call ...string) bool {
	for _, c := range fx.fake.Calls() {
		if slices.Equal(fakedocker.WithoutConfig(c), call) {
			return true
		}
	}
	return false
}

func eq(t *testing.T, want, got any) {
	t.Helper()
	w, _ := json.Marshal(want)
	g, _ := json.Marshal(got)
	if !bytes.Equal(w, g) {
		t.Fatalf("\nwant %s\n got %s", w, g)
	}
}

func detail(o Outcome) string { return deref(o.Detail) }

// awaitPulled waits until image is on the node and its pull settled.
func (fx *fixture) awaitPulled(image string) {
	fx.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		fx.node.mu.Lock()
		there := fx.node.images[image]
		fx.node.mu.Unlock()
		if _, pulling := fx.d.pulls.PullingSince(image); there && !pulling {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	fx.t.Fatalf("%s was never pulled: %v", image, fx.fake.Joined())
}

func await(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

const noDocker = "Cannot connect to the Docker daemon at unix:///var/run/docker.sock."

func withDeadline(d time.Duration) option {
	return func(e *runner.Env, _ *Deps, _ *Seams) { e.Docker.Deadline = d }
}

// plane is the suite's build plane: up, its image on the node.
type plane struct {
	mu        sync.Mutex
	up        string
	present   bool
	connected []string
}

func (p *plane) LeaseNetwork() (string, string) {
	return "qits-system-runner-build-r1", "tcp://buildkitd:1234"
}
func (p *plane) BuilderImage() string                     { return "moby/buildkit:v0.1" }
func (p *plane) BuilderImagePresent(context.Context) bool { return p.present }
func (p *plane) PullBuilderImage(context.Context) string  { return "" }
func (p *plane) EnsureBuilder(context.Context) string     { return p.up }
func (p *plane) RegistryToml() string                     { return "" }
func (p *plane) ConnectBuilder(_ context.Context, c string) string {
	p.mu.Lock()
	p.connected = append(p.connected, c)
	p.mu.Unlock()
	return ""
}

func withPlane(p *plane) option { return withDeps(func(d *Deps) { d.BuildPlane = p }) }

func imageBuild(id, hash string) protocol.LeaseEntry {
	e := env()
	e[protocol.EnvImageBuildGitURL] = "https://githost.example/git/p/qits-x-service"
	e[protocol.EnvImageBuildGitSHA] = "0123456789abcdef0123456789abcdef01234567"
	e[protocol.EnvImageBuildGitToken] = "tok"
	s := spec(releaseImage)
	s.Env, s.User = e, str("1001")
	return protocol.LeaseEntry{LeaseID: id, SlotType: protocol.SlotImageBuild, Desired: protocol.DesiredRunning,
		Spec: s, SpecHash: str(hash), Repository: &protocol.LeaseRepository{ProjectID: "p", Name: "qits-x-service"},
		ImageBuild: &protocol.ImageBuild{Context: str("."), DockerfileDir: str("docker"), Dockerfile: str("Dockerfile"),
			Image: str("registry.example:5000/qits/x:1"), Push: true}}
}

func noVolumeMounts() string {
	return volumes.New(target, settings.ExternalVolumes{}).MountsHash(volumes.Shape{Type: protocol.SlotImageBuild}, "", nil)
}

func pipeline(id, hash, memory string) protocol.LeaseEntry {
	return protocol.LeaseEntry{LeaseID: id, SlotType: protocol.SlotRelease, Desired: protocol.DesiredRunning,
		Spec:     &protocol.LeaseSpec{Image: releaseImage, Env: env(), User: str("1001"), Limits: protocol.Limits{Memory: str("1g")}},
		SpecHash: str(hash), WorkVolume: str(rr), Memory: str(memory)}
}

// noPreparerRan is the suite's default node: no release work volume.
func (fx *fixture) touched(verb, name string) bool {
	for _, c := range fx.fake.CallsOf(verb) {
		if slices.Contains(c, name) {
			return true
		}
	}
	return false
}

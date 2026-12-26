package edge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

var newAgent = []byte("a new agent")

// agentNode is a node and the control service in one, on a clock that only a pause moves.
type agentNode struct {
	at       time.Time
	on       InstalledAgent
	unread   bool
	result   runner.DockerResult // of an installation
	restored runner.DockerResult
	did      []string
	asked    []AgentAsk
	answer   func(n *agentNode, ask AgentAsk) (AgentAnswer, error)
	program  []byte
	loads    int
	dir      string
	paused   func(n *agentNode)
	agent    *NodesAgent
	log      *logBuffer
	turn     *hostTurn
}

func (n *agentNode) ReadAgent(context.Context) (InstalledAgent, bool) { return n.on, !n.unread }
func (n *agentNode) InstallAgent(_ context.Context, sha, installed string) runner.DockerResult {
	n.did = append(n.did, "install")
	if installed != n.on.SHA256 {
		return failed(agentMoved, "moved")
	}
	if n.result.OK() || n.result.ExitCode == agentDockerDown {
		n.on = InstalledAgent{SHA256: sha, Build: buildB}
	}
	return n.result
}
func (n *agentNode) RestoreAgent(context.Context, string) runner.DockerResult {
	n.did = append(n.did, "restore")
	if n.restored.OK() {
		n.on = InstalledAgent{SHA256: buildA, Build: buildA}
	}
	return n.restored
}
func (n *agentNode) Ask(_ context.Context, target string, ask AgentAsk) (AgentAnswer, error) {
	if target != "the-target" {
		return AgentAnswer{}, errors.New("another target")
	}
	n.asked = append(n.asked, ask)
	return n.answer(n, ask)
}
func (n *agentNode) Program(context.Context, string) ([]byte, error) {
	n.loads++
	if n.program == nil {
		return nil, errors.New("no download")
	}
	return n.program, nil
}

var offered = time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)

// offers is the control service's usual answer: the new build for whoever has another one.
func offers(confirmed bool) func(*agentNode, AgentAsk) (AgentAnswer, error) {
	return func(_ *agentNode, ask AgentAsk) (AgentAnswer, error) {
		if ask.Installed == buildB {
			return AgentAnswer{State: "current", Confirmed: confirmed}, nil
		}
		at := offered
		return AgentAnswer{State: "install", Version: "2", Build: buildB, SHA256: Sha256(newAgent), OfferedAt: &at, ExpectReport: true}, nil
	}
}

func newAgentNode(t *testing.T) *agentNode {
	n := &agentNode{at: offered, on: InstalledAgent{SHA256: buildA, Build: buildA}, program: newAgent, answer: offers(true), dir: t.TempDir(), turn: &hostTurn{}}
	n.restart()
	return n
}

// restart is a new runner on the same node.
func (n *agentNode) restart() {
	log, buf := newLog()
	n.log = buf
	n.agent = NewNodesAgent("the-target", "linux-amd64", n.dir, n, n, func(context.Context) bool { return true }, n.turn,
		func() time.Time { return n.at }, func(ctx context.Context, d time.Duration) error {
			n.at = n.at.Add(d)
			if n.paused != nil {
				n.paused(n)
			}
			return ctx.Err()
		}, log)
}

func (n *agentNode) round() {
	n.agent.RoundSafely(n.agent.ctx)
	n.at = n.at.Add(AgentEvery)
}

func TestAChangedAgentIsInstalled(t *testing.T) {
	n := newAgentNode(t)
	n.round()
	eq(t, []string{"install"}, n.did)
	eq(t, AgentAsk{Platform: "linux-amd64", Installed: buildA, PlatformHost: true}, n.asked[0])
	eq(t, buildB, n.asked[len(n.asked)-1].Installed)
	check(t, !exists(filepath.Join(n.dir, StagedAgent)), "the staged program is removed")
	n.round()
	n.round()
	eq(t, []string{"install"}, n.did, "a release without a change restarts nothing")
	eq(t, 1, n.loads)
}

func TestTheAgentIsLeftAlone(t *testing.T) {
	for _, why := range []string{"absent", "stopped"} {
		n := newAgentNode(t)
		n.on = InstalledAgent{Why: why}
		n.round()
		n.round()
		eq(t, 0, len(n.asked)+len(n.did)+n.loads, why)
		n.on = InstalledAgent{SHA256: buildA, Build: buildA} // a person joins it, or starts it again
		n.at = n.at.Add(AgentReadEvery)
		n.round()
		eq(t, []string{"install"}, n.did, why)
	}
	for name, answer := range map[string]func(*agentNode, AgentAsk) (AgentAnswer, error){
		"no node there": func(*agentNode, AgentAsk) (AgentAnswer, error) { return AgentAnswer{}, errNotANode },
		"not reachable": func(*agentNode, AgentAsk) (AgentAnswer, error) { return AgentAnswer{}, errors.New("no route") },
		"not its turn":  func(*agentNode, AgentAsk) (AgentAnswer, error) { return AgentAnswer{State: "wait", Reason: "nas"}, nil },
		"a new word":    func(*agentNode, AgentAsk) (AgentAnswer, error) { return AgentAnswer{State: "dance"}, nil },
	} {
		n := newAgentNode(t)
		n.answer = answer
		n.round()
		eq(t, 0, len(n.did)+n.loads, name)
	}
	n := newAgentNode(t)
	n.unread = true
	n.round()
	eq(t, 0, len(n.asked))
}

func TestAnAgentThatDoesNotStayUpIsNotTriedAgain(t *testing.T) {
	n := newAgentNode(t)
	n.result = failed(RolledBack, "rolled back")
	n.round()
	eq(t, []string{"install"}, n.did)
	last := n.asked[len(n.asked)-1]
	check(t, last.Failed != nil && last.Failed.OfferedAt.Equal(offered) && strings.Contains(last.Failed.Reason, "did not stay up"), "it is told at once")
	n.restart()
	n.round()
	n.round()
	eq(t, []string{"install"}, n.did, "nor by the next runner")

	// An admin says to try again: a new offer.
	offered = offered.Add(time.Hour)
	defer func() { offered = offered.Add(-time.Hour) }()
	n.result = ok("updated")
	n.round()
	eq(t, []string{"install", "install"}, n.did)
	n.round()
	check(t, n.asked[len(n.asked)-1].Failed == nil, "the failure is over")
}

// The new agent is up, but its service for containers is not: installed all the same, and watched as such.
func TestAnAgentWhoseServiceForContainersDoesNotStayUpIsInstalled(t *testing.T) {
	const said = "updated; the service for containers did not stay up and was taken off"
	n := newAgentNode(t)
	n.result = runner.DockerResult{ExitCode: agentDockerDown, Stdout: said + "\n", Stderr: "Job failed\n"}
	n.round()
	eq(t, []string{"install"}, n.did)
	eq(t, buildB, n.asked[len(n.asked)-1].Installed)
	check(t, n.asked[len(n.asked)-1].Failed == nil, "not reported as failed")
	eq(t, agentState{}, n.agent.load())
	check(t, strings.Contains(n.log.String(), "level=WARN msg=\"system-runner updated nodes-agent to 2, but its service for containers did not stay up: "+said+"\""), n.log.String())
	check(t, strings.Contains(n.log.String(), "it reaches the control service"), "confirmed like any other")
	check(t, !strings.Contains(n.log.String(), "could not update"), n.log.String())
	n.round()
	eq(t, []string{"install"}, n.did)

	// One that does not reach the control service is put back as any other.
	n = newAgentNode(t)
	n.answer = offers(false)
	n.result = runner.DockerResult{ExitCode: agentDockerDown, Stdout: said}
	n.round()
	eq(t, []string{"install", "restore"}, n.did)

	// One that is silent by nature is not watched; the next node need not wait.
	n = newAgentNode(t)
	n.answer = func(n *agentNode, ask AgentAsk) (AgentAnswer, error) {
		a, err := offers(false)(n, ask)
		a.ExpectReport = false
		return a, err
	}
	n.result = runner.DockerResult{ExitCode: agentDockerDown, Stdout: said}
	n.round()
	eq(t, []string{"install"}, n.did)
	eq(t, buildB, n.asked[len(n.asked)-1].Installed)
	eq(t, agentState{}, n.agent.load())
}

func TestAnAgentThatDoesNotReachTheServiceIsPutBack(t *testing.T) {
	n := newAgentNode(t)
	n.answer = offers(false)
	n.round()
	eq(t, []string{"install", "restore"}, n.did)
	eq(t, buildA, n.on.Build)
	check(t, n.asked[len(n.asked)-1].Failed != nil)
	n.round()
	eq(t, []string{"install", "restore"}, n.did)
}

func TestAnOldAgentThatIsNotBackIsReportedAsSuch(t *testing.T) {
	const said = "the new agent did not stay up, and the old program could not be put back: the new one is still installed"
	last := func(n *agentNode) string {
		f := n.asked[len(n.asked)-1].Failed
		if f == nil {
			t.Fatal("the control service was not told")
		}
		return f.Reason
	}
	n := newAgentNode(t)
	n.result = runner.DockerResult{ExitCode: NotPutBack, Stdout: "a word before\n" + said + "\n", Stderr: "mv: no\n"}
	n.round()
	eq(t, said, last(n))

	n = newAgentNode(t)
	n.answer = offers(false)
	n.restored = runner.DockerResult{ExitCode: NotPutBack, Stdout: said, Stderr: "mv: no\n"}
	n.round()
	eq(t, "it did not reach the control service: "+said, last(n))
	check(t, !strings.Contains(last(n), "was put back"))

	n = newAgentNode(t)
	n.result = failed(NotPutBack, "")
	n.round()
	eq(t, "the old program could not be put back", last(n))
}

func TestAnOutagePutsNothingBack(t *testing.T) {
	n := newAgentNode(t)
	down := false
	n.answer = func(n *agentNode, ask AgentAsk) (AgentAnswer, error) {
		if down {
			return AgentAnswer{}, errors.New("no route")
		}
		return offers(false)(n, ask)
	}
	n.paused = func(n *agentNode) { down = true }
	n.round()
	for range 5 {
		n.round()
	}
	eq(t, []string{"install"}, n.did)

	// Reached only now and then: never two minutes without a break.
	i := 0
	n.paused = func(*agentNode) { i++; down = i%6 == 0 }
	down = false
	n.round()
	eq(t, []string{"install"}, n.did)

	// The runner is replaced meanwhile. The service is back, and has heard of the agent.
	n.restart()
	n.paused, n.answer = nil, offers(true)
	n.round()
	eq(t, []string{"install"}, n.did)
	eq(t, agentState{}, n.agent.load())
}

func TestTheNextRunnerGoesOnWithTheWatch(t *testing.T) {
	n := newAgentNode(t)
	n.answer = offers(false)
	n.paused = func(n *agentNode) { n.agent.Close() }
	n.round()
	eq(t, []string{"install"}, n.did)
	n.paused = nil
	n.restart()
	n.round()
	eq(t, []string{"install", "restore"}, n.did)
}

func TestAnAgentThatWasSilentBeforeIsNotJudgedByItsSilence(t *testing.T) {
	n := newAgentNode(t)
	n.answer = func(n *agentNode, ask AgentAsk) (AgentAnswer, error) {
		a, err := offers(false)(n, ask)
		a.ExpectReport = false
		return a, err
	}
	n.round()
	n.round()
	eq(t, []string{"install"}, n.did)
}

func TestWhatCannotBeInstalled(t *testing.T) {
	n := newAgentNode(t)
	n.program = []byte("another program")
	n.round()
	n.program = nil
	n.round()
	eq(t, 0, len(n.did), "no other program than the offered one")
	eq(t, agentState{}, n.agent.load())

	// Nothing changed on the host: again, but not for ever.
	n = newAgentNode(t)
	n.result = failed(agentNotStaged, "no space left")
	for range 6 {
		n.round()
	}
	eq(t, []string{"install", "install", "install"}, n.did)
	check(t, strings.Contains(n.agent.load().Failed.Reason, "no space left"))

	// An installation without a known end.
	n = newAgentNode(t)
	n.result = timedOut()
	for range 6 {
		n.round()
	}
	eq(t, []string{"install", "install", "install"}, n.did)
	check(t, n.agent.load().Failed != nil)

	n = newAgentNode(t)
	n.result = failed(agentNoProgram, "")
	n.round()
	n.round()
	eq(t, []string{"install"}, n.did)

	// Replaced by a person since it was read.
	n = newAgentNode(t)
	n.result = failed(agentMoved, "moved")
	n.round()
	check(t, n.agent.load().Failed == nil)
}

func TestTheTunnelAndTheAgentTakeTurns(t *testing.T) {
	n := newAgentNode(t)
	tunnel := tunnelTurn{nodeHost: &turnHost{during: func() { n.agent.RoundSafely(bg) }}, turn: n.turn, now: func() time.Time { return n.at }}
	for name, change := range map[string]func(){
		"Install": func() { tunnel.Install(bg, "") }, "InstallTunnel": func() { tunnel.InstallTunnel(bg, "") }, "RestoreTunnel": func() { tunnel.RestoreTunnel(bg) },
	} {
		change()
		n.agent.RoundSafely(bg)
		eq(t, 0, len(n.asked), "not while the tunnel changes, nor right after: "+name)
	}
	n.at = n.at.Add(AgentEvery)

	// The tunnel's change waits for the agent's round, and Close ends the wait of that.
	n.answer = offers(false)
	changed := make(chan struct{})
	n.paused = func(n *agentNode) {
		n.paused = nil
		go func() {
			(tunnelTurn{nodeHost: &turnHost{}, turn: n.turn, now: func() time.Time { return offered }}).Install(bg, "")
			close(changed)
		}()
		select {
		case <-changed:
			t.Error("the tunnel changed during the agent's round")
		case <-time.After(50 * time.Millisecond):
		}
		n.agent.Close()
	}
	n.agent.RoundSafely(n.agent.ctx)
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("the tunnel waits on")
	}
}

type turnHost struct {
	nodeHost
	during func()
}

func (h *turnHost) do() runner.DockerResult {
	if h.during != nil {
		h.during()
	}
	return ok("")
}
func (h *turnHost) Install(context.Context, string) runner.DockerResult       { return h.do() }
func (h *turnHost) InstallTunnel(context.Context, string) runner.DockerResult { return h.do() }
func (h *turnHost) RestoreTunnel(context.Context) runner.DockerResult         { return h.do() }

func TestTheURLOfTheControlService(t *testing.T) {
	for in, want := range map[string]string{
		"https://system.qits.example.eu":      "https://nodes.example.eu",
		"https://system.qits.example.eu:8443": "https://nodes.example.eu:8443",
		"http://system.qits.example.eu":       "", "https://qits.example.eu": "", "https://other.qits.example.eu": "", "": "",
	} {
		eq(t, want, NodesURL(in), in)
	}
}

func TestTheControlServiceIsAsked(t *testing.T) {
	var status int
	var body string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/nodes/api/nodes/t1/agent-update":
			raw, _ := io.ReadAll(r.Body)
			var ask map[string]any
			_ = json.Unmarshal(raw, &ask)
			_, failed := ask["failed"]
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer b" || r.Header.Get("Content-Type") != "application/json" || !failed {
				t.Errorf("%s %s", r.Method, raw)
			}
			if status == http.StatusFound {
				w.Header().Set("Location", "/elsewhere")
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		case "/join/nodes-agent/linux-amd64":
			if r.Header.Get("Authorization") != "" {
				t.Error("the bearer went with the download")
			}
			_, _ = w.Write(newAgent)
		default:
			t.Error("asked for " + r.URL.Path)
		}
	}))
	defer srv.Close()
	s := NewHTTPAgentService(srv.URL, func(context.Context) (string, error) { return "b", nil })
	s.client.Transport = srv.Client().Transport
	for _, c := range []struct {
		status int
		body   string
		err    string
	}{
		{200, `{"state":"wait","version":null,"build":null,"sha256":null,"offeredAt":null,"expectReport":false,"confirmed":false,"reason":"x"}`, ""},
		{200, `{"state":"install","version":"1","build":null,"sha256":null,"offeredAt":null}`, "names no program"},
		{200, `hello`, "not the JSON"}, {404, `{"code":"unknown-node"}`, errNotANode.Error()}, {404, `no page`, "404"},
		{503, `{"code":"unavailable"}`, "503"}, {302, ``, "302"}, {200, strings.Repeat(" ", 65<<10), "more than"},
	} {
		status, body = c.status, c.body
		_, err := s.Ask(bg, "t1", AgentAsk{})
		check(t, (err == nil) == (c.err == "") && (err == nil || strings.Contains(err.Error(), c.err)), c, err)
	}
	got, err := s.Program(bg, "linux-amd64")
	check(t, err == nil && string(got) == string(newAgent))

	s.Base = strings.Replace(srv.URL, "https", "http", 1)
	_, err = s.Ask(bg, "t1", AgentAsk{})
	check(t, err != nil && strings.Contains(err.Error(), "non-https"))
}

func TestAnUnreadableStateIsNone(t *testing.T) {
	n := newAgentNode(t)
	if err := os.MkdirAll(filepath.Dir(n.agent.stateFile()), 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, n.agent.stateFile(), "{")
	n.round()
	eq(t, []string{"install"}, n.did)
	eq(t, strings.Repeat("x", 200), clip("\x1b"+strings.Repeat("x", 300)))
}

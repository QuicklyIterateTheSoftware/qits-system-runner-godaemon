package edge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/statefile"
)

// The node's nodes-agent follows the released one (qits-5018), as qits-node-tunnel does, with these differences:
//
//   - The control service of the nodes says when: it lets one node update after the other, the platform host last, and
//     stops at the first failure. Its contract is docs/contract.md, section 12, of nodes-control-goservice.
//   - What counts is the program's build, which a release that does not change the agent leaves as it was.
//   - The systemd unit is swapped with the program, and so is the unit of its service for containers, nodes-agent-docker,
//     which is installed where it is missing. When that service does not stay up, the new agent stays and the update counts.
//   - An agent that stays up but does not reach the control service is put back too, if the one before it did, and only
//     while this runner reaches the service itself all the time: an outage of the service puts nothing back.
//
// A machine without the agent is left alone, and so is an agent that somebody stopped. Never in the same round as a change of
// qits-node-tunnel: see hostTurn.

const (
	// AgentFirst is the first round's delay after Start.
	AgentFirst = 3 * time.Minute
	// AgentEvery is the delay between two rounds.
	AgentEvery = 5 * time.Minute
	// AgentReadEvery is how long what was read of the host counts.
	AgentReadEvery = 30 * time.Minute
	// AgentReports is how long a new agent has to report, while the runner reaches the control service.
	AgentReports = 2 * time.Minute
	// AgentWatch bounds the wait for it in one round; the next round goes on with it.
	AgentWatch = 5 * time.Minute
	// AgentAskEvery is how often the runner asks meanwhile.
	AgentAskEvery = 10 * time.Second
	// agentTries is how often an offer is tried that changes nothing, or that ends without a known result.
	agentTries = 3
)

// agentState is what outlives the runner.
type agentState struct {
	// Failed is the offer that is not tried again.
	Failed *AgentFailure `json:"failed,omitempty"`
	// Installing is the offer that is not settled yet.
	Installing *agentOffer `json:"installing,omitempty"`
}

type agentOffer struct {
	OfferedAt    time.Time `json:"offeredAt"`
	Version      string    `json:"version"`
	Build        string    `json:"build"`
	SHA256       string    `json:"sha256"`
	ExpectReport bool      `json:"expectReport"`
	Tries        int       `json:"tries"`
}

// NodesAgent keeps the node's nodes-agent current.
type NodesAgent struct {
	target   string
	platform string // linux-amd64
	stateDir string
	host     AgentHost
	service  AgentService // nil when no URL derives
	// platformHost says whether this is the platform's own machine.
	platformHost func(ctx context.Context) bool
	turn         *hostTurn
	now          func() time.Time
	pause        Pause
	log          *slog.Logger

	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc
	begun  bool

	// Only the round touches these.
	installed InstalledAgent
	readAt    time.Time
	said      string
}

// NewNodesAgent follows the agent of the target on this node.
func NewNodesAgent(target, platform, stateDir string, host AgentHost, service AgentService, platformHost func(context.Context) bool,
	turn *hostTurn, now func() time.Time, pause Pause, log *slog.Logger) *NodesAgent {
	if pause == nil {
		pause = sleep
	}
	a := &NodesAgent{target: target, platform: platform, stateDir: stateDir, host: host, service: service, platformHost: platformHost,
		turn: turn, now: now, pause: pause, log: log}
	a.ctx, a.cancel = context.WithCancel(context.Background())
	return a
}

// Start begins the schedule; once per process.
func (a *NodesAgent) Start() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.begun || a.ctx.Err() != nil {
		return
	}
	a.begun = true
	if a.service == nil {
		a.log.Info("system-runner does not follow nodes-agent: no URL of the nodes' control service derives from its server URL")
		return
	}
	go func() {
		for wait := AgentFirst; a.pause(a.ctx, wait) == nil; wait = AgentEvery {
			a.RoundSafely(a.ctx)
		}
	}()
}

// Close ends the schedule. An installation under way finishes; a wait for the new agent ends, and goes on after the next start.
func (a *NodesAgent) Close() { a.cancel() }

// RoundSafely is Round, a panic logged as a failure.
func (a *NodesAgent) RoundSafely(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			a.say(slog.LevelWarn, fmt.Sprintf("system-runner could not follow nodes-agent: %v", r))
		}
	}()
	if !a.turn.agentBegins(a.now()) {
		return // qits-node-tunnel changes now, or has just changed
	}
	defer a.turn.agentEnds()
	a.Round(ctx)
}

// say logs a message when it is another one than the last.
func (a *NodesAgent) say(level slog.Level, message string) {
	if message != a.said {
		a.said = message
		a.log.Log(context.Background(), level, message)
	}
}

// Round is one question to the control service, and what it says to do.
func (a *NodesAgent) Round(ctx context.Context) {
	state := a.load()
	if a.readAt.IsZero() || a.now().Sub(a.readAt) >= AgentReadEvery || state.Installing != nil {
		installed, ok := a.host.ReadAgent(ctx)
		if !ok {
			a.say(slog.LevelWarn, "system-runner could not read the node's nodes-agent")
			return
		}
		a.installed, a.readAt = installed, a.now()
	}
	if a.installed.Why != "" {
		a.say(slog.LevelInfo, "system-runner leaves nodes-agent alone on this node: it is "+a.installed.Why)
		return
	}
	answer, err := a.ask(ctx, state)
	switch {
	case errors.Is(err, errNotANode):
		a.say(slog.LevelInfo, "system-runner leaves nodes-agent alone: the control service has no node for this target")
		return
	case err != nil:
		a.say(slog.LevelWarn, "system-runner could not ask the nodes' control service about nodes-agent: "+err.Error())
		return
	}
	switch answer.State {
	case "current":
		if state.Installing != nil && state.Installing.Build == a.installed.Build && state.Installing.ExpectReport && !answer.Confirmed {
			a.watch(ctx, state)
			return
		}
		if state != (agentState{}) {
			a.save(agentState{})
		}
		a.say(slog.LevelDebug, "system-runner's nodes-agent "+briefDigest(a.installed.Build)+" is current")
	case "wait":
		a.say(slog.LevelInfo, "system-runner waits with the update of nodes-agent: "+clip(answer.Reason))
	case "install":
		if state.Failed != nil && state.Failed.OfferedAt.Equal(*answer.OfferedAt) {
			a.say(slog.LevelWarn, "system-runner does not try nodes-agent "+clip(answer.Version)+" again until it is told to: "+state.Failed.Reason)
			return
		}
		a.install(ctx, state, answer)
	default:
		a.say(slog.LevelWarn, "system-runner does not know what the nodes' control service wants of nodes-agent")
	}
}

func (a *NodesAgent) ask(ctx context.Context, state agentState) (AgentAnswer, error) {
	return a.service.Ask(ctx, a.target, AgentAsk{Platform: a.platform, Installed: a.installed.Build, PlatformHost: a.platformHost(ctx), Failed: state.Failed})
}

func (a *NodesAgent) install(ctx context.Context, state agentState, answer AgentAnswer) {
	offer := agentOffer{OfferedAt: *answer.OfferedAt, Version: clip(answer.Version), Build: answer.Build, SHA256: answer.SHA256, ExpectReport: answer.ExpectReport, Tries: 1}
	if state.Installing != nil && state.Installing.OfferedAt.Equal(offer.OfferedAt) {
		offer.Tries = state.Installing.Tries + 1
	}
	if offer.Tries > agentTries { // each of them ended with a result that is not known
		a.failed(ctx, offer, "the update did not come to an end on this machine")
		return
	}
	program, err := a.service.Program(ctx, a.platform)
	if err != nil {
		a.say(slog.LevelWarn, "system-runner could not download nodes-agent "+offer.Version+": "+err.Error())
		return
	}
	if got := Sha256(program); got != offer.SHA256 { // a newer release may have come in between
		a.say(slog.LevelWarn, fmt.Sprintf("system-runner refuses a nodes-agent whose digest %s is not the offered %s", briefDigest(got), briefDigest(offer.SHA256)))
		return
	}
	// Known before the change: whoever comes after a crash settles it.
	if !a.save(agentState{Installing: &offer}) {
		return
	}
	staged := filepath.Join(a.stateDir, StagedAgent)
	if err := statefile.WriteAtomic(staged, program, 0o644); err != nil {
		a.say(slog.LevelWarn, "system-runner could not stage nodes-agent: "+err.Error())
		return
	}
	defer func() { _ = os.Remove(staged) }()
	a.log.Info(fmt.Sprintf("system-runner updates nodes-agent from %s to %s (%s)", briefDigest(a.installed.Build), briefDigest(offer.Build), offer.Version))
	result := a.host.InstallAgent(context.WithoutCancel(ctx), offer.SHA256, a.installed.SHA256)
	a.readAt = time.Time{}
	switch {
	case result.OK() || result.ExitCode == agentDockerDown:
		a.log.Info(fmt.Sprintf("system-runner installed nodes-agent %s (%s)", offer.Version, briefDigest(offer.Build)))
		if result.ExitCode == agentDockerDown { // the agent is up; its service for containers is as it was before
			a.log.Warn(fmt.Sprintf("system-runner updated nodes-agent to %s, but its service for containers did not stay up: %s",
				offer.Version, clip(lastLine(result.Stdout))))
		}
		a.installed = InstalledAgent{SHA256: offer.SHA256, Build: offer.Build}
		if offer.ExpectReport {
			a.watch(ctx, agentState{Installing: &offer})
			return
		}
		a.save(agentState{})
		_, _ = a.ask(ctx, agentState{}) // so that the next node need not wait for the next round
	case result.ExitCode == RolledBack:
		a.failed(ctx, offer, "the new agent did not stay up; the old one was put back")
	case result.ExitCode == agentBothFailed:
		a.failed(ctx, offer, "the new agent did not stay up; the old one was put back and does not stay up either")
	case result.ExitCode == NotPutBack:
		a.failed(ctx, offer, notBack(result, "the old program"))
	case result.ExitCode == agentNoProgram:
		a.failed(ctx, offer, "the new program does not start on this machine, or its unit could not be written; nothing was changed")
	case result.ExitCode == agentMoved:
		a.say(slog.LevelInfo, "system-runner did not update nodes-agent: "+clip(result.Detail()))
		a.save(agentState{})
	case result.ExitCode == agentNotStaged && offer.Tries >= agentTries:
		a.failed(ctx, offer, "the new agent could not be put on this machine: "+clip(result.Detail()))
	default:
		// Not known: the next round reads the host again.
		a.say(slog.LevelWarn, fmt.Sprintf("system-runner could not update nodes-agent to %s: exit %d, %s", offer.Version, result.ExitCode, clip(result.Detail())))
	}
}

// watch waits until the control service has heard of the new agent, and puts the old one back when it does not although this
// runner reached the service for AgentReports without a break.
func (a *NodesAgent) watch(ctx context.Context, state agentState) {
	offer := *state.Installing
	var reached time.Time // since when, without a break; zero when not
	for began := a.now(); a.now().Sub(began) < AgentWatch; {
		answer, err := a.ask(ctx, state)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			reached = time.Time{}
		case answer.State != "current" || answer.Confirmed:
			a.save(agentState{})
			if answer.Confirmed {
				a.log.Info("system-runner updated nodes-agent to " + offer.Version + ": it reaches the control service")
			}
			return
		case reached.IsZero():
			reached = a.now()
		case a.now().Sub(reached) >= AgentReports:
			a.restore(ctx, offer)
			return
		}
		if a.pause(ctx, AgentAskEvery) != nil {
			return
		}
	}
	a.say(slog.LevelWarn, "system-runner cannot tell whether nodes-agent "+offer.Version+" reaches the control service, as it does not reach it itself; nothing is put back")
}

func (a *NodesAgent) restore(ctx context.Context, offer agentOffer) {
	result := a.host.RestoreAgent(context.WithoutCancel(ctx), offer.SHA256)
	a.readAt = time.Time{}
	const ran = "the new agent ran, but did not reach the control service, which this machine's runner did"
	const why = ran + "; the old one was put back"
	switch {
	case result.OK():
		a.failed(ctx, offer, why)
	case result.ExitCode == agentBothFailed:
		a.failed(ctx, offer, why+" and does not stay up either")
	case result.ExitCode == NotPutBack:
		a.failed(ctx, offer, "it did not reach the control service: "+notBack(result, "the old program"))
	case result.ExitCode == agentMoved:
		a.save(agentState{})
	case result.ExitCode == agentNotStaged:
		a.failed(ctx, offer, "the new agent runs, but does not reach the control service, which this machine's runner does; the old one is not kept")
	default:
		a.say(slog.LevelWarn, fmt.Sprintf("system-runner could not put nodes-agent back: exit %d, %s", result.ExitCode, clip(result.Detail())))
	}
}

// notBack is the helper's own sentence about an old one that is not back (NotPutBack): the last line that it said, or
// that old could not be put back. What a tool said on the way is on stderr.
func notBack(result runner.DockerResult, old string) string {
	said := strings.TrimSpace(result.Stdout)
	if said = strings.TrimSpace(said[strings.LastIndex(said, "\n")+1:]); said == "" {
		return old + " could not be put back"
	}
	return said
}

// failed gives an offer up, and tells the control service at once.
func (a *NodesAgent) failed(ctx context.Context, offer agentOffer, reason string) {
	state := agentState{Failed: &AgentFailure{OfferedAt: offer.OfferedAt, Reason: clip(reason)}}
	a.save(state)
	a.log.Warn("system-runner could not update nodes-agent to " + offer.Version + ": " + reason)
	if installed, ok := a.host.ReadAgent(ctx); ok && installed.Why == "" {
		a.installed, a.readAt = installed, a.now()
		_, _ = a.ask(ctx, state)
	}
}

// clip makes one printable line of at most 200 characters, which the control service takes.
func clip(s string) string {
	line := []rune(strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r < ' ' || r > '~' {
			return ' '
		}
		return r
	}, s)), " "))
	return string(line[:min(len(line), 200)])
}

func (a *NodesAgent) stateFile() string {
	return filepath.Join(a.stateDir, "nodes-agent", "state.json")
}

// load is the state; one that cannot be read is none.
func (a *NodesAgent) load() (s agentState) {
	raw, err := os.ReadFile(a.stateFile())
	if err != nil || json.Unmarshal(raw, &s) != nil {
		return agentState{}
	}
	return s
}

func (a *NodesAgent) save(s agentState) bool {
	raw, err := json.Marshal(s)
	if err == nil {
		err = statefile.WriteAtomic(a.stateFile(), raw, 0o600)
	}
	if err != nil {
		a.say(slog.LevelWarn, "system-runner could not save the state of its nodes-agent update: "+err.Error())
	}
	return err == nil
}

// hostTurn keeps the changes of the two network services of a host apart: while one is changed, and until it has shown
// whether it works, the other one stays. qits-node-tunnel is this runner's own way to the platform.
type hostTurn struct {
	mu   sync.Mutex
	last time.Time // the end of the last change of qits-node-tunnel
}

// agentBegins reports whether the agent may be changed now. agentEnds has to follow.
func (h *hostTurn) agentBegins(now time.Time) bool {
	if !h.mu.TryLock() {
		return false
	}
	if !h.last.IsZero() && now.Sub(h.last) < AgentEvery {
		h.mu.Unlock()
		return false
	}
	return true
}

func (h *hostTurn) agentEnds() { h.mu.Unlock() }

// nodeHost is the node's side of qits-node-tunnel.
type nodeHost interface {
	TunnelHost
	FileHost
}

// tunnelTurn is a host whose changes of qits-node-tunnel wait until the agent's round ends: at most AgentWatch and an
// installation, and no longer than an installation once the agent's schedule is closed. Reads and Leave do not wait.
type tunnelTurn struct {
	nodeHost
	turn *hostTurn
	now  func() time.Time
}

func (t tunnelTurn) change(do func() runner.DockerResult) runner.DockerResult {
	t.turn.mu.Lock()
	defer t.turn.mu.Unlock()
	defer func() { t.turn.last = t.now() }()
	return do()
}

func (t tunnelTurn) Install(ctx context.Context, sha string) runner.DockerResult {
	return t.change(func() runner.DockerResult { return t.nodeHost.Install(ctx, sha) })
}

func (t tunnelTurn) InstallTunnel(ctx context.Context, sha string) runner.DockerResult {
	return t.change(func() runner.DockerResult { return t.nodeHost.InstallTunnel(ctx, sha) })
}

func (t tunnelTurn) RestoreTunnel(ctx context.Context) runner.DockerResult {
	return t.change(func() runner.DockerResult { return t.nodeHost.RestoreTunnel(ctx) })
}

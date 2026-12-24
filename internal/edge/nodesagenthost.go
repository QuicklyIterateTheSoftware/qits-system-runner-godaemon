package edge

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// AgentPurpose is the helper's name purpose: qits-system-runner-nodes-agent-<id8>.
const AgentPurpose = "nodes-agent"

// StagedAgent is where the staged program sits below the state directory.
const StagedAgent = "nodes-agent/nodes-agent"

// The helper's exits, beside 0 and RolledBack.
const (
	agentMoved      = 10 // absent, stopped or replaced meanwhile: nothing was done
	agentNotStaged  = 11 // could not prepare: nothing was changed
	agentNoProgram  = 12 // the new program prints no unit: nothing was changed
	agentBothFailed = 21 // the old one is back and does not stay up either
	agentNotBack    = 22 // the old program, or its unit, could not be put back
)

// AgentScript is the helper's script; $1 is the mode.
//
//   - read: "absent", "stopped", or "<sha256> <build>" of the installed program ("-" when it names no build);
//   - install <sha256 of the staged one> <sha256 of the installed one>: swaps the program and its systemd unit, which
//     the new program prints, and puts both back when the new one does not stay up. The old ones stay as .old;
//   - restore <sha256 of the installed one>: puts the .old ones back.
//
// The old ones come back by renaming, which needs no space, and an answer says that they are back only when both are.
//
// An agent that a person stopped stays as it is: it is never started here. The state with the agent's keys is neither read
// nor written. QITS_HOST_ROOT and QITS_STAGE are for tests.
const AgentScript = `set -u
H=${QITS_HOST_ROOT:-/proc/1/root}
S=${QITS_STAGE:-/state}
U=nodes-agent
B=$H/usr/local/bin/nodes-agent
F=$H/etc/systemd/system/$U.service
no() { echo "$1"; [ "$2" = read ] && exit 0; exit 10; }
[ -f "$F" ] && [ -f "$B" ] || no absent "$1"
host() { nsenter -t 1 -m -u -i -n -p -- "$@"; }
sum() { sha256sum "$1" | cut -d' ' -f1; }
case "$(host systemctl is-active "$U" 2>/dev/null)" in
  active|activating|reloading|deactivating|failed) ;;
  *) no stopped "$1" ;;
esac
if [ "$1" = read ]; then
  b=$(tr -cs 'a-z0-9:-' '\n' < "$B" | grep -Eo 'nodes-agent-build:[0-9a-f]{64}' | head -n 1 | cut -d: -f2)
  echo "$(sum "$B") ${b:--}"; exit 0
fi
up() {
  host systemctl daemon-reload || return 1
  host systemctl reset-failed "$U" 2>/dev/null
  host systemctl restart "$U" || return 1
  sleep 3; a=$(host systemctl show -p MainPID --value "$U")
  sleep 7; b=$(host systemctl show -p MainPID --value "$U")
  [ "$(host systemctl is-active "$U")" = active ] && [ -n "$a" ] && [ "$a" != 0 ] && [ "$a" = "$b" ]
}
clean() { rm -f "$B.new" "$F.new"; }
# back ends the helper: $1 is what went wrong, $2 the exit when the old one is back and up, $3 what it says then.
back() {
  if ! mv -f "$B.old" "$B"; then
    echo "$1, and the old program could not be put back: the new one is still installed"; exit 22
  fi
  if ! mv -f "$F.old" "$F"; then
    up # the old program with the new unit, better than none
    echo "$1, and the old program could not be put back whole: its unit is still the new one"; exit 22
  fi
  if up; then echo "$3"; exit "$2"; fi
  echo "$1; the old program was put back and does not stay up either"; exit 21
}
if [ "$1" = restore ]; then
  [ "$(sum "$B")" = "$2" ] || { echo "the installed program is not $2 any more"; exit 10; }
  [ -f "$B.old" ] && [ -f "$F.old" ] || { echo "the old program is not kept"; exit 11; }
  back "the new agent did not work" 0 restored
fi
[ "$1" = install ] || { echo "unknown mode $1"; exit 2; }
[ "$(sum "$B")" = "$3" ] || { echo "the installed program is not $3 any more"; exit 10; }
cp "$S/nodes-agent/nodes-agent" "$B.new" && chmod 0755 "$B.new" || { clean; echo "could not stage $B.new"; exit 11; }
[ "$(sum "$B.new")" = "$2" ] || { clean; echo "the staged program is not $2"; exit 11; }
if ! host /usr/local/bin/nodes-agent.new unit > "$F.new" 2>/dev/null \
  || ! grep -qx 'ExecStart=/usr/local/bin/nodes-agent run' "$F.new"; then
  clean; echo "the new program does not start on this machine, or its unit could not be written"; exit 12
fi
chmod 0644 "$F.new" && cp -p "$B" "$B.old" && cp -p "$F" "$F.old" || { clean; rm -f "$B.old" "$F.old"; echo "could not keep the old program"; exit 11; }
mv -f "$B.new" "$B" || { clean; rm -f "$B.old" "$F.old"; echo "could not swap the program"; exit 11; }
if ! mv -f "$F.new" "$F"; then # nothing was restarted yet
  clean
  if mv -f "$B.old" "$B"; then rm -f "$F.old"; echo "could not swap the unit"; exit 11; fi
  echo "could not swap the unit, and the old program could not be put back: the new one is still installed"; exit 22
fi
if up; then echo updated; exit 0; fi
back "the new agent did not stay up" 20 "rolled back"
`

var agentHelper = hostHelper{purpose: AgentPurpose, script: AgentScript, reads: []string{"read"}}

// InstalledAgent is the agent on the host.
type InstalledAgent struct {
	// Why is "" for an agent that runs, else why it is left alone: "absent" or "stopped".
	Why string
	// SHA256 is the program's, and Build what it says it was made of, or its SHA256 when it says nothing.
	SHA256, Build string
}

// AgentHost is the node's side of the agent; the seam a test scripts.
type AgentHost interface {
	// ReadAgent is the installed agent; ok is false when the host cannot be read.
	ReadAgent(ctx context.Context) (agent InstalledAgent, ok bool)
	// InstallAgent installs the staged program sha256 in the place of the installed one: the helper's result.
	InstallAgent(ctx context.Context, sha256, installed string) runner.DockerResult
	// RestoreAgent puts the kept program back in the place of the installed one: the helper's result.
	RestoreAgent(ctx context.Context, installed string) runner.DockerResult
}

// dockerAgentHost is the production node: helpers from the runner's own image.
type dockerAgentHost struct {
	docker   *runner.Docker
	runnerID string
	image    func(ctx context.Context) string
	log      *slog.Logger
}

func (h *dockerAgentHost) help(ctx context.Context, args ...string) runner.DockerResult {
	image := h.image(ctx)
	if image == "" {
		return noImage
	}
	return agentHelper.run(ctx, h.docker, h.runnerID, image, h.log, args...)
}

func (h *dockerAgentHost) ReadAgent(ctx context.Context) (InstalledAgent, bool) {
	read := h.help(ctx, "read")
	agent, err := parseAgent(read.Stdout)
	if !read.OK() || err != nil {
		h.log.Debug("system-runner could not read the node's nodes-agent: " + read.Detail())
		return InstalledAgent{}, false
	}
	return agent, true
}

func parseAgent(out string) (InstalledAgent, error) {
	words := strings.Fields(out)
	switch {
	case len(words) == 1 && (words[0] == "absent" || words[0] == "stopped"):
		return InstalledAgent{Why: words[0]}, nil
	case len(words) == 2 && sha256Hex.MatchString(words[0]) && words[1] == "-":
		return InstalledAgent{SHA256: words[0], Build: words[0]}, nil
	case len(words) == 2 && sha256Hex.MatchString(words[0]) && sha256Hex.MatchString(words[1]):
		return InstalledAgent{SHA256: words[0], Build: words[1]}, nil
	}
	return InstalledAgent{}, errors.New("not an answer of the helper")
}

func (h *dockerAgentHost) InstallAgent(ctx context.Context, sha, installed string) runner.DockerResult {
	return h.help(ctx, "install", sha, installed)
}

func (h *dockerAgentHost) RestoreAgent(ctx context.Context, installed string) runner.DockerResult {
	return h.help(ctx, "restore", installed)
}

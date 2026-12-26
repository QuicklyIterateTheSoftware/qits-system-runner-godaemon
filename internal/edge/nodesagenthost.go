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

// The helper's exits, beside 0, RolledBack and NotPutBack.
const (
	agentMoved      = 10 // absent, stopped or replaced meanwhile: nothing was done
	agentNotStaged  = 11 // could not prepare: nothing was changed
	agentNoProgram  = 12 // the new program prints no unit: nothing was changed
	agentBothFailed = 21 // the old one is back and does not stay up either
	// agentDockerDown: the new agent is installed and up, but its service for containers did not stay up, or its unit could
	// not be installed; that unit is back as it was, from what was kept beside it on the host, or the answer says that it
	// is not.
	agentDockerDown = 23
)

// AgentScript is the helper's script; $1 is the mode.
//
//   - read: "absent", "stopped", or "<sha256> <build>" of the installed program ("-" when it names no build);
//   - install <sha256 of the staged one> <sha256 of the installed one>: swaps the program and its systemd unit, which
//     the new program prints, and puts both back when the new one does not stay up. The old ones stay as .old;
//   - restore <sha256 of the installed one>: puts the .old ones back.
//
// The same program runs the service for containers, nodes-agent-docker.service, whose unit the new program prints with
// "unit docker". Once the new agent is up, install writes that unit too, where it is missing or another one, and keeps what
// was there before beside it on the host, as the program's unit keeps its .old: nodes-agent-docker.service.old, or
// nodes-agent-docker.service.absent when there was none; systemd loads neither. The state directory is mounted
// read-only, and nothing here writes under it. It starts the service only when it was missing or running. When it does
// not stay up, the new agent stays, the unit for containers is taken off again or the old one is put back, and the exit
// is 23. A program that prints no such unit leaves it alone. restore, and the rollback of an install, put it back with
// the program. "nodes-agent uninstall" of nodes-control removes nodes-agent.service.old, but not yet
// nodes-agent-docker.service.old or .absent.
//
// The old ones come back by renaming, which needs no space, and an answer says that they are back only when both are.
//
// An agent that a person stopped stays as it is: it is never started here, and neither is a service for containers that a
// person stopped. The state with the agent's keys is neither read nor written. QITS_HOST_ROOT and QITS_STAGE are for tests.
const AgentScript = `set -u
H=${QITS_HOST_ROOT:-/proc/1/root}
S=${QITS_STAGE:-/state}
U=nodes-agent
B=$H/usr/local/bin/nodes-agent
F=$H/etc/systemd/system/$U.service
DU=nodes-agent-docker
D=$H/etc/systemd/system/$DU.service
K=$D.old
A=$D.absent
no() { echo "$1"; [ "$2" = read ] && exit 0; exit 10; }
[ -f "$F" ] && [ -f "$B" ] || no absent "$1"
host() { nsenter -t 1 -m -u -i -n -p -- "$@"; }
sum() { sha256sum "$1" | cut -d' ' -f1; }
running() {
  case "$(host systemctl is-active "$1" 2>/dev/null)" in
    active|activating|reloading|deactivating|failed) return 0 ;;
  esac
  return 1
}
running "$U" || no stopped "$1"
if [ "$1" = read ]; then
  b=$(tr -cs 'a-z0-9:-' '\n' < "$B" | grep -Eo 'nodes-agent-build:[0-9a-f]{64}' | head -n 1 | cut -d: -f2)
  echo "$(sum "$B") ${b:--}"; exit 0
fi
# up restarts the unit $1, and says whether it stays up.
up() {
  host systemctl daemon-reload || return 1
  host systemctl reset-failed "$1" 2>/dev/null
  host systemctl restart "$1" || return 1
  sleep 3; a=$(host systemctl show -p MainPID --value "$1")
  sleep 7; b=$(host systemctl show -p MainPID --value "$1")
  [ "$(host systemctl is-active "$1")" = active ] && [ -n "$a" ] && [ "$a" != 0 ] && [ "$a" = "$b" ]
}
# dback puts the unit for containers back as $K or $A beside it say, and forgets them; $1 is 1 when it is to be
# restarted, 0 when not, "" when it is while it runs. It fails when the unit could not be put back.
dback() {
  if [ -f "$K" ]; then
    cp -p "$K" "$D" && host systemctl daemon-reload || return 1
    r=$1
    if [ -z "$r" ]; then
      if running "$DU"; then r=1; else r=0; fi
    fi
    [ "$r" = 0 ] || host systemctl restart "$DU" || return 1
  elif [ -f "$A" ]; then
    if [ -e "$D" ]; then
      host systemctl disable --now "$DU" && rm -f "$D" && host systemctl daemon-reload || return 1
    fi
  fi
  rm -f "$K" "$A"
}
clean() { rm -f "$B.new" "$F.new"; }
# back ends the helper: $1 is what went wrong, $2 the exit when the old one is back and up, $3 what it says then.
back() {
  if ! mv -f "$B.old" "$B"; then
    echo "$1, and the old program could not be put back: the new one is still installed"; exit 22
  fi
  if ! mv -f "$F.old" "$F"; then
    up "$U" # the old program with the new unit, better than none
    dback "" || echo "the unit for containers could not be put back"
    echo "$1, and the old program could not be put back whole: its unit is still the new one"; exit 22
  fi
  if up "$U"; then s=$3 e=$2; else s="$1; the old program was put back and does not stay up either" e=21; fi
  dback "" || s="$s; the unit for containers could not be put back"
  echo "$s"; exit "$e"
}
if [ "$1" = restore ]; then
  [ "$(sum "$B")" = "$2" ] || { echo "the installed program is not $2 any more"; exit 10; }
  [ -f "$B.old" ] && [ -f "$F.old" ] || { echo "the old program is not kept"; exit 11; }
  back "the new agent did not work" 0 restored
fi
[ "$1" = install ] || { echo "unknown mode $1"; exit 2; }
[ "$(sum "$B")" = "$3" ] || { echo "the installed program is not $3 any more"; exit 10; }
# What an earlier install kept of the unit for containers is not this one's.
rm -f "$K" "$A" || { echo "could not forget the unit for containers of an earlier update"; exit 11; }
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
up "$U" || back "the new agent did not stay up" 20 "rolled back"
# The service for containers: the same program, its own unit. The new agent stays, whatever becomes of it.
if ! host /usr/local/bin/nodes-agent unit docker > "$D.new" 2>/dev/null \
  || ! grep -qx 'ExecStart=/usr/local/bin/nodes-agent docker' "$D.new"; then
  rm -f "$D.new"; echo updated; exit 0
fi
if [ -f "$D" ]; then
  if running "$DU"; then w=1; else w=0; fi # 0: a person stopped it
  cp -p "$D" "$K" && rm -f "$A" || k=no
else
  w=1
  : > "$A" && rm -f "$K" || k=no
fi
if [ "${k:-}" = no ]; then
  rm -f "$D.new" "$K" "$A"
  echo "updated; the service for containers did not get its new unit, as its old one could not be kept"; exit 23
fi
why="could not be installed"
if chmod 0644 "$D.new" && mv -f "$D.new" "$D" && host systemctl daemon-reload; then
  [ "$w" = 0 ] && { echo updated; exit 0; }
  if [ -f "$A" ] && ! host systemctl enable "$DU"; then
    :
  elif up "$DU"; then
    echo updated; exit 0
  else
    why="did not stay up"
  fi
fi
rm -f "$D.new"
if [ -f "$A" ]; then did="was taken off" didnot="could not be taken off"; else did="was put back" didnot="could not be put back"; fi
if dback "$w"; then
  echo "updated; the service for containers $why and $did"
else
  echo "updated; the service for containers $why, and $didnot"
fi
exit 23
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

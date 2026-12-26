# qits-system-runner-godaemon

The **target runner** in Go: the process that runs on every target node in a
`qits/qits-system-runner-go` container, holds a websocket to qits-system and
converges the node to the estate qits-system sends (lease containers, volumes,
the build plane, the node mirror, sign-ins, housekeeping). It replaces
`qits-system-runner-daemon` (Java/Quarkus native) one for one, under its own
image name during the staged rollout (`qits/qits-system-runner-go`; see
`.config/qits/release.yml`), with the same `QITS_SYSTEM_RUNNER_*` settings, exit codes, labels, container
and volume names, state volume and wire protocol, so an installed Java runner
rolls over onto a Go tag like onto any other (work item qits-4294).

**The Java runner is being archived as of 2026-12-24.** Every node runs this
runner; `qits-system-runner-daemon` and its library `qits-runner-javalib`
(qits-runner-protocol, qits-runner-toolkit) are archived. A Java class name or
`file:line` reference to the Java sources here and in `docs/PORTING.md` points
at the archived repository `archived_qits-system-runner-daemon` (the toolkit's
at the archived qits-runner-javalib); the porting record is kept as it was.

**Status.** The toolkit half (settings, registration, bearer, session, slot
ledger, heartbeat, health) and the domain's frame dispatch are ported. Every
area behind the dispatcher is an interface with a stub that reports
"not ported" (leases report FAILED with that detail, docker/exec frames answer
FAILED, sign-ins fail). `docs/PORTING.md` is the brief for porting the areas.

## Layout

    cmd/qits-system-runner/     main: signal context, launcher.Main
    internal/launcher/          health | PRINT_VERSION | DECOMMISSION helper | settings | run
    internal/wiring/            builds the runner: one constructor per area (the seams)
    internal/session/           registration, client.json, bearer, websocket, Hello/Ack, gate,
                                heartbeats, backoff, invalid_client streak, slot ledger
    internal/dispatch/          the domain: frame dispatch, per-lease lanes, inventory
    internal/lanes/             ordered per-key work queues
    internal/health/            the healthCheck registry, docker/session/nodeInventory checks
    internal/settings/          every QITS_SYSTEM_RUNNER_* setting, node-volume record
    internal/runner/            shared types every area imports (Env, Session, Docker, ...)
    internal/{identity,exits,logging,heartbeat,statefile,buildinfo}
    internal/{leases,housekeeping,selfupdate,edge,signin,buildplane,nodemirror,facts,otlp}
                                one area each: interface + not-ported stub
    internal/contracts/         tests only: the consumer pacts (pacts/) and the call guard
    docker/Dockerfile           static build, smoke probes, docker:29.8.1-cli image
    docs/PORTING.md             Java class -> Go package map, contracts, checklists

## Java to Go

| Java (toolkit / system-runner)                         | Go                                    |
|--------------------------------------------------------|---------------------------------------|
| RunnerLauncher, Main                                   | internal/launcher                     |
| RunnerSettings, Main's settings parsers, NodeVolumeRecord, ExternalVolumes.parse | internal/settings |
| RunnerExit                                             | internal/exits                        |
| RunnerIdentity, SystemRunnerIdentity                   | internal/identity                     |
| Heartbeat                                              | internal/heartbeat                    |
| StateFile                                              | internal/statefile                    |
| RunnerRuntime, ControlSocket, RunnerSession            | internal/session (Runtime)            |
| Registration, ClientCredentials, Bearer, Http          | internal/session                      |
| SlotLedger                                             | internal/session (Ledger)             |
| HostFacts                                              | internal/session (ReadHostFacts)      |
| RunnerDomain                                           | session.Domain                        |
| NodeLifecycle                                          | session.Lifecycle (wiring.lifecycle)  |
| RunnerDocker, DockerCommand                            | internal/runner (Docker)              |
| HealthChecks, DefaultHealthChecks, NodeInventoryCheck, SessionFacts | internal/health          |
| SystemRunnerDomain                                     | internal/dispatch                     |
| SystemRunnerCodec, protocol records                    | qits-system-golib `protocol`          |
| DockerArgv, ContainerProcess, ContainersDriver         | qits-integrations-golib `docker`      |
| the area classes                                       | see docs/PORTING.md                   |

## Build and test

Low priority on shared hosts:

    nice -n 10 go build ./... && nice -n 10 go vet ./... && nice -n 10 go test ./...

`internal/contracts` needs cgo and `libpact_ffi`, as the release's build image has them; without
them test the rest: `go test $(go list ./... | grep -v internal/contracts)`.

The binary (static, CGO_ENABLED=0; no pact library in it, only the tests import one):

    CGO_ENABLED=0 go build -trimpath \
      -ldflags "-X qits.wohlben.eu/qits-system-runner-godaemon/internal/buildinfo.Version=<v>" \
      ./cmd/qits-system-runner

The image: see the header of `docker/Dockerfile`. Its build stage runs the
Java image's two smoke probes (`QITS_SYSTEM_RUNNER_PRINT_VERSION=1` prints the
stamped version; a bare start exits 2).

## Session files per project

Every WORKSPACE lease of a node mounts one credential volume at
`/claude-home`: the sign-in, the settings and the plugins are shared. The
session files are not, when the lease names its `project` (qits-4739). The
runner then keeps a volume per project, `qits-system-runner-sessions-<project>-<id8>`,
and mounts it over the paths in `internal/leases/slots/sessions.go`: transcripts,
history, plans, telemetry, logs (the MCP logs below `.cache` too). A lease
without a project sees the shared files, as before.

- It needs docker 26 or newer. On an older one the lease fails and says so. It
  never falls back to the shared files.
- A short helper container makes the paths before the first lease of a project.
- The volume outlives its leases and every purge. The decommission removes it.

## Where the node mirror keeps its repositories

The git repositories are a directory of the host, `/srv/qits/mirror/githost/<project id>/<name>.git` (qits-5400,
`internal/nodemirror/directory.go`), beside `/srv/qits/workspaces`. A container that mounts `/srv/qits` can hard-link the one
into the other; between two docker volumes that is impossible. The mirror and the release commands mount the directory through
the volume `qits-system-runner-mirror-git-<id8>`, which only names it.

- **The move:** the runner makes the directory before it makes the mirror, and copies docker's volume of before
  (`…-mirror-state-<id8>`) into it, once. Without room for the copy, or when it fails, the mirror starts empty and fetches
  from the githost. The old volume goes once the mirror answers that its git is ready and no container mounts it; without room it does not wait
  for the answer. The
  preparer keeps it mounted until it is made anew: recreate it after the move.
- **A reset** empties the directory. Workspaces keep what they linked.
- **Taking a runner off a node** removes the volume and leaves the directory.
- **After a rollback** to a runner that knows only docker's volume, the directory is out of date, and the next upgrade does
  not fill it again: reset the git mirror after that upgrade. Until the mirror is replaced then, a release may fail once.
- **One runner per host:** the path does not carry the runner's id.

## The shared image builder

The node has one BuildKit (`internal/buildplane`). The image builds of all release requests may run in it at once, so a base
image is unpacked once for the node (qits-5447).

- **Who uses it:** a release command that sets `QITS_IMAGE_BUILD_SHARED` to a name for its image. The runner connects the
  command's container to the build network and gives it the address in `QITS_IMAGE_BUILD_BUILDKIT_HOST`. When the builder
  cannot be had, the address is missing and the command uses its request's own BuildKit.
- **What stays:** what is in use, plus the latest. That is the base images a pin names, the newest release of each image, all
  layers of the builds of open release requests, and all layers of the latest build of each image, its earlier stages too.
  No size and no age decides; BuildKit's own clean-up is off.
- **When the rest goes:** after every build, and when `GC_BUILD_CACHE` brings the pins (`keepImages`). `GC_BUILD_CACHE`
  without pins uses the last ones.
- **When nothing goes:** the runner has no pins or no estate yet, the builder does not list its store, or a container the
  runner has no record of builds there.
- **A short disk:** with less free than the pull reserve, no build starts (`REFUSED`, which qits-release reads as a wait) and
  the runner cleans up. It deletes nothing that is in use to make room.
- **Its memory** is the state file `shared-builds.json`: the pins, and the layers of each build.

## Replacing the node mirror

A release command reads its git, artifacts and images through the node mirror and cannot resume a download. So a healthy
mirror is stopped only when no release command runs on the node (qits-5199, `internal/nodemirror/hold.go`). This holds for
a new image or configuration, a reset, and switching the mirror off.

- **The hold:** once the new image is on the node, no new release command starts (`REFUSED`, which qits-release reads as a
  wait), and no new build of the shared image builder. What runs keeps the old mirror. Workspaces, agents and release
  containers go on. The runner looks again every 15 seconds.
- **What counts as running:** read in the release containers, the preparer among them, so it is right after a restart of the
  runner too. A command that is starting, a running image build lease, and a container that docker says nothing about count.
- **The limit is 10 minutes** (`HoldMax`). Then the mirror goes anyway. The commands that still run are marked first, with a
  file `cut` in their directory. A marked command that fails is reported `FAILED` with "the node mirror was replaced while it
  ran", and qits-release runs it again. Exit code 0, a cancel and an out-of-memory kill are reported as always.
- **At once:** the first start of a mirror, and the replacement of one that is not healthy.
- **The end of the hold:** the mirror is gone, or no longer has to go. After 11 minutes the clock ends it, whatever docker or
  the runner does. A restart of the runner begins it anew.
- **To see it:** the log says when it begins, what for, and how long it took; the `nodeMirror` health check has `hold`.

## The update of nodes-agent

The runner keeps the agent of the network `nodes` current on its node (qits-5018, `internal/edge/nodesagent*.go`), beside
its older duty, qits-node-tunnel. Every 5 minutes it asks the nodes' control service, at `https://nodes.<domain>`.

- **When:** only when the agent's *build* changes. A release that does not change the agent has the same build and
  restarts nothing. The control service lets one node after the other, the platform host last, and stops at the first
  failure (`docs/contract.md`, section 12, of nodes-control-goservice).
- **How:** a privileged helper of the runner's own image checks the program against its SHA-256, swaps it with its systemd
  unit and restarts it. When it does not stay up for 10 seconds, the old ones are put back. When that is not possible,
  the reason that the control service shows says so.
- **Not reported:** when the new agent stays up but does not reach the control service, the old one is put back after 2
  minutes, but only if the one before did reach it, and only if this runner reached it all that time. An outage of the
  service puts nothing back.
- **A failed update** is not tried again until an admin says so (`POST /nodes/api/agent-rollout/retry`) or another build
  is released. One that the admin skipped (`{ "skip": true }`) gets it again by itself, after all other nodes. It is kept in `nodes-agent/state.json` of the state volume, so a new runner knows of it.
- **Left alone:** a machine without the agent, which the runner never joins, and an agent that somebody stopped. The
  agent's keys and state are neither read nor written. The decommission leaves the agent on the machine.
- **The tunnel first:** nothing of the agent changes while qits-node-tunnel changes, nor for 5 minutes after.

The same program runs the agent's service for containers, `nodes-agent-docker.service`, whose unit the new program prints
(`nodes-agent unit docker`). Once the new agent is up, the runner installs that unit where it is missing and keeps it
current where it is there. What was there before is kept beside it, as `nodes-agent-docker.service.old`, or
`nodes-agent-docker.service.absent` when there was none. It starts the service only when it was missing or running: one
that a person stopped stays stopped. When the service does not stay up, the new agent stays: the runner takes the new unit off again, or puts the old
one back, and says so in its log. When the agent itself is put back, its service for containers is put back with it.

## Contracts

`pacts/` holds one consumer pact per qits service the runner calls over HTTP: qits-system
(registration), qits-idp (its token), qits-observability (the log export), qits-egress (the claude
login), qits-network-access (the node's tunnel) and nodes-control (the update of nodes-agent). `internal/contracts` writes them through the
runner's real clients from the providers' golden masters:

    QITS_GOLDEN_UPDATE=true CGO_ENABLED=1 go test ./internal/contracts -run TestOwnPacts

The release's "Pacts (go)" automation does the same and commits the result; the release publishes
them for `contracts.pacts` in `.config/qits/release.yml`, and the providers' builds verify those of
the runner versions on the targets. A new outbound call without a pact fails
`TestEveryCallHasAPact`. The websocket's frames are no pact: qits-system-golib's golden frames hold
this side's codec (internal/session, internal/dispatch). The registry is dockerd's to call: the
runner only runs `docker pull`.

## Running

The install script (`qits-system-goservice internal/runner/runner-install.sh.tmpl`)
is the contract: the docker socket, the state volume
`qits-system-runner-state-<id8>` at `/var/lib/qits-system-runner` (holding
`client.json`, `node-volumes.json`, `heartbeat`), `/sys/fs/cgroup` at
`/qits/host-cgroup`, and `QITS_SYSTEM_RUNNER_{ID,SLOTS,URL,REGISTRATION_TOKEN}`
plus tuning. `qits-system-runner health` answers from the heartbeat file, for
whoever wants to gate on it; the image has no HEALTHCHECK, as the Java one had none.

Self-update (`QITS_SYSTEM_RUNNER_SELF_UPDATE`, on unless the runner is
deployer-managed): the Hello says `pullsBeforeDrain`. On an Upgrade to another
version the runner pulls the image while it still serves; once the pull worked
it sends `upgradeReady{version}` (qits-system stops giving it work) and drains,
waits for its domain to be quiescent and starts its successor. A failed pull
leaves it serving and retries, 30 s doubling to 10 min. An Upgrade to its own
version calls a rollover off until its successor is starting (qits-4786).

Exit codes: 0 orderly (retired, decommissioned, credentials revoked),
2 misconfigured, 3 qits-system unreachable at registration, 4 capability
version mismatch, 5 registration refused, 6 client.json or the registration
answer unusable.

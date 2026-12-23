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

Every WORKSPACE and DESK lease of a node mounts one credential volume at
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

## Contracts

`pacts/` holds one consumer pact per qits service the runner calls over HTTP: qits-system
(registration), qits-idp (its token), qits-observability (the log export), qits-egress (the claude
login) and qits-network-access (the node's tunnel). `internal/contracts` writes them through the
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

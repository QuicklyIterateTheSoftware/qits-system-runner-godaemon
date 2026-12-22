# Porting the target runner's areas to Go

This is the brief for the agents that port the remaining areas of
`qits-system-runner-daemon` (Java) into this repository. The session, the
settings and the dispatcher are done; each area is an interface with a stub.
Porting an area means: implement its interface in its package, replace its
stub's constructor in `internal/wiring/wiring.go`, port the Java tests of its
classes. **You never edit `internal/session`, `internal/dispatch`,
`internal/lanes` or `internal/runner`.** If an area needs something those do
not offer, stop and say so in your report rather than editing them; if two
areas need each other, the dependency goes through a constructor parameter in
wiring (see "Cross-area dependencies").

Java sources: `components/qits-system/qits-system-runner-daemon/system-runner/src/main/java/eu/wohlben/qits/systemrunner/`
(the domain's classes) and `components/qits-runner/qits-runner-javalib/runner-toolkit/src/main/java/eu/wohlben/qits/runner/toolkit/`
(the toolkit's). The Java README.md and AGENTS.md of both are the behavioural
specification; read the sections on your classes fully.

## Ground rules

- **Libraries first.** Every frame is a `qits-system-golib/protocol` value;
  encode/decode only through it. Docker command lines come from
  `qits-integrations-golib/docker` (`Argv` builders with belts, `RunSeparate`,
  `ContainersDriver`, `ImageKeepRules`, gc reads, seccomp, `cgroupmem`; see its
  `docker/doc.go` for the Java to Go map). Do not re-implement them; what is
  missing, write locally in your package and list it in your report.
- **Docker** goes through `env.Docker` (`*runner.Docker`): `Run(ctx, argv)`
  under the docker deadline, `RunWithin(ctx, argv, d)` for pulls
  (`env.Docker.PullDeadline`), `env.Docker.Driver` for
  start/stop/remove/logs/volumes, `env.Docker.Argv` for argv. `Result.OK()`,
  `Result.Detail()`, `runner.Absent(detail)` mirror the Java's
  `RunnerDocker.Result`. Tests use `runner.NewFakeDocker` (a function, no
  process): never a real docker, never a helper `main` package (the release's
  SBOM step needs exactly one main package in the module).
- **Frames back** to qits-system go through `env.Session.Send(ctx, frame)`. It
  is always the current session; it answers `runner.ErrNotConnected` while
  disconnected (drop the frame, as the Java does).
- **Secrets are never logged**: lease spec env values, exec env, sign-in codes,
  tokens, client secrets, the registration token, the bearer. Log through
  `env.Logger("<area>")`; the handler redacts secret-named attributes and
  secret-shaped text, but you still never pass a secret to it. Use
  `logging.Secret(v)` where a value must be carried in an attribute, and
  `logging.RedactValues(text, secrets...)` on docker stderr that may echo one.
- **Never panic.** A stub or a failed docker call is an error or an outcome,
  not a crash. The lanes recover panics, but a panic still loses the job.
- **Settings** are parsed already (`env.Settings`, `env.Runner`): the area
  only reads them. Defaults and refusals live in `internal/settings`.
- **Stub contract until ported**: a not-ported operation returns
  `runner.NotPorted(area, what)` (logged once with `runner.WarnOnce`).

## The shared vocabulary (`internal/runner`)

    type LeaseID string
    type Session interface { Send; Taken(LeaseID); Released(LeaseID); Held() []LeaseID;
                             Quarantined() bool; Connected() bool; Bearer(ctx) (string, error) }
    type Env struct { Settings settings.Settings; Runner settings.Runner; Version string;
                      Docker *Docker; Log *slog.Logger; Session Session; Now func() time.Time;
                      Kick func(ids ...LeaseID); Report func(force bool) }
    type HealthCheck interface { Name() string; Run(ctx) CheckResult }
    type HousekeepingPass interface { Name() string; Run(ctx) error }
    type TeardownItem struct { Kind TeardownKind; Name string }   // CONTAINER | VOLUME | NETWORK
    type SuccessorNetworking struct { DNS, Networks []string; None bool }
    func NotPorted(area, what string) error  // errors.Is(err, runner.ErrNotPorted)

`Env.Kick(ids...)` asks the dispatcher to converge those leases again from the
newest estate (all when none), each on its own lane; call it when something a
lease waited for is done (a pull finished, a shrink may go on). Java:
`reconvergeSoon`, `retryShrinksSoon`. `Env.Report(force)` asks for an
inventory. Neither blocks.

Names (container, helper, state volume, node objects `qits-system-runner-<purpose>-<id8>`,
labels `qits.system.runner[.lease|.process|.version|.decommission|.self-update]`)
are in `internal/identity`; never spell them yourself.

## Concurrency: what the dispatcher calls, where, and when

The session hands the dispatcher frames in arrival order, after the newest
Ack's handling (the Ack gate, qits-2513). The dispatcher never does slow work
on the session's goroutine: it puts every job on a **lane**. Jobs on one lane
run in order; lanes run concurrently. A lane for a lease exists only while it
has work.

| Lane                | Jobs (in order)                                                                 |
|---------------------|---------------------------------------------------------------------------------|
| `lease/<id>`        | `Leases.Converge(entry, ack.SlotImages)` or `Leases.Remove(id)`, coalesced: while one runs, any number of new estates leave one pending job, which converges to the *newest* entry |
| `exec/<id>`         | `Leases.Exec(request)` per exec frame, in arrival order                          |
| `node/converge`     | `Leases.OnAck(ack)` per Ack; per estate: `Leases.Estate(e)`, `Housekeeping.Reconcile(listed)`, `Housekeeping.HostCleanup(e.HostCleanup)`, then it feeds the lanes below |
| `node/work-volumes` | `Leases.HoldWorkVolumes(e)`, coalesced                                           |
| `node/purge`        | `Housekeeping.Purge(e)`, once every `lease/<id>` of that estate (and work-volumes) has drained, and only if that estate is still the newest |
| `node/warm`         | `Leases.Warm(e.WarmImages)`, coalesced                                           |
| `node/mirror`       | `NodeMirror.Converge(ack)`, coalesced                                            |
| `node/buildplane`   | `BuildPlane.OnAck(ack)`, coalesced                                               |
| `report`            | the inventory (below), coalesced                                                 |
| `usage`             | `Housekeeping.Usage()` every 5 s while live, sent when non-nil                   |
| `health`            | the healthCheck answer                                                           |
| `signin`            | `SignIns.SignIn`, `.Code`, `.Cancel`, in arrival order                           |
| `docker/<request>`  | `Housekeeping.Docker(request)`: one lane per request, so all concurrent          |

Rules every area must keep:

1. **Converge/Remove/Exec are per lease.** They may be slow (a 47 s volume
   create, a 10 min pull) because they only hold that lease's lane. They must
   not take a lock that another lease's Converge also takes for the length of a
   docker call. Shared per-node state (pull room, image digests, the applied
   memory map) needs short critical sections only.
2. **Within one lease, order holds**: create then memory change then removal,
   never overtaken. Do not spawn goroutines that change a lease's container
   after Converge returned; if you must wait (a pull), return
   `Outcome{State: STARTING, Detail: "pulling ..."}` and `Env.Kick(id)` when
   ready.
3. **Node-level methods return quickly** (OnAck, Estate, HostCleanup,
   Reconcile, Start/Stop, Checks, Teardown, KVM, NodeMemory, Enrich,
   Resolvers, SuccessorNetworking, ScheduleProbe). Anything slow goes on the
   area's own goroutine.
4. **Converge ensures what its lease needs itself** (its work volume, the lease
   network, the image), idempotently: `HoldWorkVolumes` runs on its own lane
   and is not ordered before a lease's Converge.
5. **ctx ends** at process exit or decommission: return promptly.
6. **Decommission**: `Dispatcher.OnDecommission` calls `SignIns.StopAll`,
   closes every lane, then `Leases.StopAll`. Docker/exec frames after it are
   REFUSED by the dispatcher.

The test `TestEachLeaseConvergesIndependently` (`internal/dispatch`) pins rules
1 and 2 with a fake; keep it green.

### The inventory (`report` lane)

`Leases.Look()` lists the lease containers and work volumes; an error means
"send none now". The dispatcher then: `Facts.Enrich(reports)`; a lease whose
last Outcome `Failed` is reported FAILED with its Detail; an estate entry with
no container is FAILED (failed outcome), STARTING (desired RUNNING, with the
outcome's Detail while STARTING) or ENDED; sorted by leaseId; `Node:
Facts.NodeMemory()`. Sent only while live and only when it changed, unless
forced (after the Ack, after a purge). So `Look` reports what docker says
(state RUNNING/STARTING/EXITED, exitCode, specHash from the label, digest,
resolvers, memory limit/generation); failures and pulls come from Outcomes.

### The Ack, and the frames

| When                          | The dispatcher calls                                                      |
|-------------------------------|---------------------------------------------------------------------------|
| session start (every connect) | `Leases.Running()` -> `Session.Taken` for each not held                    |
| Hello                         | `Dispatcher.Capabilities` (docker info read once; `Facts.KVM()`; credential volume) |
| Ack (blank prefixes read nil) | `Facts.Start` (once), `node/converge: Leases.OnAck`, `node/mirror`, `node/buildplane`, `SignIns.OnAck`, `SignIns.ScheduleProbe(0)`, `Edge.Start`, a forced inventory, the 15 s / 5 s ticks; `Kick()` all when an estate already came this session |
| dropped carried leases        | `Leases.Running()` -> re-hold the dropped ones still running              |
| `estate`                      | the lanes above                                                           |
| `probeLogin`                  | `SignIns.ScheduleProbe(0)`                                                |
| `healthCheck`                 | the registry: docker, nodeInventory, `SignIns.Checks()` (login), session, `BuildPlane.Checks()` (buildkit), `Edge.Checks()` (network, resolvers), `NodeMirror.Checks()` (nodeMirror); each under docker deadline x 3 |
| `signIn`/`signInCode`/`signInCancel` | `SignIns` on the `signin` lane                                     |
| `docker`                      | `Housekeeping.Docker` -> one `docker-result`                              |
| `exec`                        | `Leases.Exec` -> one `exec-result`; after CANCEL, `Kick(lease)`            |
| first Ack of the process      | `SelfUpdate.RemovePredecessors`, then `Housekeeping.Start`                 |
| `upgrade` (SELF_UPDATE=true)  | ledger drains, `SelfUpdate.Upgrade(u)` (sha256 "" already nil)             |
| `retire` SUPERSEDED           | `SelfUpdate.Retire(r)`: true -> `SelfUpdate.Leave`, exit 0                |
| `retire` DELETED, close 1008 `RUNNER_DELETED` | `Dispatcher.OnDecommission`, `SelfUpdate.Halt`/`Housekeeping.Stop`, `SelfUpdate.Decommission(Dispatcher.Teardown())`, exit 0 |
| invalid_client streak         | `Halt`, `SelfUpdate.Leave`, exit 0, nothing removed                       |

`Dispatcher.Teardown()` order (Java): `BuildPlane.Teardown()`,
`SignIns.Teardown()`, the mirror's non-volume items, `Leases.Teardown()` (the
lease network), then the mirror's volumes.

## The areas

Each section: Java classes -> Go file(s), the interface, notes, checklist.
Interfaces are in `internal/<area>/<area>.go`; stubs in `stub.go`; the
constructor to replace is in `internal/wiring/wiring.go`.

### leases — `internal/leases`

| Java | Go file |
|---|---|
| SlotPolicy (+SlotPolicyGoldenTest) | slotpolicy.go |
| LeaseLauncher (converge, memory changes, shrinks) | launcher.go |
| LeaseContainers (Seen listing) | containers.go |
| LeaseExecs | execs.go |
| LeaseNetwork | network.go |
| TargetVolumes | volumes.go |
| ExternalVolumes (parsing done: `settings.ExternalVolumes`) | volumes.go |
| ImagePulls, PullRoom (Reserve parsing done: `settings.Reserve`) | pulls.go |
| UserNamespaceProfile | userns.go |
| ReleaseWork | releasework.go |
| LeaseImagesPass | imagespass.go (returned by `Passes()`) |
| LegacyAdoption (entry.Adopt) | adoption.go |
| TargetNames | names.go |
| NodeVolumeRecord (resolution done: `settings.ResolveVolumes`) | — |

    type Leases interface {
        Running(ctx) ([]runner.LeaseID, error)
        OnAck(ctx, ack protocol.Ack) error
        Estate(ctx, e protocol.Estate) error
        HoldWorkVolumes(ctx, e protocol.Estate) error
        Converge(ctx, entry protocol.LeaseEntry, images protocol.SlotImages) Outcome
        Remove(ctx, id runner.LeaseID) Outcome
        Warm(ctx, images []string)
        Look(ctx) (Look, error)
        Exec(ctx, request protocol.Exec) protocol.ExecResult
        StopAll(ctx)
        Teardown() []runner.TeardownItem
        Passes() []runner.HousekeepingPass
        Close()
    }
    type Outcome struct { State protocol.LeaseState; Running, Failed bool; Detail *string }
    type Look struct { Leases []protocol.LeaseReport; Volumes []string }

Constructor: `newLeases(env, edge.Edge, facts.Facts)` (resolvers from edge,
cgroup memory from facts).

Checklist: [ ] SlotPolicy plan from the Ack, golden test ported
[ ] create/start/recreate on specHash; memory change by memoryGeneration;
shrink held while execs run [ ] spec, adopt and imageBuild arrive as decoded
protocol values: never log spec env [ ] node volumes (owned + nodeGit) on Ack
[ ] work volume per lease, idempotent [ ] pulls bounded by PullRoom, STARTING
with detail, Kick when done, retryReported per server estate
[ ] Exec START/STATES/LOG_PAGE/CANCEL, exec-exited via Session.Send
[ ] Look matches the Java inventory fields [ ] Running/StopAll/Teardown
[ ] per-lease independence test still green; port LeaseLauncher*, LeaseExecs*,
LeaseContainers, LeaseNetwork, ImagePulls, PullRoom, ReleaseWork,
TargetVolumes, UserNamespaceProfile, LegacyAdoption, EstateReconcile tests.

### housekeeping — `internal/housekeeping`

| Java | Go file |
|---|---|
| Housekeeping, HousekeepingPass | housekeeping.go (passes: `runner.HousekeepingPass`) |
| HostCleanup, HostCleanupPass (settings parsed: `settings.HostCleanup`) | hostcleanup.go |
| HostUsage | usage.go |
| DockerOperations | docker.go |
| RunnerImagesPass, DanglingImagesPass | passes.go |
| OwnResources | own.go |
| estate purges (SystemRunnerDomain.purge) | purge.go |

    type Housekeeping interface {
        Start(ctx); Stop()
        Docker(ctx, request protocol.Docker) protocol.DockerResult
        HostCleanup(ctx, mode *string)
        Reconcile(ctx, listed []runner.LeaseID) error
        Purge(ctx, e protocol.Estate) error
        Usage(ctx) *protocol.Usage
    }

Constructor: `newHousekeeping(env, passes)`; passes are `Leases.Passes()`.
Checklist: [ ] pass order RunnerImages, DanglingImages, given passes,
HostCleanupPass, interval as Java [ ] every DockerOp, GC ops with `gc` null
meaning defaults, bounded output, REFUSED/NOT_FOUND as Java [ ] `hostCleanup`
OWN/NODE [ ] purge never removes a volume the estate still holds [ ] Usage
from files only, never docker [ ] port DockerOperationsTest, HostCleanupTest,
HostUsageTest, OwnResourcesTest.

### selfupdate — `internal/selfupdate`

| Java (toolkit) | Go file |
|---|---|
| SelfUpdate, SelfSpec, SelfContainer | selfupdate.go, selfspec.go |
| LifecycleArgv | argv.go (prefer integrations `docker.Argv`/`HostRun`) |
| SuccessorNetworking (value type in runner) | — (edge computes it) |
| Decommission, DecommissionHelper | decommission.go, helper.go |
| InstallScript | installscript.go (only what the runner needs) |
| NodeLifecycle | — (`wiring.lifecycle` composes selfupdate + housekeeping) |

    type SelfUpdate interface {
        Upgrade(ctx, u protocol.Upgrade); Retire(ctx, r protocol.Retire) bool
        Leave(ctx); Poke(); RemovePredecessors(ctx); Halt()
        Decommission(ctx, teardown []runner.TeardownItem)
    }
    type Helper func(ctx, env settings.Env, runnerID string, out io.Writer) int

Constructor: `newSelfUpdate(env, quiescent, successorNetworking)`, plus set
`wiring.Helper`. Checklist: [ ] successor started with the same env, mounts,
labels, restart policy as the install script, the rollover timeout
(`Settings.RolloverTimeout`) [ ] pull under a throwaway login made of the
runner's own client pair; digest checked unless nil [ ] waits for quiescent
[ ] Retire semantics as Java [ ] predecessor sweep never removes itself
[ ] helper reads DOCKER_BINARY, DECOMMISSION_VOLUME, DECOMMISSION_TEARDOWN,
prints `qits-system-runner decommission: ...`, exit 1 on failure
[ ] port SelfUpdateTest, SelfSpecTest, SelfContainerTest, DecommissionTest,
LifecycleArgvTest, SystemInstallScriptTest.

### edge — `internal/edge`

| Java | Go file |
|---|---|
| PlatformDns | dns.go |
| NodeTunnel, NodeTunnelFile, NodeTunnelUpdate | tunnel.go |
| NodeResolvers, SteadyResolvers | resolvers.go |
| UdpConntrackSweep | conntrack.go (`conntrack` is in the image) |

    type Edge interface {
        Start(ctx); Stop()
        SuccessorNetworking(ctx) runner.SuccessorNetworking
        Resolvers(ctx) []string
        Checks() []runner.HealthCheck   // "network", "resolvers"
    }

Checklist: [ ] successor networking: PlatformDns found -> (dns, [qits-private]);
overlay but none -> None; else tunnel resolvers [ ] port the five tests.

### signin — `internal/signin`

| Java | Go file |
|---|---|
| ClaudeHandOver (enabled parsed: `Runner.ClaudeHandover`), ClaudeFirstRun | handover.go, firstrun.go |
| EgressCredentialDoor | egress.go (pact deferred: pact-go needs cgo) |
| LoginProbe | probe.go (absent 5 min, present 1 h) |
| SignIns, SignInProcesses, SignInTranscript | signins.go, processes.go, transcript.go |
| RegistryLogin (toolkit) | registry.go |

    type SignIns interface {
        OnAck(ctx, ack protocol.Ack); ScheduleProbe(d time.Duration)
        SignIn(ctx, s protocol.SignIn); Code(ctx, c protocol.SignInCode); Cancel(ctx, c protocol.SignInCancel)
        StopAll(reason string); Checks() []runner.HealthCheck   // "login"
        Teardown() []runner.TeardownItem; Stop()
    }

Checklist: [ ] loginState frames as Java [ ] signInProgress states [ ] the
code never logged (`protocol.SignInCode.String` redacts) [ ] port the tests.

### buildplane — `internal/buildplane`

BuildPlane, BuildkitSettings (parsed: `Runner.Buildkit`; `Budget` is this
area's). `OnAck(ctx, ack)`, `Checks()` ("buildkit"), `Teardown()` (builder,
network, state volume, in that order), `Stop()`. Port BuildPlaneTest,
BuildPlaneNamesTest, ReleaseSizesTest, ImageBuildFromGitTest (the part that is
the plane's).

### nodemirror — `internal/nodemirror`

NodeMirrorPlane, NodeImages, NodeGitObjectsView. `Converge(ctx, ack)` (nil or
all-false mirror is off; resets by generation), `Checks()` ("nodeMirror"),
`Teardown()` (containers first, then state and git routing volumes; the
dispatcher puts volumes last), `Stop()`. Never log `NodeMirror.ClientSecret`.

### facts — `internal/facts`

ContainerEvents, KernelLog (+`Runner.KernelLog`), MemorySampler, CgroupMemory
(+`Runner.Cgroup`, use integrations `cgroupmem`), KvmProbe, Telemetry's
resource attributes (shared with otlp). TargetHealthChecks' order is already in
the dispatcher; HostFacts is `session.ReadHostFacts`.

    type Facts interface {
        Start(ctx); Stop(); KVM() bool; CgroupDriver(driver string)
        NodeMemory(ctx) *protocol.NodeMemory
        Enrich(ctx, reports []protocol.LeaseReport) []protocol.LeaseReport
    }

### otlp — `internal/otlp`

OtlpShipper, OtlpLogs, NodeShipper(s) (toolkit). `Start(ctx, bearer)` once
registered (TelemetryURL "" is off), `Handler() slog.Handler` (the launcher
adds it behind the redaction to every logger), `Stop(ctx)` flushes.

## Cross-area dependencies

Only through constructor parameters in `internal/wiring`: leases receives edge
(resolvers) and facts; housekeeping receives `Leases.Passes()`; selfupdate
receives `Dispatcher.Quiescent` and `Dispatcher.SuccessorNetworking` (edge).
Need another? Add a parameter to your own constructor in wiring and say so.

## Known gaps left for the areas

- The Hello's capabilities cannot carry labels (qits-system-golib writes an
  always-empty `labels` object), so the `qits.system.runner.self-update=false`
  label the Java added when SELF_UPDATE=false reaches qits-system only in the
  registration body. A golib change, not an area's.
- JSON objects inside healthCheck data are written with sorted keys by the
  golib codec; the Java kept insertion order.

## Build and test

    nice -n 10 go build ./... && nice -n 10 go vet ./... && nice -n 10 go test ./...

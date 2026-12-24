# Porting the target runner's areas to Go

> **The Java runner is being archived as of 2026-12-24** (qits-4294): every
> node runs the Go runner. This brief is the porting record and is kept as it
> was written. Its `file:line` references to `qits-system-runner-daemon`'s
> sources point at the archived repository `archived_qits-system-runner-daemon`,
> and those to `qits-runner-javalib` (the toolkit) at its archived copy.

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

**Port from Java main, not from the checkout under `components/`.** The
foundation was ported from qits-system-runner-daemon `fb7405e`; the fixes Java
main took since (qits-4383, qits-4386, qits-4390, qits-4724, qits-4727, qits-4734) are
listed per area in "Changes since fb7405e" at the end of this file. Every area
must carry them.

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
  not a crash. The lanes recover panics (and log them at ERROR with the lane,
  the value and the stack), but a panic still loses the job.
- **A docker that does not answer fails no lease** (qits-4383). Tell docker's
  silence from its answers with `runner.DockerSilent(detail)` (no answer:
  a deadline, docker not reachable) and `runner.DockerUnsettled(detail)`
  (silent, or busy/overloaded: the call is made again); wrap a driver
  `docker.OpResult` with `runner.Worded(result, "<call>", deadline)` so a
  deadline that passed has words. Java: `DockerSilence`.
- **Slow docker calls are logged for you** (qits-4386): `runner.SlowDockerCalls`
  watches the runner's child processes and logs `system-runner's docker <verb>
  took N s` for every docker call over 5 s, verb only. A long-lived call that
  is not slow work (an exec watcher) must be excluded: see the leases section
  of "Changes since fb7405e".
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

Added since the first brief (source-compatible; qits-4383/4386/4390):

    leases.Outcome.Silent bool                 // docker did not say: the dispatcher keeps the slot, the look decides
    runner.DockerSilent / DockerUnsettled / Worded   // DockerSilence
    runner.SlowDockerCalls, runner.DockerVerb, SlowDockerCall (5 s), SlowDockerEvery (1 s)
    lanes.WithLogger(log)                      // lanes.New(ctx, opts...)
    settings.Cgroup.Pressure("cpu"|"io"|"memory")    // CgroupSettings.pressure
    dispatch.NetworkLeaver { LeaveNetwork(ctx) }     // optional, on the Edge value
    wiring.ExecWatchers { Watches(pid int) bool }    // optional, on the Leases value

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
   closes every lane, then `Leases.StopAll`, and last (deferred, so also after
   a failure) `LeaveNetwork` when the edge implements `dispatch.NetworkLeaver`. Docker/exec frames after it are
   REFUSED by the dispatcher.

The test `TestEachLeaseConvergesIndependently` (`internal/dispatch`) pins rules
1 and 2 with a fake; keep it green.

### The inventory (`report` lane)

`Leases.Look()` lists the lease containers and work volumes; an error means
"send none now". The dispatcher first releases the slot of every held lease
that Look reports neither RUNNING nor STARTING (Java `look`: one that exited by
itself, or that the reconcile removed), unless its lease lane has work or
ended a convergence after the look began. So Look must report a container
docker did not answer an inspect of as RUNNING or STARTING as last known
(qits-4383), never leave it out. Then: `Facts.Enrich(reports)`; a lease whose
last Outcome `Failed` is reported FAILED with its Detail; a listed container
Look reports STARTING without a Detail gets the outcome's Detail while that is
STARTING (qits-4383: a wait always says why); an estate entry with
no container is FAILED (failed outcome), STARTING (desired RUNNING, with the
outcome's Detail while STARTING) or ENDED; sorted by leaseId; `Node:
Facts.NodeMemory()`.

After `Converge`/`Remove` the dispatcher calls `Session.Taken` when the
outcome is `Running` and not held, and `Session.Released` when it is not
`Running`, not `Silent` and held (qits-4383: "else the look decides"). Sent only while live and only when it changed, unless
forced (after the Ack, after a purge). So `Look` reports what docker says
(state RUNNING/STARTING/EXITED, exitCode, specHash from the label, digest,
resolvers, memory limit/generation); failures and pulls come from Outcomes.

### The Ack, and the frames

| When                          | The dispatcher calls                                                      |
|-------------------------------|---------------------------------------------------------------------------|
| session start (every connect) | `Leases.Running()` -> `Session.Taken` for each not held                    |
| Hello                         | `Dispatcher.Capabilities` (docker info read once; `Facts.KVM()`; credential volume; `renewsSignIn` always, qits-4997; `projectSessions` unless docker is older than 26, qits-4739); the session sets `pullsBeforeDrain` to SELF_UPDATE |
| Ack (blank prefixes read nil) | `Facts.Start` (once), `node/converge: Leases.OnAck`, `node/mirror`, `node/buildplane`, `SignIns.OnAck`, `SignIns.ScheduleProbe(0)`, `Edge.Start`, a forced inventory, the 15 s / 5 s ticks; `Kick()` all when an estate already came this session |
| dropped carried leases        | `Leases.Running()` -> re-hold the dropped ones still running              |
| `estate`                      | the lanes above                                                           |
| `probeLogin`                  | `SignIns.ScheduleProbe(0)`                                                |
| `healthCheck`                 | the registry: docker, nodeInventory, `SignIns.Checks()` (login), session, `BuildPlane.Checks()` (buildkit), `Edge.Checks()` (network, resolvers), `NodeMirror.Checks()` (nodeMirror); each under docker deadline x 3 |
| `signIn`/`signInCode`/`signInCancel` | `SignIns` on the `signin` lane; a `signIn` with `renew` signs claude in although it is logged in (qits-4997) |
| `docker`                      | `Housekeeping.Docker` -> one `docker-result`                              |
| `exec`                        | `Leases.Exec` -> one `exec-result`; after CANCEL, `Kick(lease)`            |
| first Ack of the process      | `SelfUpdate.RemovePredecessors`, then `Housekeeping.Start`                 |
| `upgrade` (SELF_UPDATE=true)  | `SelfUpdate.Upgrade(u, ledger.Rollover())` (sha256 "" already nil): another version is pulled while the runner still serves; once the pull worked it sends `upgradeReady{version}` and drains the ledger. Its own version calls a pending rollover off and serves again (qits-4786) |
| `retire` SUPERSEDED           | `SelfUpdate.Retire(r)`: true -> `SelfUpdate.Leave`, exit 0                |
| `retire` DELETED, close 1008 `RUNNER_DELETED` | `Dispatcher.OnDecommission` (ends with `Edge.(dispatch.NetworkLeaver).LeaveNetwork`, qits-4390, whatever came before), `SelfUpdate.Halt`/`Housekeeping.Stop`, `SelfUpdate.Decommission(Dispatcher.Teardown())`, exit 0 |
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
        Upgrade(ctx, u protocol.Upgrade, intake runner.Intake); Retire(ctx, r protocol.Retire) bool
        Leave(ctx); Poke(); RemovePredecessors(ctx); Halt()
        Decommission(ctx, teardown []runner.TeardownItem)
    }
    type Helper func(ctx, env settings.Env, runnerID string, out io.Writer) int

Constructor: `newSelfUpdate(env, quiescent, successorNetworking)`, plus set
`wiring.Helper`. Checklist: [ ] successor started with the same env, mounts,
labels, restart policy as the install script, the rollover timeout
(`Settings.RolloverTimeout`) [ ] pull under a throwaway login made of the
runner's own client pair; digest checked unless nil [ ] pulls while it
still serves; after a good pull `upgradeReady{version}`, then the drain; a
repeat Upgrade of that version says it again (qits-4786) [ ] one retry chain;
an Upgrade to its own version calls a rollover without a successor off
[ ] waits for quiescent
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
| EgressCredentialDoor | egress.go (pact: internal/contracts) |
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
Diverges from the Java (qits-4677): where NodeGitObjectsView takes a docker that did not answer as no mount, the Go `GitWaits` makes the lease later and asks again (3 attempts within 30 s), and only a real no is final.
Diverges from the Java (qits-5049): a replacement's image is on the node before the old mirror is touched: pull, routing withdrawn, old container removed, new one created. The pull runs beside the passes (`replacementHere`), one at a time, begun again by the first look after it failed; meanwhile the old mirror is looked at and routed as before, and the check's `stamp` is the old one beside the wanted `configuredStamp`. The newest Ack decides at every pass: an image that is here is taken at once, and off or a rollback ends the pull. A first start, with no old mirror, pulls within the pass. A healthy old mirror is stopped only once no release command runs, or after 10 minutes (qits-5199, `hold.go`; README, "Replacing the node mirror").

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

## Changes since fb7405e

The foundation and the first brief were made from qits-system-runner-daemon
`fb7405e`. Java main has since taken the commits below; read each with
`git -C /tmp/claude-1000/s/864562428862/scratchpad/java-runner show <sha>`.
The foundation's part is done (listed first); each area's part is the area's
to port, with the Java tests named.

| Commit | Ticket | Subject |
|---|---|---|
| `cb3d718` | qits-4383 | one container docker does not answer for holds no report up, and leftovers are removed safely |
| `e449e42` | qits-4383 | a docker that does not answer fails no lease |
| `0b271de` | qits-4383 | an exit is only a container that ran, and an overloaded docker fails no lease |
| `4188eaa` | qits-4386 | a node mirror check that timed out is unknown, and its container blocks no later one |
| `c0f4c07` | qits-4386 | report cpu and disk pressure, and log docker calls over 5 s |
| `ee5fc49` | qits-4390 | a deleted target's runner takes its node off the private network |
| `66a2748` | qits-4724 | a request's volume held before the node's first preparer is bound |
| `7e3f0ba` | qits-4724 | a runner that does not know its own image yet makes no plain volume |
| `9ae2c66` | qits-4727 | a command that ends during the look at its state is told by its exit code |
| `08547f6` | qits-4727 | an exit file without a number is no success, and a pid file is there in full or not at all |
| `6b89bb8` | qits-4734 | the old preparer runs on until the new image is here and no command runs in it |

### Done in the foundation

- `DockerSilence` (`e449e42`, `0b271de`) -> `internal/runner/silence.go`:
  `DockerSilent` (= `in`), `DockerUnsettled` (= `unsettled`), `Worded`. Test:
  `DockerSilenceTest` -> `silence_test.go`.
- `SlowDockerCalls` (`c0f4c07`, `e449e42`) -> `internal/runner/slowcalls.go`,
  started by `wiring.Runner.Run`. It watches `/proc/self/task/*/children`
  (else a `/proc/*/stat` scan) once a second. Test: `SlowDockerCallsTest` ->
  `slowcalls_test.go` (seams in place of a fake docker script).
- `CgroupSettings.pressure` (`c0f4c07`) -> `settings.Cgroup.Pressure`.
- `SystemRunnerDomain` (`e449e42`, `cb3d718`): an outcome that is `Silent`
  releases no slot; the look releases a held lease Look does not report
  RUNNING/STARTING; a listed STARTING container carries the outcome's reason.
  Tests in `internal/dispatch/dispatch_test.go`
  (`TestASilentConvergenceKeepsTheSlotUntilDockerListsTheLeaseGone`,
  `TestAHeldLeaseThatExitedIsReleasedByTheLook`,
  `TestAStartingContainerIsReportedWithTheReasonItWaits`).
- `SystemRunnerDomain.onDecommission` (`ee5fc49`): `nodeTunnelUpdate.leave()`
  in a `finally` -> `dispatch.NetworkLeaver`, deferred in `OnDecommission`.
  Test: `TestADecommissionTakesTheNodeOffThePrivateNetworkLast`.
- `lanes`: a recovered panic is logged at ERROR (lane key, value, stack).

### leases — changes since fb7405e

**LeaseContainers** (`cb3d718`, `0b271de`): the listing is `docker ps -a`
with `{{.ID}}|{{.State}}|{{.Label "<work label>"}}`, then one inspect per
container under `inspectDeadline = min(10 s, docker deadline)`. A container
whose inspect times out is never left out (qits-system takes an ending lease
missing from a report as ended): it is reported as last read without its
memory limit (`Reading.EARLIER`), as `running` if `ps` says so by now, or,
never read, as `ps` lists it (`running`, else `created`; `Reading.NEVER`).
After 3 unanswered inspects in one listing the rest are not asked; the
unanswered ones are asked last next time. A refused inspect (not "not found")
still fails the whole listing. `starting()` is now "not running and not
`exited`" (`created`, `removing`, `dead` may never have run); new `goes()`
(`removing`|`dead`) and `stopped()`. New `of(leaseId)` and `outsideLeases()`
(for housekeeping, below). Look must: report an unanswered container RUNNING
or STARTING, without memory limit or resolvers; never mark a `NEVER` one
`resolversStale`; adopted volumes' `exists` under the inspect deadline.

**The inventory's per-container part, which is Look's in Go** (`e449e42`,
`0b271de`): an exited container that `LeaseLauncher.replacing(id)` is
STARTING; a finished IMAGE_BUILD (exited 0) is EXITED with its digest only
once docker gave its log (`docker logs --tail 20` under the inspect deadline):
until then RUNNING, and FAILED with `the image build ended, but docker did not
give its digest within 30 min` after `SILENT_MAX` (30 min) without one; a
build whose `imageBuild.push` is false ends without a digest. After the first
log docker does not give, no other is asked for in this look, and those are
asked last in the next (`undigested`, ordered).

**LeaseLauncher** (`cb3d718`, `e449e42`, `0b271de`): FAILED only when docker
answered that the lease cannot run, or the runner refuses it. Where docker is
silent or busy (`runner.DockerUnsettled`) the outcome is RUNNING as last seen
(`LeaseContainers.lastSeenRunning`), else STARTING with `waits for docker:
<why>`, and `Silent: true`. `SILENT_MAX` (30 min) ends the wait, only for a
lease docker answered has no container or one that does not run and is to be
started or replaced. A container made by a call that timed out is joined to
its networks and started (`resume`), not made again; a `created` one another
process made is replaced, only after docker's deadline. A replaced container
whose removal docker did not confirm is removed again each pass and the lease
says why it waits; `replacing(leaseId)` for Look. A running container docker
cannot remove never fails its lease. A pull that lost docker is tried again
within the 30 min. A container started late gets the memory granted
meanwhile. An ended lease's container is stopped and removed even when docker
does not answer an inspect of it; never ENDED before docker said it is gone.
Wrap driver start/rm with `runner.Worded`.

**The release preparer is replaced later** (`6b89bb8`, qits-4734; ported in
`launcher.go` `keepsPreparer`, `execs.WhenIdle`, `domain.go` `exited`): a
running preparer whose spec changed keeps its old container, which takes
commands and memory changes, until the new image is on the node and no
command runs or starts in it (`WhenIdle` holds the lease's exec limit around
the stop and removal alone). A failed pull leaves it running (WARN
`keeps lease <id>'s old container: could not pull ...`); one that cannot be
looked into for `UnreadMax` (5 min) in a row is replaced all the same. An
`exec-exited` of a kept lease kicks its lane. The wait is the lease's own:
the pull runs off the convergence, so no other lease's lane and no node-wide
lock waits for it. Unlike the Java, a failed pull of a kept preparer does not
also log `could not converge lease`, since the lease does not fail. Tests:
`preparer_test.go` (the three new `EstateReconcileTest` cases, plus the
unread clock resetting), `execs_test.go`
`TestAnIdleActRunsOnlyWhileNoCommandRunsOrStartsInTheContainer`.

**LeaseExecs** (`c0f4c07`, `9ae2c66`, `08547f6`): `watches(pid)` -> implement
`Watches(pid int) bool` on the `Leases` value (`wiring.ExecWatchers`), true
for a watcher's `docker exec` process, so the slow-call log skips it. The
STATES script: a process that is gone is looked at for its `exit` once more
before FAILED (`ended()` helper); an `exit` whose first field is not a number
is no exit code (not a success); `pid` is written to `pid.tmp` and moved into
place; a gone process with `cancelled` is CANCELLED. Tests: the new cases in
`LeaseExecsTest`.

**ReleaseWork** (`cb3d718`, `e449e42`, `0b271de`, `66a2748`, `7e3f0ba`):
`unsure()`: when docker cannot say whether the release work volume is there
(anything but "no such volume"), no request volume is made now (HoldWorkVolumes
skips `RELEASE_WORK_KEY_PREFIX` keys with a WARN `system-runner makes the work
volume <v> later: <why>`; Converge waits silently). `bindsHeld()` (qits-4724):
every request volume the estate holds is made bound, also before the node's
first preparer; while the runner does not know its own image, none is made
(`docker did not say yet which image system-runner runs from`). Go differs
from Java here since qits-5028: no helper container makes or removes a
directory. Every `mkdir` and `rm -rf` of a request's directory is a `docker
exec` in one standing keeper per target (`qits-system-runner-release-work-keeper-<id8>`,
the runner's own image, the release work volume at `/work`, `--restart
unless-stopped`, `--network none`, the owner label and
`qits.system.runner.keeper=release-work`, no lease label). A bound work or git
volume is `docker volume create --driver local --opt type=none --opt o=bind
--opt device=<dir>` with the owner and work-key labels. On ZFS every container
exit syncs the upper filesystem (0.4-53 s on ws-proof), and the helpers were
three exits on the critical path of every release lease. The keeper is made
again when it is missing, stopped or of another image than the runner's own,
never while an rm runs in it. An exec that times out is killed in it with
`pkill -KILL -f`. Purge (`purgeOver`): an rm of the key at work in the keeper
(`docker exec <keeper> ps -o pid,args`, the image's busybox ps; never `docker
top`, which runs the docker host's ps) is waited for (`... still purges the
release work directory <key>`, unsettled words). So is a purge helper an older
runner left, found by its mount and args; a stopped one is removed. A
half-removed directory is removed again before `ensure` makes it. The leftover
sweep never removes a container with the keeper label. Tests: the new
`ReleaseWorkTest` cases, `volumes/keeper_test.go`.

**TargetVolumes** (`cb3d718`, `e449e42`): `exists(name, deadline)`;
`ensureWork`/`ensureNode` wrapped with `Worded(..., "volume create", ...)`.

**EstateReconcileTest**, the new cases to port (leases and dispatcher
together, with the fake docker): `aContainerDockerDoesNotAnswerForNeitherHoldsTheReportUpNorIsTakenForGone`,
`aContainerNeverReadIsReportedAsDockerListsIt`,
`aRestartWhileDockerAnswersNothingFailsNoRunningLease`,
`aContainerDockerListsAsRunningIsNotFailedBecauseItWasLastReadAsCreated`,
`aSilentVolumeInspectLeavesARunningLeaseAlone`,
`aSilentRemovalOfAReplacedContainerIsNeitherAFailureNorTheLeasesExit`,
`aContainerMadeAfterTheDeadlineIsStartedAndNotMadeAgain`,
`aLeaseDockerDoesNotMakeForHalfAnHourFails`,
`aContainerAnotherRunnerMadeAndNeverStartedIsMadeAgain`,
`aFinishedImageBuildIsNotReportedBeforeDockerGaveItsDigest`,
`aNeverStartedContainerWhoseRemovalIsSlowIsNotReportedAsExited`,
`aDeadContainerIsNoFinishedBuildAndFailsTheLeaseOnlyAfterHalfAnHour`,
`aStartAnOverloadedDockerGaveUpOnIsTriedAgain`,
`aRunningContainerDockerCannotRemoveIsNeverFailed`,
`aPullThatLostDockerIsTriedAgainForHalfAnHour`,
`aBuildWhoseLogDockerDoesNotGiveHoldsUpNoOtherAndFailsAfterHalfAnHour`,
`aPushWithoutADigestIsNoBuiltImageButABuildThatPushesNothingEnds`,
`aContainerStartedLateHasTheMemoryGrantedMeanwhile`,
`aRequestsVolumeIsNotMadePlainWhileDockerDoesNotSay`,
`aRequestHeldBeforeTheNodesFirstPreparerIsReachedByIt`,
`aLeaseNetworkDockerCannotSayAboutKeepsTheLeaseWaitingWithDockersWords`;
plus `LeaseContainersTest`'s and `ReleaseWorkTest`'s new cases.

### housekeeping — changes since fb7405e

**Reconcile replaces OwnResources.reconcile** (`cb3d718`; Java
`SystemRunnerDomain.removeOutside`/`removeStrays`/`remove`). `Reconcile(ctx,
listed)` must: for every lease container whose lease is not listed, grouped
by lease, skip the lease when docker did not answer an inspect of any of its
containers (wait for the next estate); else stop each running one first
(graceful, so `rm -f` is no SIGKILL; "not found" is fine), then remove every
container of that lease (`ps -a` by the work label `=<lease>`). Every removal
logs the container's last output first (`logs --tail 200`, 16 KiB, under the
docker deadline) in `system-runner removed container <id>, <why>; its last
output was:\n...`, since the removal destroys the only copy; a failed
removal that is not "not found" is a WARN. Then the strays: the runner's own
containers (owner label) that carry no work label are removed only once seen
for `max(10 min, 2 x docker deadline)` (`STRAY_AFTER`), remembered by id
across estates, so a helper at work is left alone. One with the keeper label
(`qits.system.runner.keeper`, the release work keeper, qits-5028) is never a
stray. A listing docker does not
answer removes nothing this time (`system-runner removes no other leftover
this time: ...`). Test: `EstateReconcileTest.aContainerOfTheRunnersThatBelongsToNoLeaseIsRemovedOnlyAfterAWhile`
and the removal parts of `aContainerDockerDoesNotAnswerForNeitherHoldsTheReportUpNorIsTakenForGone`.

**Purge** (`cb3d718`, `e449e42`): the release work directory's purge goes
through ReleaseWork (leases); its rm runs in the release work keeper (qits-5028) and the
directory is not made again before the purge is over (see leases). Where the
Go purge calls into the release work, use the leases area's function for it
rather than a second copy.

**Helper containers** (qits-4386, `4188eaa`): a helper made under a `-<n>`
name after a timeout carries the owner label, so the stray sweep above
removes what is left of it; housekeeping must not remove one younger than
`STRAY_AFTER`.

### edge — changes since fb7405e

**NodeTunnelUpdate.leave** (`ee5fc49`, qits-4390): implement
`LeaveNetwork(ctx)` on the Edge value (`dispatch.NetworkLeaver`); the
dispatcher calls it last in `OnDecommission`. It stops the update rounds and
waits up to 60 s (`LEAVE_WAIT`) for one under way (both use the helper's one
name), then asks whether another target's runner is on the node (`docker ps`
filtered by the process label, format `{{.Label "<process label>"}}`, any value
other than this runner's id); unknown (docker failed) or yes -> WARN and leave
the tunnel running. Else the helper in mode `leave` runs `systemctl disable
--now qits-node-tunnel` (script: `leave` is also an `absent` exit 0; exit 12
`could not disable`), INFO `system-runner took its node off the private
network: <stdout>`, or WARN with the manual command. Never panics. Only a
DELETED target leaves: a revoked credential does not. Tests: the new
`NodeTunnelUpdateTest` cases and `EstateReconcileTest.aDecommissionReachesTheNodesTunnel`.

**NodeTunnelUpdate** (`e449e42`, `0b271de`): a helper that holds the fixed
name and cannot be swapping (it does not run, or its mode only reads) is a
leftover and is removed first (`leftover`, by `<state>|<args JSON>`), by its
id, and by force only when it is a read; one that runs and changes the host
is never removed. More of docker's words are no answer (`runner.DockerUnsettled`).

**NodeTunnelFile** (`e449e42`): a restore whose helper docker did not run
(exit not in 10, 11, 21) is tried again first thing in the next round, unless
the tunnel's DNS answers by then; the ERROR says `it tries again in the next
round`. Test: `NodeTunnelFileTest`'s new cases.

**PlatformDns** (`e449e42`, `0b271de`): a `network inspect qits-private` that
fails with anything but `not found|no such network` (case-insensitive) counts
as the overlay (the lease waits with docker's words); only "not found" means
the node has none. Test: `PlatformDnsTest`'s new case.

### nodemirror — changes since fb7405e

**NodeMirrorPlane** (`4188eaa`, `e449e42`, `0b271de`, qits-4386/4383): a
probe docker did not run (timeout or `runner.DockerSilent`) says nothing
about the mirror: when the mirror's container was healthy and reached before
for this build at this gateway, it is taken as reached, else asked again;
the check reports unknown, never unhealthy, and the routing stays. A refused
probe is not taken as reached after a timeout. Helpers (routing writer,
probe) run under their fixed name, or `<base>-<n>` while a container under
that name may be left by a call that timed out or by an earlier process; such
a `-<n>` one carries the owner label. Left helpers are removed after the
routing (`removeLeftHelpers`, a few looks, never waited for), and a file a
left writer may have written over is written again at the next look. A
second write of the same routing content withdraws nothing; a write is
skipped when this process already wrote exactly that and nothing may have
written over it. Tests: the new `NodeMirrorPlaneTest` cases.

### facts — changes since fb7405e

**MemorySampler / CgroupMemory / NodeMemory** (`c0f4c07`, `e449e42`,
qits-4386): beside the load the node reports `cpuPressureSomeAvg10` (PSI
`cpu`, `some avg10`) and `ioPressureFullAvg60` (PSI `io`, `full avg60`): the
node's own cgroup's `cpu.pressure`/`io.pressure` under the host cgroup root,
else `settings.Cgroup.Pressure("cpu"|"io")`. Each rounded to one decimal and
moved only by 5 points or more (`PRESSURE_STEP`, as `coarseLoad` with another
step); null where the kernel has no PSI, and both count in "all null -> no
node facts". `CgroupMemory.pressure(file, line, window)` generalises
`pressureFullAvg300`, matching the first field exactly; every read value goes
through `measure` (negative, NaN, infinite -> null), the load too. Tests: the
new `MemorySamplerTest` cases (pressure parse incl. `NaN`/`Infinity`/`-1.0`).
**Blocked on qits-system-golib**: `protocol.NodeMemory` (v0.20261222.125305)
has no `CPUPressureSomeAvg10`/`IOPressureFullAvg60` and its codec writes no
such keys; the Java protocol appended both last (`SystemRunnerCodec`,
golden frame `inventory-memory-facts.json`). Until golib carries them, read
and step them but they cannot reach the wire.

### buildplane — changes since fb7405e

**BuildPlane** (`cb3d718`): the builder's stamp inspect, which the inventory
waits for, runs under `min(10 s, docker deadline)` (`inspectDeadline`).

### signin — changes since fb7405e

None in the area. Sign-in `docker run -i` calls are excluded from the slow-call
log by `runner.DockerVerb` already.

## Review: lane faults against qits-4383 (findings 1 to 13)

An independent review of the Go runner (at `5b9764b`) against the four
qits-4383 review rounds of the Java (`ticket/qits-4383`, `ee6790a`) found lane
faults the Java's serial `origin/main` never had. Its 14 tests are
`internal/leases/rv_test.go`, `internal/dispatch/rv_test.go` and
`internal/runner/rv_test.go` (`TestRv...`), kept as the review wrote them.
The behaviour is the Java's; the structure stays Go's: each lease converges
on its own lane, and memory changes and ends never wait for a making turn.

| # | Fault | Fix | Tests |
|---|---|---|---|
| 1 | A look over a refresh read the stopped container as EXITED once `replacing` was cleared | `containers.Changing/Settled/Unchanged` (Java `changing/settled/unsettled`): a sequence per listing; a container being changed, or changed since the listing began, is answered as last read and not inspected, also when its change began during its inspect. The launcher marks every stop/rm, create/start and end | `TestRvALookOverAReplacementNeverSaysExited`; `containers/changing_test.go` |
| 2 | Close and SIGTERM cut every job at once; the successor read a cut replacement as EXITED 143 | `lanes.WithFinishing` + `Lanes.Finish`: on `Dispatcher.Close` new jobs are refused, queued ones skipped, the running job of a `lease/`, `node/work-volumes` or `node/purge` lane finishes for one docker deadline (`wiring.Run` waits that long plus 10 s), the rest is cut at once; a SIGTERM no longer cuts those lanes; a decommission still cuts all. `Launcher.Replaces` (Java `replaces()`): an exited container of another spec, mounts or generation than the estate's RUNNING entry is STARTING. The dispatcher reports no exit before the first estate. Go-only: the replacements under way are kept in the state file `lease-replacements`, so the next Go runner reports the stopped container STARTING and finishes the replacement even when the entry is its own again | `TestRvCloseLetsALaneFinishItsWork`, `TestRvACutReplacementIsNotTheLeasesExit`; `lanes/finish_test.go`, `leases/replacing_test.go`, `dispatch/handover_test.go` |
| 3 | STARTING without a detail (first convergence under way, or an old listing) | `Dispatcher.startingWhy`: the lane's own STARTING reason, else "its container is being made" while its lane works or worked since the listing began (`listing.began`), else "its container is not started yet" / "it has no container yet". Never nil | `TestRvALeaseBeingMadeSaysWhyItWaits`, `TestRvAnOldListingOfALeaseJustMadeSaysWhyItWaits`; `dispatch/waits_test.go` |
| 4 | No limit on makings | `leases.Turns` (Java `LeaseLanes` turns): 3 makings, one per work volume (with a request's git volume), one image build (the builder); taken in `Launcher.run` before the old container goes and before create touches a volume, and before a made container is started. Never blocking: STARTING "waits for its turn to be made", silent, SilentMax standing still (`waited`), the pull started all the same; given in the order asked and the lease kicked. A turn ends with its convergence (`Turns.Run`); one not asked for again, or whose lane does not run within `GivenFor` (2 min, a skipped convergence), is dropped. Purges stay one lane. Inspects capped at 16 (`containers.InspectsAtOnce`; one that gets none within its deadline did not answer) | `TestRvMakingsAtOnce`; `leases/turns_test.go`, `containers/inspects_test.go` |
| 5 | A purge removed the directory of a new hold | `Purger` asks `StillPurged` (newest estate) before each volume, says `ReleaseWorkPurging` before docker is asked; `ReleaseWork` counts holds per key, and `Remove` keeps the directory and the git volume when the key was held since the purge began (git volume under its own lock, which `EnsureGit` takes too). Differs from the review's "hold the key's lock over the whole purge": that would keep the new hold waiting, and the review's own test wants it made meanwhile | `TestRvAPurgeNeverRemovesTheDirectoryOfANewHold`; `volumes/purging_test.go`, `housekeeping/purgeguard_test.go`, `leases/purges_test.go` |
| 6 | After a late volume rm the runner believed the volume there | `Purging` forgets made/plain and marks the directory half removed (Java `purging`); only docker's clear refusal undoes it (`Kept`). While half removed `Ensure` asks docker every time (Java `found`); `HoldWorkVolumes` forgets a request volume docker does not list (`NotListed`) | `TestRvAVolumeDockerRemovedLateIsMadeAgain`; `volumes/purging_test.go` |
| 7 | A lease ended while being made was reported ENDED, or missing | while its lane works or worked since the listing began, an ENDED entry, and a lease no longer listed, is STARTING "its container is being made" | `TestRvALeaseEndedWhileItIsMadeIsNotReportedEnded`; `TestALeaseNoLongerListedIsStartingWhileItsContainerIsMade` |
| 8 | A cancel before the first estate removed a running lease | `convergeLease` does nothing before an estate came on this connection | `TestRvACancelBeforeTheFirstEstateRemovesNothing` |
| 9 | Work went on from a lost connection's estate | `OnSessionLost` forgets that an estate came (Java `estateThisSession`), so the check of 8 holds | `TestRvNothingIsMadeFromAnEstateOfALostConnection`; `TestTheNextConnectionsEstateConvergesAgain` |
| 10 | A workspace waited for a release volume's docker trouble | `ReleaseWork.BindsWhy/BindsHeldWhy` return the caller's own reason; `create` asks only for a request's key | `TestRvAWorkspaceDoesNotWaitForAReleaseVolume`; `TestBindsSaysWhyOfItsOwnCall` |
| 11 | A held request's lease, quicker than `node/work-volumes`, made it plain | for a key the estate holds, `create` uses `BindsHeld` and `Ensure` | `TestRvAHeldRequestVolumeIsBoundWhenItsLeaseIsQuicker` |
| 12 | A slow overlay join failed the lease | `attaching to network failed ... deadline exceeded` is unsettled | `TestRvASlowOverlayJoinIsUnsettled`; `runner/overlay_test.go` |
| 13 | A kept preparer whose looks timed out was replaced after 5 min, with commands in it | `ShrinkWait.Unanswered` (timed out, docker not reached, backed off); `keepsPreparer` counts only looks docker answered with an error, and the time up to an unanswered look is not counted | `leases/unread_test.go` |

Of 14 to 19, 15 (the purge list is a snapshot) is closed by `StillPurged`
and 19 (a builder replaced between two image builds) by the image builds'
single turn; the others stand.

## Second review: the fixes for the lane faults (N1 to N7)

A second review read the fixes above (`ccc158c`..`b4f061e`, released as
`2026.1222.175054`) and found two faults to fix before ws-proof (N1, N2) and
five that could follow (N3 to N7). Its seven tests are
`internal/leases/rv2_test.go` and `internal/dispatch/rv2_test.go`
(`TestRv2...`), kept as the review wrote them; its test for N7 is commented
"N5" there. The one change to an existing test is the helper `marks()` in
`leases/replacing_test.go`, which now reads the lease ids out of the new
format of the file.

| # | Fault | Fix | Tests |
|---|---|---|---|
| N1 | `lease-replacements` held lease ids alone, so a stale mark (Go cut off, Java finished the replacement, Go back; or a successor that read the file while its predecessor was replacing) stopped and removed the healthy container made in the marked one's place | `Launcher.replacing` maps a lease to the id of the container that goes; the file holds one `<lease id>@<container id>` a line. `loadReplacing` drops every line that names no container (the old ids-only format, read as "no mark", and the file is rewritten without them); `run` honours a mark only for the container it names (`honoursMark`, short and full ids compare by prefix, `sameContainer`) and drops it otherwise; `Domain.Look` reports a stopped container STARTING only for a mark of its own id (`Replacing(lease, container)`). So a successor's in-memory mark can never outlive the replacement its predecessor finished: the container made has another id. The `@` makes a runner of the old format drop these lines too, rather than read them as lease ids | `TestRv2AStaleMarkRemovesNoHealthyWorkspace`, `TestRv2AMarkReadDuringAReplacementRemovesNotTheNewContainer`; `leases/marks_test.go` (the format, an old-format file removes nothing and is dropped for a running and a stopped container, a mark of another container is dropped, one of its own is honoured, `sameContainer`) |
| N2 | `Quiescent` was `Busy() == 0` over all lanes, so on a slow docker the next inventory look was always queued before the last ended, and the runner never handed over and stayed draining | `Lanes.Idle(counts)`; `Dispatcher.Quiescent` counts only the lanes that change the node (`changesNode`): `lease/`, `exec/`, `docker/`, `node/converge`, `node/work-volumes`, `node/purge`, `node/mirror`, `node/buildplane`, `signin`. `report`, `usage`, `health` and `node/warm` are not counted (`readsOnly`). A key added later counts until it is named in `readsOnly`: waiting on a lane that reads only costs a later hand-over, and only one busy all the time keeps it off; not waiting on one that changes the node would start the successor in the middle of that change | `TestRv2ASlowLookDoesNotKeepTheRunnerFromHandingOver`, `TestRv2ControlAQuickLook`; `dispatch/quiescent_test.go` (every lane key's side, a convergence under way is not quiescent), `lanes/idle_test.go` |
| N3 | An ENDED lease converged again (every estate converges every listed lease) was reported STARTING ("being made") | `inventoryOf`: an unlisted entry whose last outcome is ENDED and whose entry is still ENDED is ENDED; the "being made" guard still holds for one whose end is converged for the first time | `TestRv2AnEndedLeaseStaysEndedWhileItIsConvergedAgain`; `dispatch/ended_test.go` |
| N4 | `noEstate` was read when the report was built, so an estate that came during the first look let an exit read without one go out as EXITED | `listing.noEstate`, read in `look()` before the listing | `TestRv2AnEstateDuringTheFirstLookMakesNoExit` |
| N5 | The successor removed its predecessor after one minute, while the predecessor's grace is a docker deadline (2 min) and more | `selfupdate.PredecessorWaitFor`: the docker deadline plus 30 s, a minute at least (150 s by default), set by `New` (`WithTiming` still overrides). Not done: holding the successor's lease lanes while the predecessor runs; both runners still converge for that time, as the review traced without a lost lease | `selfupdate/predecessorwait_test.go` |
| N6 | A running kept preparer asked for a making turn before `keepsPreparer`, so with three makings under way its memory change and the check of its image waited | `run`: a running preparer of another spec goes to `keepsPreparer` before any turn; its `replace` takes the turn (`inTurn`) and reports false without one. Kept, or waiting for the turn (`preparerWaits`: STARTING `waits for its turn to be made`, it runs on and is kicked when a turn is free), it is resized | `TestRv2AKeptPreparersMemoryDoesNotWaitForATurn`, `TestRv2ControlAKeptPreparersMemoryIsSet`; `leases/keptpreparer_test.go` (`...WaitsForItsTurnAndTakesItsMemoryMeanwhile`) |
| N7 | A kept preparer whose looks always timed out was never replaced, logged once at INFO | `execs.WhenIdle` gives each look after one that timed out twice the time (`limit.longer`, `LongerLooks` = 4: 8 s up to 128 s, docker's own deadline), so a slow docker answers one in the end and the preparer is replaced only when nothing is seen to run in it. A docker that answers no look at all is warned of once after `UnansweredWarn` (15 min) and the preparer is replaced after `UnansweredMax` (1 h) with a WARN `replaces lease <id>'s container: docker answered no look into it for 60 min`: one that answers no 2-minute exec for an hour cannot start a release step in it either, and every release request of the node waits for the new image meanwhile. A look that finds a command, or that docker answers, resets the count | `TestRv2APreparerWhoseLooksAlwaysTimeOutIsReplacedSomeDay`; `leases/keptpreparer_test.go` (a slow docker answers a longer look, a silent one is kept an hour and warned of once), `execs/longer_test.go`; finding 13's `leases/unread_test.go` unchanged |

Compared with the review's proposals: N1 keeps the file rather than dropping
it, with the container's id; N2 also counts `exec/`, `docker/`,
`node/mirror`, `node/buildplane` and `signin`, which change the node and are
not periodic; N7's bound is an hour of no answer, after looks that grew to
docker's deadline. Before ws-proof the review's advice to delete
`lease-replacements` before Go is set again is no longer needed: an old file
is read as no marks.

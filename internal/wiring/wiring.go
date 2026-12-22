// Package wiring builds the runner from its parts: the shared environment, one
// constructor per area, the dispatcher, the node lifecycle and the session.
//
// AREA AGENTS: porting an area means replacing exactly one constructor below
// (newLeases, newHousekeeping, ...) with the real implementation's. Nothing
// else in this file, the session or the dispatcher needs to change. Keep the
// constructor's signature; add what your area needs from other areas as
// parameters only when docs/PORTING.md says so.
package wiring

import (
	"context"
	"log/slog"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/buildplane"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/dispatch"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/edge"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/facts"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/housekeeping"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/otlp"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/selfupdate"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/session"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/signin"
)

// --- one constructor per area: the seams -------------------------------------------------------

func newLeases(env runner.Env, areas ...any) leases.Leases {
	l, err := leases.New(env, leases.DepsOf(areas...))
	if err != nil {
		env.Log.Error("system-runner cannot start its leases: " + err.Error())
		return leases.NewStub(env)
	}
	return l
}

func newHousekeeping(env runner.Env, l leases.Leases, passes []runner.HousekeepingPass) housekeeping.Housekeeping {
	var opts housekeeping.Options
	if wv, ok := l.(housekeeping.WorkVolumes); ok {
		opts.WorkVolumes = wv
	}
	return housekeeping.New(env, passes, opts)
}

func newBuildPlane(env runner.Env) buildplane.BuildPlane { return buildplane.NewStub(env) }

func newNodeMirror(env runner.Env) nodemirror.NodeMirror { return nodemirror.NewStub(env) }

func newEdge(env runner.Env) edge.Edge { return edge.New(env, edge.Options{}) }

func newSignIns(env runner.Env, registry signin.Registry) signin.SignIns {
	return signin.New(env, signin.Options{Registry: registry})
}

func newFacts(env runner.Env, shipper otlp.Shipper) facts.Facts {
	nr, _ := shipper.(facts.NodeRecorder) // the node's kernel and docker records ship with the runner's logs
	return facts.New(env, facts.Options{Records: nr})
}

func newOtlp(env runner.Env) otlp.Shipper { return otlp.New(env, otlp.Options{}) }

func newSelfUpdate(env runner.Env, quiescent func() bool,
	networking func(context.Context) runner.SuccessorNetworking) selfupdate.SelfUpdate {
	return selfupdate.New(env, quiescent, networking)
}

// Helper is the decommission helper's mode.
var Helper selfupdate.Helper = selfupdate.RunHelper

// --- assembly ----------------------------------------------------------------------------------

// Runner is the assembled process.
type Runner struct {
	Env        runner.Env
	Runtime    *session.Runtime
	Dispatcher *dispatch.Dispatcher
	Shipper    otlp.Shipper
	// SlowCalls logs the docker calls over 5 s while Run runs (qits-4386).
	SlowCalls *runner.SlowDockerCalls
}

// ExecWatchers is what the leases area implements to keep its exec watchers'
// docker calls, open for as long as a command runs, out of the slow-call log
// (Java: LeaseExecs.watches). Optional: without it every call is timed.
type ExecWatchers interface {
	Watches(pid int) bool
}

// sessionRef forwards to the runtime once it exists, so the areas built before
// it hold a Session that is always the current one.
type sessionRef struct{ rt *session.Runtime }

func (s *sessionRef) Send(ctx context.Context, f protocol.Frame) error {
	if s.rt == nil {
		return runner.ErrNotConnected
	}
	return s.rt.Send(ctx, f)
}
func (s *sessionRef) Taken(id runner.LeaseID) {
	if s.rt != nil {
		s.rt.Taken(id)
	}
}
func (s *sessionRef) Released(id runner.LeaseID) {
	if s.rt != nil {
		s.rt.Released(id)
	}
}
func (s *sessionRef) Held() []runner.LeaseID {
	if s.rt == nil {
		return nil
	}
	return s.rt.Held()
}
func (s *sessionRef) Quarantined() bool { return s.rt != nil && s.rt.Quarantined() }
func (s *sessionRef) Connected() bool   { return s.rt != nil && s.rt.Connected() }
func (s *sessionRef) Bearer(ctx context.Context) (string, error) {
	if s.rt == nil {
		return "", runner.ErrNotConnected
	}
	return s.rt.Bearer(ctx)
}

// Options is what Build needs beyond the settings.
type Options struct {
	Version string
	Log     *slog.Logger
	// Docker replaces the production docker (tests).
	Docker *runner.Docker
	Host   *session.HostFacts
	Timing *dispatch.Timing
}

// Build assembles the runner for s and r.
func Build(ctx context.Context, s settings.Settings, r settings.Runner, o Options) (*Runner, error) {
	ref := &sessionRef{}
	dockerHandle := o.Docker
	if dockerHandle == nil {
		dockerHandle = runner.NewDocker(s)
	}
	var d *dispatch.Dispatcher
	env := runner.Env{
		Settings: s, Runner: r, Version: o.Version, Docker: dockerHandle, Log: o.Log, Session: ref,
		Now: time.Now,
		Kick: func(ids ...runner.LeaseID) {
			if d != nil {
				d.Kick(ids...)
			}
		},
		Report: func(force bool) {
			if d != nil {
				d.Report(force)
			}
		},
	}
	e := newEdge(env)
	shipper := newOtlp(env)
	f := newFacts(env, shipper)
	// The leases pull their images with the runner's own client pair, as the self-update does.
	registry := selfupdate.NewRegistryLogin(dockerHandle, selfupdate.StateClient(s.StateDir), env.Logger("registry"))
	si := newSignIns(env, registry)
	l := newLeases(env, e, f, registry, si) // FirstRun comes from the sign-ins
	areas := dispatch.Areas{
		Leases:       l,
		Housekeeping: newHousekeeping(env, l, l.Passes()),
		BuildPlane:   newBuildPlane(env),
		NodeMirror:   newNodeMirror(env),
		Edge:         e,
		SignIns:      si,
		Facts:        f,
	}
	timing := dispatch.DefaultTiming()
	if o.Timing != nil {
		timing = *o.Timing
	}
	d = dispatch.New(ctx, env, areas, timing)
	if err := d.RegisterHealthChecks(); err != nil {
		return nil, err
	}
	su := newSelfUpdate(env, d.Quiescent, d.SuccessorNetworking)
	host := session.ReadHostFacts()
	if o.Host != nil {
		host = *o.Host
	}
	rt := session.New(session.Options{
		Settings: s, Version: o.Version, Domain: d,
		Lifecycle: lifecycle{su: su, hk: areas.Housekeeping},
		Log:       o.Log, Host: host,
		OnBearer: func(ctx context.Context, bearer func(context.Context) (string, error)) {
			shipper.Start(ctx, bearer)
		},
	})
	ref.rt = rt
	var quiet func(pid int) bool
	if w, ok := l.(ExecWatchers); ok {
		quiet = w.Watches
	}
	slow := runner.NewSlowDockerCalls(env.Logger("docker"), s.DockerBinary, quiet,
		runner.SlowDockerCall, runner.SlowDockerEvery)
	return &Runner{Env: env, Runtime: rt, Dispatcher: d, Shipper: shipper, SlowCalls: slow}, nil
}

// Run runs the session until the process should end, then stops the domain.
func (r *Runner) Run(ctx context.Context) int {
	if r.SlowCalls != nil {
		r.SlowCalls.Start()
		defer r.SlowCalls.Close()
	}
	code := r.Runtime.Run(ctx)
	stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r.Dispatcher.Close(stopCtx)
	r.Shipper.Stop(stopCtx)
	return code
}

// lifecycle is the node lifecycle: selfupdate's half and housekeeping's.
// Java: NodeLifecycle.onDocker.
type lifecycle struct {
	su selfupdate.SelfUpdate
	hk housekeeping.Housekeeping
}

func (l lifecycle) Upgrade(ctx context.Context, u protocol.Upgrade)    { l.su.Upgrade(ctx, u) }
func (l lifecycle) Retire(ctx context.Context, r protocol.Retire) bool { return l.su.Retire(ctx, r) }
func (l lifecycle) Leave(ctx context.Context)                          { l.su.Leave(ctx) }

// FirstAck sweeps the predecessors first, so the leftover-image sweep finds them gone.
func (l lifecycle) FirstAck(ctx context.Context) {
	l.su.RemovePredecessors(ctx)
	l.hk.Start(ctx)
}

func (l lifecycle) Halt() {
	l.su.Halt()
	l.hk.Stop()
}

func (l lifecycle) Decommission(ctx context.Context, teardown []runner.TeardownItem) {
	l.su.Decommission(ctx, teardown)
}

// The leases area answers the purges' questions; a change that breaks it fails the build.
var _ housekeeping.WorkVolumes = (*leases.Domain)(nil)

// What the leases pick out of the other areas through leases.DepsOf; a change
// that breaks one fails the build instead of silently dropping the dependency.
var (
	_ leases.Resolvers   = (*edge.Area)(nil)
	_ leases.Networking  = (*edge.Area)(nil)
	_ leases.Registry    = (*selfupdate.RegistryLogin)(nil)
	_ leases.FirstRun    = (*signin.Area)(nil)
	_ leases.KVMDevices  = (*facts.Area)(nil)
	_ facts.NodeRecorder = (*otlp.Area)(nil)
	_ signin.Registry    = (*selfupdate.RegistryLogin)(nil)
)

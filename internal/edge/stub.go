package edge

import (
	"context"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

const area = "edge"

// Stub is the not-yet-ported area: docker's default networking everywhere.
type Stub struct {
	env  runner.Env
	once runner.WarnOnce
}

// NewStub is the stub.
func NewStub(env runner.Env) *Stub { return &Stub{env: env} }

var _ Edge = (*Stub)(nil)

func (s *Stub) Start(context.Context) {
	s.once.Warn(s.env.Logger(area), runner.NotPorted(area, "node tunnel update and conntrack sweep").Error())
}
func (s *Stub) Stop() {}
func (s *Stub) SuccessorNetworking(context.Context) runner.SuccessorNetworking {
	return runner.SuccessorNetworking{None: true}
}
func (s *Stub) Resolvers(context.Context) []string { return nil }
func (s *Stub) Checks() []runner.HealthCheck {
	return []runner.HealthCheck{notPortedCheck("network"), notPortedCheck("resolvers")}
}

func notPortedCheck(name string) runner.HealthCheck {
	return runner.HealthCheckFunc{CheckName: name, Fn: func(context.Context) runner.CheckResult {
		return runner.CheckResult{OK: false, Detail: runner.NotPorted(area, "the "+name+" check").Error()}
	}}
}

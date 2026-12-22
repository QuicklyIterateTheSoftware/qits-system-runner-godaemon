package buildplane

import (
	"context"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

const area = "buildplane"

// Stub is the not-yet-ported area.
type Stub struct {
	env  runner.Env
	once runner.WarnOnce
}

// NewStub is the stub.
func NewStub(env runner.Env) *Stub { return &Stub{env: env} }

var _ BuildPlane = (*Stub)(nil)

func (s *Stub) OnAck(context.Context, protocol.Ack) {
	s.once.Warn(s.env.Logger(area), runner.NotPorted(area, "the build plane").Error())
}
func (s *Stub) Checks() []runner.HealthCheck {
	return []runner.HealthCheck{runner.HealthCheckFunc{CheckName: "buildkit", Fn: func(context.Context) runner.CheckResult {
		return runner.CheckResult{OK: false, Detail: runner.NotPorted(area, "the buildkit check").Error()}
	}}}
}
func (s *Stub) Teardown() []runner.TeardownItem { return nil }
func (s *Stub) Stop()                           {}

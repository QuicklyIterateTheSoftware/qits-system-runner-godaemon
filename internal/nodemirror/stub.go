package nodemirror

import (
	"context"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

const area = "nodemirror"

// Stub is the not-yet-ported area: a mirror asked for is reported not ported.
type Stub struct {
	env  runner.Env
	once runner.WarnOnce
}

// NewStub is the stub.
func NewStub(env runner.Env) *Stub { return &Stub{env: env} }

var _ NodeMirror = (*Stub)(nil)

func (s *Stub) Converge(_ context.Context, ack protocol.Ack) {
	if ack.NodeMirror != nil && ack.NodeMirror.Any() {
		s.once.Warn(s.env.Logger(area), runner.NotPorted(area, "the node mirror").Error())
	}
}
func (s *Stub) Checks() []runner.HealthCheck {
	return []runner.HealthCheck{runner.HealthCheckFunc{CheckName: "nodeMirror", Fn: func(context.Context) runner.CheckResult {
		return runner.CheckResult{OK: false, Detail: runner.NotPorted(area, "the nodeMirror check").Error()}
	}}}
}
func (s *Stub) Teardown() []runner.TeardownItem { return nil }
func (s *Stub) Stop()                           {}

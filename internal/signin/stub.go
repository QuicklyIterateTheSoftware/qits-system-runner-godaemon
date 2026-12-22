package signin

import (
	"context"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

const area = "signin"

// Stub is the not-yet-ported area: a sign-in fails at once, saying why.
type Stub struct {
	env  runner.Env
	once runner.WarnOnce
}

// NewStub is the stub.
func NewStub(env runner.Env) *Stub { return &Stub{env: env} }

var _ SignIns = (*Stub)(nil)

func (s *Stub) warn(what string) string {
	msg := runner.NotPorted(area, what).Error()
	s.once.Warn(s.env.Logger(area), msg)
	return msg
}

func (s *Stub) OnAck(context.Context, protocol.Ack) {}
func (s *Stub) ScheduleProbe(time.Duration)         { s.warn("the login probe") }

func (s *Stub) SignIn(ctx context.Context, in protocol.SignIn) {
	detail := s.warn("sign-in")
	_ = s.env.Session.Send(ctx, protocol.SignInProgress{SignInID: in.SignInID, Harness: &in.Harness,
		State: protocol.SignInFailed, Detail: &detail})
}

func (s *Stub) Code(context.Context, protocol.SignInCode)     { s.warn("sign-in codes") }
func (s *Stub) Cancel(context.Context, protocol.SignInCancel) {}
func (s *Stub) StopAll(string)                                {}
func (s *Stub) Checks() []runner.HealthCheck {
	return []runner.HealthCheck{runner.HealthCheckFunc{CheckName: "login", Fn: func(context.Context) runner.CheckResult {
		return runner.CheckResult{OK: false, Detail: runner.NotPorted(area, "the login check").Error()}
	}}}
}
func (s *Stub) Teardown() []runner.TeardownItem { return nil }
func (s *Stub) Stop()                           {}

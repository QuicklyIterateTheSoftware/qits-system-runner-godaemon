package leases

import (
	"context"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

const area = "leases"

// Stub is the not-yet-ported area: every lease reports FAILED with a detail
// saying so, every exec is FAILED, nothing on the node is touched.
type Stub struct {
	env  runner.Env
	once runner.WarnOnce
}

// NewStub is the stub over env.
func NewStub(env runner.Env) *Stub { return &Stub{env: env} }

var _ Leases = (*Stub)(nil)

func (s *Stub) warn(what string) error {
	err := runner.NotPorted(area, what)
	s.once.Warn(s.env.Logger(area), err.Error())
	return err
}

func (s *Stub) Running(context.Context) ([]runner.LeaseID, error) {
	return nil, s.warn("listing the running leases")
}

func (s *Stub) OnAck(context.Context, protocol.Ack) error {
	return s.warn("slot planning, node volumes and pre-pulls")
}

func (s *Stub) Estate(context.Context, protocol.Estate) error {
	return s.warn("the estate's node-level work")
}

func (s *Stub) HoldWorkVolumes(_ context.Context, e protocol.Estate) error {
	if len(e.WorkVolumes) == 0 {
		return nil
	}
	return s.warn("making work volumes")
}

func (s *Stub) Converge(_ context.Context, entry protocol.LeaseEntry, _ protocol.SlotImages) Outcome {
	if entry.Desired == protocol.DesiredEnded {
		return Outcome{State: protocol.LeaseEnded}
	}
	detail := s.warn("lease convergence").Error()
	return Outcome{State: protocol.LeaseFailed, Failed: true, Detail: &detail}
}

func (s *Stub) Remove(context.Context, runner.LeaseID) Outcome {
	_ = s.warn("lease removal")
	return Outcome{State: protocol.LeaseEnded}
}

func (s *Stub) Warm(_ context.Context, images []string) {
	if len(images) > 0 {
		_ = s.warn("warm pulls")
	}
}

func (s *Stub) Look(context.Context) (Look, error) { return Look{}, nil }

func (s *Stub) Exec(_ context.Context, r protocol.Exec) protocol.ExecResult {
	detail := s.warn("exec").Error()
	return protocol.ExecResult{RequestID: r.RequestID, Status: protocol.StatusFailed, Detail: &detail}
}

func (s *Stub) StopAll(context.Context)           { _ = s.warn("stopping the leases") }
func (s *Stub) Teardown() []runner.TeardownItem   { return nil }
func (s *Stub) Passes() []runner.HousekeepingPass { return nil }
func (s *Stub) Close()                            {}

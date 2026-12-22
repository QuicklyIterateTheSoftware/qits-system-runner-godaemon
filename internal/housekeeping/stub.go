package housekeeping

import (
	"context"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

const area = "housekeeping"

// Stub is the not-yet-ported area: docker operations answer FAILED, nothing is
// cleaned or purged.
type Stub struct {
	env    runner.Env
	passes []runner.HousekeepingPass
	once   runner.WarnOnce
}

// NewStub is the stub; passes are the other areas' housekeeping passes.
func NewStub(env runner.Env, passes []runner.HousekeepingPass) *Stub {
	return &Stub{env: env, passes: passes}
}

var _ Housekeeping = (*Stub)(nil)

func (s *Stub) warn(what string) error {
	err := runner.NotPorted(area, what)
	s.once.Warn(s.env.Logger(area), err.Error())
	return err
}

func (s *Stub) Start(context.Context) { _ = s.warn("housekeeping passes") }
func (s *Stub) Stop()                 {}

func (s *Stub) Docker(_ context.Context, r protocol.Docker) protocol.DockerResult {
	msg := s.warn("docker operation " + string(r.Op)).Error()
	return protocol.DockerResult{RequestID: r.RequestID, Status: protocol.StatusFailed, Stderr: &msg}
}

func (s *Stub) HostCleanup(_ context.Context, mode *string) {
	if mode != nil {
		_ = s.warn("host cleanup")
	}
}

func (s *Stub) Reconcile(context.Context, []runner.LeaseID) error {
	return s.warn("own resources reconcile")
}

func (s *Stub) Purge(_ context.Context, e protocol.Estate) error {
	if len(e.Purges) == 0 {
		return nil
	}
	return s.warn("estate purges")
}

func (s *Stub) Usage(context.Context) *protocol.Usage { return nil }

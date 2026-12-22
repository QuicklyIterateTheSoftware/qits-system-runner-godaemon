package facts

import (
	"context"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

const area = "facts"

// Stub is the not-yet-ported area: no samples, no KVM.
type Stub struct {
	env  runner.Env
	once runner.WarnOnce
}

// NewStub is the stub.
func NewStub(env runner.Env) *Stub { return &Stub{env: env} }

var _ Facts = (*Stub)(nil)

func (s *Stub) Start(context.Context) {
	s.once.Warn(s.env.Logger(area), runner.NotPorted(area, "container events, kernel log and memory samples").Error())
}
func (s *Stub) Stop()                                           {}
func (s *Stub) KVM() bool                                       { return false }
func (s *Stub) CgroupDriver(string)                             {}
func (s *Stub) NodeMemory(context.Context) *protocol.NodeMemory { return nil }
func (s *Stub) Enrich(_ context.Context, r []protocol.LeaseReport) []protocol.LeaseReport {
	return r
}

package selfupdate

import (
	"context"
	"fmt"
	"io"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

const area = "selfupdate"

// Stub is the not-yet-ported area: an Upgrade leaves the runner draining (as
// the Java does when it cannot start a successor), a Retire is an orderly exit
// (no upgrade was ever started), a decommission removes nothing.
type Stub struct {
	env  runner.Env
	once runner.WarnOnce
}

// NewStub is the stub.
func NewStub(env runner.Env) *Stub { return &Stub{env: env} }

var _ SelfUpdate = (*Stub)(nil)

func (s *Stub) warn(what string) {
	s.once.Warn(s.env.Logger(area), runner.NotPorted(area, what).Error())
}

func (s *Stub) Upgrade(_ context.Context, u protocol.Upgrade, intake runner.Intake) {
	v := "null"
	if u.Version != nil {
		v = *u.Version
	}
	if v == s.env.Version {
		return
	}
	if intake != nil {
		intake.Drain()
	}
	s.warn("the rollover to " + v + "; the runner stays draining until it is replaced by hand")
}

func (s *Stub) Retire(context.Context, protocol.Retire) bool { return true }
func (s *Stub) Leave(context.Context)                        { s.warn("taking the restart policy away") }
func (s *Stub) Poke()                                        {}
func (s *Stub) RemovePredecessors(context.Context)           { s.warn("the predecessor sweep") }
func (s *Stub) Halt()                                        {}

func (s *Stub) Decommission(_ context.Context, teardown []runner.TeardownItem) {
	s.warn(fmt.Sprintf("the decommission helper (%d named item(s) left in place)", len(teardown)))
}

// StubHelper is the helper mode before the port: it says so and fails.
func StubHelper(_ context.Context, _ settings.Env, runnerID string, out io.Writer) int {
	fmt.Fprintln(out, HelperSay+"failed: "+runner.NotPorted(area, "the decommission helper for "+runnerID).Error())
	return 1
}

// HelperSay prefixes every line the helper writes.
const HelperSay = "qits-system-runner decommission: "

var _ Helper = StubHelper

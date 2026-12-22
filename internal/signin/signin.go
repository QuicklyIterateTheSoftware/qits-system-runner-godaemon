// Package signin is the harness logins on the target: the login probe, the
// sign-in flows the server drives, the Claude credential hand-over and first
// run, the egress credential door and the registry login.
//
// Java classes this area ports: ClaudeHandOver, ClaudeFirstRun,
// EgressCredentialDoor, LoginProbe, SignIns, SignInProcesses,
// SignInTranscript, RegistryLogin (toolkit).
package signin

import (
	"context"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// SignIns is the area's interface. Every method returns quickly; sign-in
// progress, login state and probe results are sent by the area itself through
// runner.Env.Session.
type SignIns interface {
	// OnAck takes the Ack's probe image and hands the Claude credential over
	// (ClaudeHandOver, when settings.Runner.ClaudeHandover).
	OnAck(ctx context.Context, ack protocol.Ack)
	// ScheduleProbe probes the login after d and then on its own cadence
	// (absent 5 min, present 1 h), sending loginState.
	ScheduleProbe(d time.Duration)
	// SignIn starts a harness sign-in, answered with signInProgress frames.
	SignIn(ctx context.Context, s protocol.SignIn)
	// Code hands a running sign-in its code. Never log the code.
	Code(ctx context.Context, c protocol.SignInCode)
	// Cancel ends a sign-in.
	Cancel(ctx context.Context, c protocol.SignInCancel)
	// StopAll ends every sign-in with reason (decommission).
	StopAll(reason string)
	// Checks is the area's health checks: "login".
	Checks() []runner.HealthCheck
	// Teardown is the first-run, claude credential and sign-in containers.
	Teardown() []runner.TeardownItem
	// Stop ends the area's goroutines.
	Stop()
}

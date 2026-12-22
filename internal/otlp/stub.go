package otlp

import (
	"context"
	"log/slog"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

const area = "otlp"

// Stub is the not-yet-ported area: nothing is shipped.
type Stub struct {
	env  runner.Env
	once runner.WarnOnce
}

// NewStub is the stub.
func NewStub(env runner.Env) *Stub { return &Stub{env: env} }

var _ Shipper = (*Stub)(nil)

func (s *Stub) Start(context.Context, func(context.Context) (string, error)) {
	if s.env.Settings.TelemetryURL != "" {
		s.once.Warn(s.env.Logger(area), runner.NotPorted(area, "log shipping to "+s.env.Settings.TelemetryURL).Error())
	}
}
func (s *Stub) Handler() slog.Handler { return nil }
func (s *Stub) Stop(context.Context)  {}

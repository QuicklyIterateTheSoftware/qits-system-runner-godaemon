// Package otlp ships the runner's log lines and the node's records to the
// platform's OTLP endpoint (settings.TelemetryURL), with the bearer.
//
// Java classes this area ports (runner-toolkit): OtlpShipper, OtlpLogs,
// NodeShipper, NodeShippers, and Telemetry's resource attributes.
package otlp

import (
	"context"
	"log/slog"
)

// Shipper is the area's interface.
type Shipper interface {
	// Start begins shipping with bearer once the client is registered; a
	// TelemetryURL of "" is off and Start does nothing.
	Start(ctx context.Context, bearer func(context.Context) (string, error))
	// Handler is the slog handler that queues lines for shipping; nil is none.
	// The launcher tees it beside the console handler, behind the redaction.
	Handler() slog.Handler
	// Stop flushes what it can within ctx.
	Stop(ctx context.Context)
}

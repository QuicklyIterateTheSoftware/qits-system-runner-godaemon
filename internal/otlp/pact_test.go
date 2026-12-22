package otlp

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// TestTheLogExportIsTheRequestTheJavaPactRecords pins, without pact-go (it
// needs cgo), the one interaction the Java runner's consumer pact with
// qits-observability-goservice records:
// pacts/qits-system-runner-daemon_qits-runner-javalib_qits-observability-goservice.json,
// "the log export interval: exportLogs", provider state "an empty telemetry
// buffer", driven as ToolkitDrives.logExport drives it (one line logged, the
// timer an hour out, so the stop's send is the only one).
//
// What it covers, as the pact does:
//   - method POST, path /observability/api/otel/v1/logs (settings.TelemetryPath + LogsPath
//     below the observability host);
//   - header Content-Type: application/x-protobuf;
//   - header Authorization: Bearer <token>, the runner's bearer verbatim (the pact's
//     ${authorization} provider-state generator, "Bearer qits_tok_contract-telemetry");
//   - the response is read for its status only (200), nothing of its body.
//
// Beyond the pact, which cannot match protobuf: the body is one
// ExportLogsServiceRequest, decoded by the schema's field numbers, with one
// resource, the toolkit's scope and the line that was logged.
func TestTheLogExportIsTheRequestTheJavaPactRecords(t *testing.T) {
	c := newCollector(t)
	a := newArea(t, c, Settings{16, 16, time.Hour}, nil)
	a.Start(context.Background(), token("qits_tok_contract-telemetry"))
	slog.New(a.Handler()).Info("pact-runner ships one line")
	a.Stop(context.Background())

	if len(c.methods) != 1 {
		t.Fatalf("one request, got %d", len(c.methods))
	}
	if c.methods[0] != "POST" || c.paths[0] != "/observability/api/otel/v1/logs" {
		t.Fatalf("%s %s", c.methods[0], c.paths[0])
	}
	h := c.headers[0]
	if h.Get("Content-Type") != "application/x-protobuf" {
		t.Fatalf("Content-Type %q", h.Get("Content-Type"))
	}
	if h.Get("Authorization") != "Bearer qits_tok_contract-telemetry" {
		t.Fatalf("Authorization %q", h.Get("Authorization"))
	}
	req := decode(t, c.got()[0])
	if req.scopeName != Scope || len(req.lines) != 1 || req.lines[0].body != "pact-runner ships one line" ||
		req.resourceMap()["service.name"] != "qits-system-runner" {
		t.Fatalf("%+v", req)
	}
	if !strings.HasSuffix(a.URL(), "/observability/api/otel/v1/logs") {
		t.Fatal(a.URL())
	}
}

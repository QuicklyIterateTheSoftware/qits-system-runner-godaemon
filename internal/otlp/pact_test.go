package otlp

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// TestTheLogExportIsOneDecodableRequest is what the consumer pact with
// qits-observability-goservice (internal/contracts, "exportLogs") cannot hold,
// for a pact does not match protobuf: beside the pact's method, path and
// headers, the body is one ExportLogsServiceRequest, decoded by the schema's
// field numbers, with one resource, the toolkit's scope and the line that was
// logged. The timer is an hour out, so the stop's send is the only one.
func TestTheLogExportIsOneDecodableRequest(t *testing.T) {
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

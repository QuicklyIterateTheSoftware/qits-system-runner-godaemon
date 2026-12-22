package otlp

import (
	"encoding/hex"
	"log/slog"
	"reflect"
	"strings"
	"testing"
)

// The encoder on its own (Java: OtlpLogsTest): a log line pinned to the very
// bytes the Java toolkit writes for it, and record attributes read back by the
// schema's field numbers.

const now = int64(1_790_000_000_000_000_000)

var toyResource = []Attr{{"service.name", "qits-toy-runner"}, {"host.arch", "amd64"}}

// beforeAttributes is what the Java encoder wrote for these two lines, byte for byte.
const beforeAttributes = "0acb010a390a210a0c736572766963652e6e616d6512110a0f716974732d746f792d72756e6e65720a140a09686f" +
	"73742e6172636812070a05616d643634128d010a270a1e65752e776f686c62656e2e716974732e72756e6e" +
	"65722e746f6f6c6b69741205312e322e331241090000f323845bd71810091a04494e464f2a0c0a0a726567" +
	"6973746572656432170a0e636f64652e6e616d65737061636512050a03612e42590000f323845bd718121f" +
	"090100f323845bd718100d1a045741524e2a030a0178590100f323845bd718"

func TestALogLineEncodesExactlyAsTheJavaToolkitDoes(t *testing.T) {
	got := encode(toyResource, Scope, "1.2.3", []entry{
		{nanos: now, severity: 9, severityText: "INFO", body: "registered", logger: "a.B"},
		{nanos: now + 1, severity: 13, severityText: "WARN", body: "x"},
	})
	if hex.EncodeToString(got) != beforeAttributes {
		t.Fatalf("encoded\n%s\nwant\n%s", hex.EncodeToString(got), beforeAttributes)
	}
}

func TestRecordAttributesFollowTheLoggerInTheirOwnOrderAndRoundTrip(t *testing.T) {
	attrs := []Attr{{"docker.event.action", "oom"}, {"container.name", "qits-system-runner-lease-1a2b3c4d"},
		{"a.first.key.sorted.last", ""}}
	req := decode(t, encode(toyResource, Scope, "1.2.3", []entry{
		{nanos: now, severity: 13, severityText: "WARN", body: "oom", logger: "a.B", attrs: attrs},
		{nanos: now, severity: 9, severityText: "INFO", body: "start", attrs: attrs},
	}))
	want := append([]Attr{{LoggerAttribute, "a.B"}}, attrs...)
	if !reflect.DeepEqual(req.lines[0].attributes, want) {
		t.Fatalf("the logger first, then the record's own, in order: %v", req.lines[0].attributes)
	}
	if !reflect.DeepEqual(req.lines[1].attributes, attrs) {
		t.Fatalf("no logger, only the record's own: %v", req.lines[1].attributes)
	}
	if req.lines[0].body != "oom" || !reflect.DeepEqual(req.resource, toyResource) {
		t.Fatalf("%+v", req)
	}
	if req.lines[0].timeUnixNano != uint64(now) || req.lines[0].observedTimeUnixNano != uint64(now) {
		t.Fatalf("times: %+v", req.lines[0])
	}
}

func TestTheSeverityBandsFollowOtel(t *testing.T) {
	for _, c := range []struct {
		l    slog.Level
		n    int
		text string
	}{{slog.LevelError + 4, 21, "FATAL"}, {slog.LevelError, 17, "ERROR"}, {slog.LevelWarn, 13, "WARN"},
		{slog.LevelInfo, 9, "INFO"}, {slog.LevelDebug, 5, "DEBUG"}, {slog.LevelDebug - 4, 1, "TRACE"}} {
		if n, text := Severity(c.l); n != c.n || text != c.text {
			t.Errorf("%v: %d %s", c.l, n, text)
		}
	}
}

func TestALongBodyKeepsItsHeadAndSaysItWasCut(t *testing.T) {
	cut := Cut(strings.Repeat("x", MaxBody+10))
	if len(cut) != MaxBody+len("…") || !strings.HasSuffix(cut, "…") {
		t.Fatalf("%d", len(cut))
	}
	if Cut("short") != "short" {
		t.Fatal("a short body is left alone")
	}
	// never splits a character
	cut = Cut(strings.Repeat("x", MaxBody-1) + "ää")
	if !strings.HasSuffix(cut, "x…") {
		t.Fatalf("%q", cut[len(cut)-8:])
	}
}

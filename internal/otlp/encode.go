package otlp

import (
	"log/slog"
	"unicode/utf8"
)

// The OTLP ExportLogsServiceRequest, written as protobuf by hand: the few
// fields a log line needs of opentelemetry/proto/collector/logs/v1 and
// logs/v1, and nothing else. qits-observability takes http/protobuf and
// nothing else; the wire format is stable by construction (field numbers
// never move), and the suite decodes what this writes by the schema's field
// numbers (decode_test.go), not by these constants. Java: OtlpLogs.

// LogsPath is the OTLP/HTTP path, appended to the endpoint as every OTLP
// exporter does. Java: Telemetry.LOGS_PATH.
const LogsPath = "/v1/logs"

// Scope is the OTLP instrumentation scope's name. The Java toolkit's package,
// kept so the receiver sees one scope whichever runner ships.
// Java: Telemetry.SCOPE.
const Scope = "eu.wohlben.qits.runner.toolkit"

// LoggerAttribute is the OTel semantic-convention attribute a record's
// logger name travels in. Java: OtlpLogs.LOGGER_ATTRIBUTE.
const LoggerAttribute = "code.namespace"

// MaxBody is how long a body may be before it is cut, keeping its head.
// Java: Telemetry.MAX_BODY.
const MaxBody = 16 * 1024

// Attr is one string attribute; slices of them keep their order.
type Attr struct{ Key, Value string }

// entry is one log record: a line the handler captured, or a node record.
// Java: OtlpLogs.Entry.
type entry struct {
	nanos        int64
	severity     int
	severityText string
	body         string
	// logger is written as the LoggerAttribute record attribute; "" writes none.
	logger string
	// attrs follow the logger's, in order.
	attrs []Attr
}

// Field numbers, from opentelemetry-proto. Wire types: 0 varint, 1 fixed64, 2 length-delimited.
const (
	requestResourceLogs        = 1
	resourceLogsResource       = 1
	resourceLogsScopeLogs      = 2
	resourceAttributes         = 1
	scopeLogsScope             = 1
	scopeLogsLogRecords        = 2
	scopeName                  = 1
	scopeVersion               = 2
	recordTimeUnixNano         = 1
	recordSeverityNumber       = 2
	recordSeverityText         = 3
	recordBody                 = 5
	recordAttributes           = 6
	recordObservedTimeUnixNano = 11
	keyValueKey                = 1
	keyValueValue              = 2
	anyValueString             = 1
)

// encode is one request: one resource, one scope, every entry.
func encode(resource []Attr, scope, version string, entries []entry) []byte {
	var res proto
	for _, a := range resource {
		res.message(resourceAttributes, keyValue(a.Key, a.Value))
	}
	var sc proto
	sc.string(scopeName, scope).string(scopeVersion, version)
	var scopeLogs proto
	scopeLogs.message(scopeLogsScope, &sc)
	for _, e := range entries {
		var body proto
		body.string(anyValueString, e.body)
		var rec proto
		rec.fixed64(recordTimeUnixNano, uint64(e.nanos)).
			varint(recordSeverityNumber, uint64(e.severity)).
			string(recordSeverityText, e.severityText).
			message(recordBody, &body)
		if e.logger != "" {
			rec.message(recordAttributes, keyValue(LoggerAttribute, e.logger))
		}
		for _, a := range e.attrs {
			rec.message(recordAttributes, keyValue(a.Key, a.Value))
		}
		rec.fixed64(recordObservedTimeUnixNano, uint64(e.nanos))
		scopeLogs.message(scopeLogsLogRecords, &rec)
	}
	var rl proto
	rl.message(resourceLogsResource, &res).message(resourceLogsScopeLogs, &scopeLogs)
	var req proto
	req.message(requestResourceLogs, &rl)
	return req.b
}

func keyValue(key, value string) *proto {
	var v proto
	v.string(anyValueString, value)
	var kv proto
	kv.string(keyValueKey, key).message(keyValueValue, &v)
	return &kv
}

// proto is a message under construction. Empty strings and zeros are written
// anyway; proto3 allows both.
type proto struct{ b []byte }

func (p *proto) varint(field int, v uint64) *proto {
	p.tag(field, 0)
	p.raw(v)
	return p
}

func (p *proto) fixed64(field int, v uint64) *proto {
	p.tag(field, 1)
	for i := 0; i < 8; i++ {
		p.b = append(p.b, byte(v>>(8*i)))
	}
	return p
}

func (p *proto) string(field int, s string) *proto { return p.bytes(field, []byte(s)) }

func (p *proto) message(field int, m *proto) *proto { return p.bytes(field, m.b) }

func (p *proto) bytes(field int, v []byte) *proto {
	p.tag(field, 2)
	p.raw(uint64(len(v)))
	p.b = append(p.b, v...)
	return p
}

func (p *proto) tag(field, wire int) { p.raw(uint64(field)<<3 | uint64(wire)) }

func (p *proto) raw(v uint64) {
	for v&^0x7f != 0 {
		p.b = append(p.b, byte(v&0x7f|0x80))
		v >>= 7
	}
	p.b = append(p.b, byte(v))
}

// Severity is the OTel severity number and text for an slog level: ERROR 17,
// WARN 13, INFO 9, DEBUG 5, anything below TRACE 1 (Java: OtlpLogs.severityNumber
// over the JBoss levels; FATAL 21 has no slog level).
func Severity(l slog.Level) (int, string) {
	switch {
	case l >= slog.LevelError+4:
		return 21, "FATAL"
	case l >= slog.LevelError:
		return 17, "ERROR"
	case l >= slog.LevelWarn:
		return 13, "WARN"
	case l >= slog.LevelInfo:
		return 9, "INFO"
	case l >= slog.LevelDebug:
		return 5, "DEBUG"
	}
	return 1, "TRACE"
}

// Cut keeps a body's head when it is longer than MaxBody bytes and says it
// was cut, never splitting a character. Java: Telemetry.cut.
func Cut(body string) string {
	if len(body) <= MaxBody {
		return body
	}
	end := MaxBody
	for end > 0 && !utf8.RuneStart(body[end]) {
		end--
	}
	return body[:end] + "…"
}

package otlp

import (
	"fmt"
	"testing"
)

// The suite's reading of an ExportLogsServiceRequest: a generic protobuf walk
// by field number and wire type, written from opentelemetry-proto's field
// numbers rather than from encode.go's constants, so the encoder is checked
// against the schema and not against itself. Java: OtlpDecode.

type line struct {
	timeUnixNano, observedTimeUnixNano uint64
	severityNumber                     int
	severityText, body                 string
	attributes                         []Attr
}

type request struct {
	resource                []Attr
	scopeName, scopeVersion string
	lines                   []line
}

func (r request) resourceMap() map[string]string {
	m := map[string]string{}
	for _, a := range r.resource {
		m[a.Key] = a.Value
	}
	return m
}

func (r request) bodies() []string {
	var out []string
	for _, l := range r.lines {
		out = append(out, l.body)
	}
	return out
}

func decode(t *testing.T, b []byte) request {
	t.Helper()
	req, err := decodeRequest(b)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func decodeRequest(b []byte) (req request, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("not a request: %v", p)
		}
	}()
	top := fields(b)
	if len(top[1]) != 1 {
		return req, fmt.Errorf("expected one ResourceLogs, got %d", len(top[1]))
	}
	rl := fields(top[1][0].([]byte))
	req.resource = keyValues(fields(rl[1][0].([]byte))[1])
	scopeLogs := fields(rl[2][0].([]byte))
	scope := fields(scopeLogs[1][0].([]byte))
	req.scopeName, req.scopeVersion = string(scope[1][0].([]byte)), string(scope[2][0].([]byte))
	for _, rec := range scopeLogs[2] {
		r := fields(rec.([]byte))
		req.lines = append(req.lines, line{
			timeUnixNano:         r[1][0].(uint64),
			observedTimeUnixNano: r[11][0].(uint64),
			severityNumber:       int(r[2][0].(uint64)),
			severityText:         string(r[3][0].([]byte)),
			body:                 string(fields(r[5][0].([]byte))[1][0].([]byte)),
			attributes:           keyValues(r[6]),
		})
	}
	return req, nil
}

func keyValues(entries []any) []Attr {
	var out []Attr
	for _, e := range entries {
		kv := fields(e.([]byte))
		out = append(out, Attr{string(kv[1][0].([]byte)), string(fields(kv[2][0].([]byte))[1][0].([]byte))})
	}
	return out
}

// fields is every field of one message: varints and fixed64s as uint64, length-delimited as []byte.
func fields(b []byte) map[int][]any {
	out := map[int][]any{}
	at := 0
	for at < len(b) {
		tag := varint(b, &at)
		field := int(tag >> 3)
		var v any
		switch tag & 7 {
		case 0:
			v = varint(b, &at)
		case 1:
			var x uint64
			for i := 0; i < 8; i++ {
				x |= uint64(b[at+i]) << (8 * i)
			}
			at += 8
			v = x
		case 2:
			n := int(varint(b, &at))
			v = append([]byte(nil), b[at:at+n]...)
			at += n
		default:
			panic(fmt.Sprintf("unexpected wire type in tag %d", tag))
		}
		out[field] = append(out[field], v)
	}
	return out
}

func varint(b []byte, at *int) uint64 {
	var v uint64
	shift := 0
	for {
		c := b[*at]
		*at++
		v |= uint64(c&0x7f) << shift
		if c&0x80 == 0 {
			return v
		}
		shift += 7
	}
}

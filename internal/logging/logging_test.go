package logging

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestSecretsNeverReachTheLog(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, slog.LevelDebug)
	log.Info("dialling with Authorization: Bearer abc.def-123", "token", "lease-token-value",
		"clientSecret", "s3cr3t", "detail", "client_secret=hunter2&x=1", "leaseToken", Secret("tok-9"))
	log.With("registration_token", "reg-1").Warn(`answer {"access_token":"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ4In0.c2lnbmF0dXJl"}`)
	out := buf.String()
	for _, secret := range []string{"abc.def-123", "lease-token-value", "s3cr3t", "hunter2", "tok-9", "reg-1", "eyJhbGci"} {
		if strings.Contains(out, secret) {
			t.Fatalf("%q leaked:\n%s", secret, out)
		}
	}
	if !strings.Contains(out, Redacted) {
		t.Fatal(out)
	}
}

func TestKnownValuesAreRedactedFromFreeText(t *testing.T) {
	if got := RedactValues("token tok-12345 used", "tok-12345", ""); got != "token "+Redacted+" used" {
		t.Fatal(got)
	}
}

func TestASwitchReachesLaterSinks(t *testing.T) {
	var first, second bytes.Buffer
	log, sw := NewSwitched(&first, slog.LevelInfo)
	child := log.With("area", "leases")
	sw.Add(slog.NewTextHandler(&second, nil))
	child.Info("hello", "secret", "x1y2")
	if !strings.Contains(second.String(), "area=leases") || strings.Contains(second.String(), "x1y2") {
		t.Fatal(second.String())
	}
}

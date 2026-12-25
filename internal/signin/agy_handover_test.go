package signin

import (
	"context"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

func agyReadOutput(fileName, text string) string {
	return fileName + "\n" + sha256Of(text) + "\n" + text
}

func TestAgyHandOverAdoptsAndWritesPlaceholder(t *testing.T) {
	n := newNode(settings.ExternalVolumes{})
	door := &fakeDoor{putStatus: 204, getStatus: 200, getBody: `{"held":true,"usable":true}`}
	h := NewAgyHandOver(n.docker, n.helpers, n.volumes, n.names, door, func(context.Context) string { return "" },
		func() time.Time { return handOverNow }, n.log)

	raw := `{"auth_method":"consumer","id_token_email":"me@example.test","token":{"access_token":"real-agy-acc","refresh_token":"real-agy-ref","token_type":"Bearer","expires_in":3599,"expiry":"2026-12-25T15:00:00Z"}}`
	n.answerFor("run", ModeRead, 0, agyReadOutput(AgyTokenUnified, raw), "")
	n.answerFor("run", ModeWrite, 0, "", "")

	if got := h.HandOver(context.Background(), testImage); got != KindPlaceholder {
		t.Fatalf("HandOver = %s, want PLACEHOLDER", got)
	}
	if len(door.puts) != 1 || door.puts[0].mode != ModeAdopt {
		t.Fatalf("expected 1 adopt PUT, got %+v", door.puts)
	}
	if !strings.Contains(door.puts[0].body, `"accessToken":"real-agy-acc"`) ||
		!strings.Contains(door.puts[0].body, `"refreshToken":"real-agy-ref"`) ||
		!strings.Contains(door.puts[0].body, `"idTokenEmail":"me@example.test"`) {
		t.Fatalf("unexpected PUT body: %s", door.puts[0].body)
	}
	// Verify placeholder written to container env contains no real tokens.
	joined := strings.Join(n.fake.Joined(), "\n")
	if !strings.Contains(joined, Placeholder) || strings.Contains(joined, "real-agy-acc") || strings.Contains(joined, "real-agy-ref") {
		t.Fatalf("unexpected docker write args: %s", joined)
	}
}

func TestAgyHandOverEgressPresence(t *testing.T) {
	n := newNode(settings.ExternalVolumes{})
	door := &fakeDoor{getStatus: 200, getBody: `{"held":true,"usable":true,"lastRefreshError":null}`}
	h := NewAgyHandOver(n.docker, n.helpers, n.volumes, n.names, door, nil, nil, n.log)
	if got := h.EgressPresence(context.Background()); got != protocol.LoginPresent {
		t.Fatalf("want PRESENT, got %s", got)
	}
	door.getBody = `{"held":true,"usable":false,"lastRefreshError":"the token endpoint answered 400"}`
	if got := h.EgressPresence(context.Background()); got != protocol.LoginAbsent {
		t.Fatalf("want ABSENT on refresh error, got %s", got)
	}
	door.getBody = `{"held":false,"usable":false}`
	if got := h.EgressPresence(context.Background()); got != protocol.LoginAbsent {
		t.Fatalf("want ABSENT when not held, got %s", got)
	}
}

func TestAgyHandOverReplace(t *testing.T) {
	n := newNode(settings.ExternalVolumes{})
	door := &fakeDoor{putStatus: 204}
	h := NewAgyHandOver(n.docker, n.helpers, n.volumes, n.names, door, nil, nil, n.log)
	raw := `{"auth_method":"consumer","token":{"access_token":"new-acc","refresh_token":"new-ref","expiry":"2026-12-25T15:00:00Z"}}`
	n.answerFor("run", ModeRead, 0, agyReadOutput(AgyTokenUnified, raw), "")
	n.answerFor("run", ModeWrite, 0, "", "")

	if errMsg := h.Replace(context.Background(), testImage, n.names.AgySignInHome(), func() bool { return false }); errMsg != "" {
		t.Fatalf("unexpected Replace error: %s", errMsg)
	}
	if len(door.puts) != 1 || door.puts[0].mode != ModeReplace {
		t.Fatalf("expected 1 replace PUT, got %+v", door.puts)
	}
}

// One sign-in is for every target: a volume without a login gets the placeholder.
func TestAgyHandOverOnATargetWithoutALogin(t *testing.T) {
	const good = `{"held":true,"usable":true,"lastRefreshError":null}`
	for name, c := range map[string]struct {
		body   string
		write  int
		want   Kind
		writes bool
	}{
		"held":          {good, 0, KindPlaceholder, true},
		"not written":   {good, 1, KindMissing, true},
		"not held":      {`{"held":false}`, 0, KindMissing, false},
		"not refreshed": {`{"held":true,"usable":false,"lastRefreshError":"it answered 401"}`, 0, KindMissing, false},
	} {
		t.Run(name, func(t *testing.T) {
			n := newNode(settings.ExternalVolumes{})
			door := &fakeDoor{getStatus: 200, getBody: c.body}
			h := NewAgyHandOver(n.docker, n.helpers, n.volumes, n.names, door, nil, nil, n.log)
			n.answerFor("run", ModeRead, MissingExit, "", "")
			n.answerFor("run", ModeWrite, c.write, "", "")
			if got := h.HandOver(context.Background(), testImage); got != c.want {
				t.Errorf("HandOver = %s, want %s", got, c.want)
			}
			if wrote := strings.Contains(strings.Join(n.fake.Joined(), "\n"), Placeholder); wrote != c.writes || len(door.puts) != 0 {
				t.Errorf("wrote %v, puts %d", wrote, len(door.puts))
			}
		})
	}
}

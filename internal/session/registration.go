package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/exits"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/logging"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/statefile"
)

const maxQuoted = 500

// RegistrationCapabilities is the registration body's capabilities.
type RegistrationCapabilities struct {
	Docker bool              `json:"docker"`
	Arch   string            `json:"arch"`
	OS     string            `json:"os"`
	Labels map[string]string `json:"labels"`
}

// Registration ensures this runner has a client. Java: Registration.
type Registration struct {
	HTTP    *http.Client
	Timeout time.Duration
	Log     *slog.Logger
}

// Ensure is the stored client when there is one and the token is empty or the
// one it was registered with; otherwise it registers with the token. Every
// failure is an *exits.Error with the Java's code and message.
func (r Registration) Ensure(ctx context.Context, s settings.Settings, caps RegistrationCapabilities) (Credentials, error) {
	file := filepath.Join(s.StateDir, ClientFile)
	stored, found, err := ReadClient(file)
	if err != nil {
		return Credentials{}, err
	}
	token := s.RegistrationToken
	if found && (token == "" || TokenHash(token) == stored.RegisteredWith) {
		return stored, nil
	}
	if token == "" {
		return Credentials{}, exits.New(exits.Misconfigured, fmt.Sprintf(
			"%s is not set, and this runner is not registered yet (%s does not exist)",
			identity.Env(settings.RegistrationToken), file))
	}
	if found {
		r.log().Info(identity.LogName + " was given a new registration token; registering again")
	}
	registered, err := r.register(ctx, s, caps, token)
	if err != nil {
		return Credentials{}, err
	}
	if err := WriteClient(file, registered); err != nil {
		return Credentials{}, err
	}
	r.log().Info(identity.LogName + " registered as " + s.RunnerID)
	return registered, nil
}

func (r Registration) log() *slog.Logger {
	if r.Log == nil {
		return logging.Discard()
	}
	return r.Log
}

func (r Registration) register(ctx context.Context, s settings.Settings, caps RegistrationCapabilities, token string) (Credentials, error) {
	url := identity.RegisterURL(s.URL, s.RunnerID)
	if caps.Labels == nil {
		caps.Labels = map[string]string{}
	}
	body, _ := json.Marshal(map[string]any{"capabilities": caps})
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout+5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return Credentials{}, exits.New(exits.Unreachable, "could not reach "+url+": "+err.Error())
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	client := r.HTTP
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		var ue interface{ Unwrap() error }
		msg := err.Error()
		if errors.As(err, &ue) && ue.Unwrap() != nil {
			msg = ue.Unwrap().Error()
		}
		return Credentials{}, exits.New(exits.Unreachable, "could not reach "+url+": "+logging.RedactValues(msg, token))
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		return Credentials{}, exits.New(exits.RegistrationRefused, fmt.Sprintf(
			"%s refused the registration (%d): \"%s\"", identity.HostName, resp.StatusCode, quoted(string(answer))))
	}
	if resp.StatusCode != http.StatusOK {
		return Credentials{}, exits.New(exits.Unreachable, fmt.Sprintf(
			"%s answered %d at %s: \"%s\"", identity.HostName, resp.StatusCode, url, quoted(string(answer))))
	}
	c, err := ParseCredentials(answer, TokenHash(token))
	if err != nil {
		return Credentials{}, exits.New(exits.BadCredentials, identity.HostName+"'s registration answer is not a client: "+err.Error())
	}
	return c, nil
}

var spaces = regexp.MustCompile(`\s+`)

func quoted(body string) string {
	one := spaces.ReplaceAllString(strings.TrimSpace(body), " ")
	if len([]rune(one)) <= maxQuoted {
		return one
	}
	return string([]rune(one)[:maxQuoted]) + "…"
}

// ReadClient reads client.json: the client and true, or false when it does
// not exist. An unreadable or unusable file is exit 6.
func ReadClient(file string) (Credentials, bool, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return Credentials{}, false, nil
	}
	if err != nil {
		return Credentials{}, false, exits.New(exits.BadCredentials, "cannot read "+file+": "+err.Error())
	}
	c, err := ParseCredentials(data, "")
	if err != nil {
		return Credentials{}, false, exits.New(exits.BadCredentials, file+" is not a usable client ("+err.Error()+
			"); delete it and start again with a fresh registration token")
	}
	return c, true, nil
}

// WriteClient writes client.json owner-only, through client.json.tmp and a rename.
func WriteClient(file string, c Credentials) error {
	if err := statefile.WriteAtomic(file, c.JSON(), 0o600); err != nil {
		return exits.New(exits.BadCredentials, "cannot write "+file+": "+err.Error())
	}
	return nil
}

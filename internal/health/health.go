// Package health is the healthCheck answer: a registry of named checks run in
// registration order, each under its own deadline, and the toolkit's default
// checks (docker, nodeInventory, session). Java: HealthChecks,
// DefaultHealthChecks, NodeInventoryCheck, SessionFacts.
package health

import (
	"context"
	"fmt"
	"strings"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// DockerZeroTime is docker's "never" time.
const DockerZeroTime = "0001-01-01T00:00:00Z"

// Outcome is one check's answer, named.
type Outcome struct {
	Name string
	runner.CheckResult
}

// Checks is the registry.
type Checks struct {
	deadline time.Duration
	checks   []runner.HealthCheck
}

// New is an empty registry whose checks run under deadline each.
func New(deadline time.Duration) *Checks { return &Checks{deadline: deadline} }

// Register adds check; a second check of one name is an error.
func (c *Checks) Register(checks ...runner.HealthCheck) error {
	for _, check := range checks {
		for _, existing := range c.checks {
			if existing.Name() == check.Name() {
				return fmt.Errorf("a health check named %s exists", check.Name())
			}
		}
		c.checks = append(c.checks, check)
	}
	return nil
}

// Names is the checks' names in registration order.
func (c *Checks) Names() []string {
	out := make([]string, len(c.checks))
	for i, ch := range c.checks {
		out[i] = ch.Name()
	}
	return out
}

// Run runs every check in order.
func (c *Checks) Run(ctx context.Context) []Outcome {
	out := make([]Outcome, 0, len(c.checks))
	for _, ch := range c.checks {
		out = append(out, c.runOne(ctx, ch))
	}
	return out
}

func (c *Checks) runOne(parent context.Context, ch runner.HealthCheck) Outcome {
	ctx, cancel := context.WithTimeout(parent, c.deadline)
	defer cancel()
	done := make(chan runner.CheckResult, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- runner.CheckResult{OK: false, Detail: fmt.Sprintf("failed: %v", p)}
			}
		}()
		done <- ch.Run(ctx)
	}()
	select {
	case r := <-done:
		if r.Data == nil {
			r.Data = map[string]any{}
		}
		return Outcome{Name: ch.Name(), CheckResult: r}
	case <-ctx.Done():
		return Outcome{Name: ch.Name(), CheckResult: runner.CheckResult{OK: false,
			Detail: fmt.Sprintf("timed out after %d ms", c.deadline.Milliseconds()), Data: map[string]any{}}}
	}
}

// Answer is the healthChecked frame for outcomes.
func Answer(requestID *string, outcomes []Outcome) protocol.HealthChecked {
	var failed []string
	checks := make([]protocol.CheckResult, len(outcomes))
	for i, o := range outcomes {
		if !o.OK {
			failed = append(failed, o.Name+": "+o.Detail)
		}
		checks[i] = protocol.CheckResult{Name: protocol.Ptr(o.Name), OK: o.OK, Detail: protocol.Ptr(o.Detail), Data: o.Data}
	}
	detail := fmt.Sprintf("all %d checks passed", len(outcomes))
	if len(failed) > 0 {
		detail = strings.Join(failed, "; ")
	}
	return protocol.HealthChecked{OK: len(failed) == 0, Detail: &detail, RequestID: requestID, Checks: checks}
}

// DockerSaysAbsent is docker's "no such" answer, for the node inventory.
func DockerSaysAbsent(detail string) bool {
	t := strings.ToLower(detail)
	return strings.Contains(t, "no such container") || strings.Contains(t, "no such object") ||
		strings.Contains(t, "no such volume")
}

// Docker is the "docker" check: the server's version.
func Docker(d *runner.Docker) runner.HealthCheck {
	return runner.HealthCheckFunc{CheckName: "docker", Fn: func(ctx context.Context) runner.CheckResult {
		r := d.Run(ctx, d.Argv.Version("{{.Server.Version}}"))
		version := ""
		if r.OK() {
			version = strings.TrimSpace(r.Stdout)
		}
		data := map[string]any{"serverVersion": nil}
		if version != "" {
			data["serverVersion"] = version
		}
		if !r.OK() {
			return runner.CheckResult{OK: false, Detail: "docker did not answer: " + r.Detail(), Data: data}
		}
		if version == "" {
			return runner.CheckResult{OK: false, Detail: "docker answered no server version", Data: data}
		}
		return runner.CheckResult{OK: true, Detail: "docker " + version, Data: data}
	}}
}

// SessionFacts is what the session check reports.
type SessionFacts struct {
	Connected      bool
	ConnectedSince *time.Time
	Slots          int
	Held           []string
}

// Session is the "session" check.
func Session(facts func() SessionFacts) runner.HealthCheck {
	return runner.HealthCheckFunc{CheckName: "session", Fn: func(context.Context) runner.CheckResult {
		f := facts()
		held := make([]any, len(f.Held))
		for i, h := range f.Held {
			held[i] = h
		}
		var since any
		sinceText := "null"
		if f.ConnectedSince != nil {
			sinceText = f.ConnectedSince.UTC().Format(time.RFC3339Nano)
			since = sinceText
		}
		data := map[string]any{"connected": f.Connected, "connectedSince": since, "slots": f.Slots, "held": held}
		detail := "not connected"
		if f.Connected {
			detail = fmt.Sprintf("connected since %s, %d of %d slot(s) held", sinceText, len(f.Held), f.Slots)
		}
		return runner.CheckResult{OK: f.Connected, Detail: detail, Data: data}
	}}
}

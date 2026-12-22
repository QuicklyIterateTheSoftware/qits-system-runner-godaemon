// Package launcher is the process's entry: the health answer, the version
// probe, the decommission helper's mode, the settings and the runner. Java:
// RunnerLauncher with Main's settings.
package launcher

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/exits"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/heartbeat"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/logging"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/wiring"
)

// Main runs the process and returns its exit code.
func Main(ctx context.Context, args []string, env settings.Env, out io.Writer, version string) int {
	// 1. health: only the explicit first argument selects it; one file's mtime.
	if len(args) > 0 && args[0] == heartbeat.Arg {
		dir, _ := env(identity.Env(settings.StateDir))
		if strings.TrimSpace(dir) == "" {
			dir = identity.StateDir
		}
		v := heartbeat.Check(strings.TrimSpace(dir), now())
		fmt.Fprintln(out, v.Message)
		return v.Code
	}
	// 2. the version probe: the version alone on stdout, nothing started.
	if pv, _ := env(identity.Env(settings.PrintVersion)); settings.PrintsVersion(pv) {
		fmt.Fprintln(out, version)
		return exits.OK
	}
	// 3. the decommission helper's mode.
	if id, _ := env(identity.Env(settings.Decommission)); strings.TrimSpace(id) != "" {
		return wiring.Helper(ctx, env, strings.TrimSpace(id), out)
	}
	log, sinks := logging.NewSwitched(out, slog.LevelInfo)
	// 4. the settings: a bad one is exit 2, naming the variable, never a value that could be a secret.
	s, err := settings.Parse(env)
	if err != nil {
		log.Error(fmt.Sprintf("%s cannot start: %s. Exiting.", identity.LogName, err))
		return exits.Misconfigured
	}
	r, err := settings.ParseRunner(s, env, log)
	if err != nil {
		log.Error(fmt.Sprintf("%s cannot start: %s. Exiting.", identity.LogName, err))
		return exits.Misconfigured
	}
	if !s.SelfUpdate {
		log.Info(fmt.Sprintf("%s is deployer-managed (%s=false): it ignores every Upgrade and is replaced by its deployer",
			identity.LogName, identity.Env(settings.SelfUpdate)))
	}
	if s.TelemetryURL == "" {
		_, set := env(identity.Env(settings.TelemetryURL))
		why := "empty"
		if !set {
			why = "unset and " + s.URL + " has no application host to derive it from"
		}
		log.Info(fmt.Sprintf("%s ships its log nowhere (%s is %s)", identity.LogName, identity.Env(settings.TelemetryURL), why))
	}
	built, err := wiring.Build(ctx, s, r, wiring.Options{Version: version, Log: log})
	if err != nil {
		log.Error(fmt.Sprintf("%s cannot start: %s. Exiting.", identity.LogName, err))
		return exits.Misconfigured
	}
	sinks.Add(built.Shipper.Handler())
	return built.Run(ctx)
}

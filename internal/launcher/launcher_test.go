package launcher

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/heartbeat"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/wiring"
)

func run(args []string, env map[string]string) (int, string) {
	var out bytes.Buffer
	code := Main(context.Background(), args, settings.MapEnv(env), &out, "2026.1222.7")
	return code, out.String()
}

func TestHealthIsAnsweredFromTheHeartbeatFileAloneAndBeforeAnythingElse(t *testing.T) {
	dir := t.TempDir()
	_ = heartbeat.Touch(dir, time.Now())
	// No URL, no id: health needs none of them.
	code, out := run([]string{"health"}, map[string]string{"QITS_SYSTEM_RUNNER_STATE_DIR": dir, "QITS_SYSTEM_RUNNER_PRINT_VERSION": "1"})
	if code != 0 || !strings.HasPrefix(out, "healthy: last heartbeat") {
		t.Fatal(code, out)
	}
}

func TestPrintVersionPrintsTheVersionAndNothingElse(t *testing.T) {
	code, out := run(nil, map[string]string{"QITS_SYSTEM_RUNNER_PRINT_VERSION": "true"})
	if code != 0 || out != "2026.1222.7\n" {
		t.Fatalf("%d %q", code, out)
	}
}

func TestNoEnvironmentAtAllIsExitTwo(t *testing.T) {
	code, out := run(nil, map[string]string{})
	if code != 2 || !strings.Contains(out, "targets-runner cannot start: QITS_SYSTEM_RUNNER_URL is not set. Exiting.") {
		t.Fatal(code, out)
	}
}

func TestABadRunnerSettingIsExitTwo(t *testing.T) {
	code, out := run(nil, map[string]string{"QITS_SYSTEM_RUNNER_URL": "https://x.example", "QITS_SYSTEM_RUNNER_ID": "abc",
		"QITS_SYSTEM_RUNNER_STATE_DIR": t.TempDir(), "QITS_SYSTEM_RUNNER_CLAUDE_HANDOVER": "maybe"})
	if code != 2 || !strings.Contains(out, "CLAUDE_HANDOVER must be true or false") {
		t.Fatal(code, out)
	}
}

func TestTheDecommissionVariableIsHelperModeNotARunner(t *testing.T) {
	// A fake helper, so the test never reaches a docker on the machine it runs on.
	real := wiring.Helper
	t.Cleanup(func() { wiring.Helper = real })
	var got string
	wiring.Helper = func(_ context.Context, _ settings.Env, runnerID string, out io.Writer) int {
		got = runnerID
		_, _ = io.WriteString(out, "helper ran\n")
		return 7
	}
	code, out := run(nil, map[string]string{"QITS_SYSTEM_RUNNER_DECOMMISSION": " abc12345 "})
	if code != 7 || got != "abc12345" || out != "helper ran\n" {
		t.Fatal(code, got, out)
	}
}

func TestAnUnregisteredRunnerWithoutATokenExitsTwo(t *testing.T) {
	code, out := run(nil, map[string]string{"QITS_SYSTEM_RUNNER_URL": "https://x.example", "QITS_SYSTEM_RUNNER_ID": "abc",
		"QITS_SYSTEM_RUNNER_STATE_DIR": t.TempDir(), "QITS_SYSTEM_RUNNER_DOCKER_BINARY": "/nonexistent/docker"})
	if code != 2 || !strings.Contains(out, "REGISTRATION_TOKEN is not set") {
		t.Fatal(code, out)
	}
}

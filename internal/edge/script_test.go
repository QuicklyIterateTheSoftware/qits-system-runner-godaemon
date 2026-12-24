package edge

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/testexec"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The helper's script against a directory standing in for the host, with
// nsenter, systemctl and sleep stubbed on PATH, as the Java suites run it.

func stub(t *testing.T, path, text string) {
	t.Helper()
	if err := testexec.Write(path, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
}

type scriptRun struct {
	exit int
	out  string
}

// runScript runs TunnelScript in mode under dir, with systemctl's stub given.
func runScript(t *testing.T, dir, systemctl, mode, digest string) scriptRun {
	t.Helper()
	args := []string{mode}
	if digest != "" {
		args = append(args, digest)
	}
	return runHostScript(t, dir, systemctl, TunnelScript, args...)
}

// runHostScript runs a helper's script; a program of the host, given by its path, is taken from the stand-in.
func runHostScript(t *testing.T, dir, systemctl, script string, args ...string) scriptRun {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the helper's script runs on linux")
	}
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	stub(t, filepath.Join(bin, "sleep"), "#!/bin/sh\nexit 0\n")
	stub(t, filepath.Join(bin, "nsenter"), "#!/bin/sh\nwhile [ \"$1\" != -- ]; do shift; done\nshift\ncase \"$1\" in /*) p=\"$QITS_HOST_ROOT$1\"; shift; exec \"$p\" \"$@\";; esac\nexec \"$@\"\n")
	stub(t, filepath.Join(bin, "systemctl"), systemctl)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", append([]string{"-c", script, "sh"}, args...)...)
	cmd.Env = append(os.Environ(),
		"QITS_HOST_ROOT="+filepath.Join(dir, "host"),
		"QITS_STAGE="+filepath.Join(dir, "state"),
		"PATH="+bin+":"+os.Getenv("PATH"))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	exit := 0
	if ee, ok := err.(*exec.ExitError); ok {
		exit = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return scriptRun{exit: exit, out: strings.TrimSpace(out.String())}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func stageAt(t *testing.T, dir, rel string, body []byte) {
	t.Helper()
	staged := filepath.Join(dir, "state", rel)
	if err := os.MkdirAll(filepath.Dir(staged), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, body, 0o644); err != nil {
		t.Fatal(err)
	}
}

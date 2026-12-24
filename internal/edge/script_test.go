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

// fails makes a tool of a helper's script under dir fail when its arguments match a pattern of the shell. A copy that fails
// leaves a part, as on a full disk.
func fails(t *testing.T, dir, tool, pattern string) {
	t.Helper()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	part := ""
	if tool == "cp" {
		part = "for to; do :; done; echo part > \"$to\"; "
	}
	stub(t, filepath.Join(bin, tool), "#!/bin/sh\ncase \"$*\" in "+pattern+") "+part+"echo no space left >&2; exit 1;; esac\nexec /bin/"+tool+" \"$@\"\n")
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

// tunnelSystemctl has a unit in a crash loop until its nth restart.
func tunnelSystemctl(nth string) string {
	return "#!/bin/sh\n" +
		"L=\"$QITS_HOST_ROOT/systemctl.log\"\n" +
		"echo \"$*\" >> \"$L\"\n" +
		"up() { [ \"$(grep -c restart \"$L\")\" -ge " + nth + " ]; }\n" +
		"case \"$1\" in\n" +
		"  show) if up; then echo 42; else wc -l < \"$L\"; fi ;;\n" +
		"  is-active) if up; then echo active; else echo activating; fi ;;\n" +
		"esac\n"
}

// An answer says that the old file or program is back only when it is.
func TestTheTunnelScriptSaysWhenTheOldOneIsNotBack(t *testing.T) {
	const second, never = "2", "99"
	for mode, m := range map[string]struct {
		joined func(t *testing.T, dir string) string
		staged string
	}{
		"tunnel-install": {joinedFileHost, StagedTunnelFile},
		"install":        {joinedBinaryHost, StagedTunnelBinary},
	} {
		for name, c := range map[string]struct {
			tool, pattern, steady string
			exit                  int
			says                  string
			restarts              int
		}{
			"no space to keep the old one":                     {"cp", "*.old", second, 11, "could not keep", 0},
			"no space to keep the old one, nothing stays up":   {"cp", "*.old", never, 11, "could not keep", 0},
			"coming back needs no space":                       {"cp", "*.old*.new", second, RolledBack, "rolled back", 2},
			"coming back needs no space, nothing stays up":     {"cp", "*.old*.new", never, 21, "does not stay up either", 2},
			"the old one does not come back":                   {"mv", "*.old*", second, NotPutBack, "the new one is still installed", 1},
			"the old one does not come back, nothing stays up": {"mv", "*.old*", never, NotPutBack, "the new one is still installed", 1},
		} {
			t.Run(mode+", "+name, func(t *testing.T) {
				dir := t.TempDir()
				path := m.joined(t, dir)
				old, next := readFile(t, path), "the new one\n"
				stageAt(t, dir, m.staged, []byte(next))
				fails(t, dir, c.tool, c.pattern)
				r := runScript(t, dir, tunnelSystemctl(c.steady), mode, Sha256([]byte(next)))
				eq(t, c.exit, r.exit, r.out)
				check(t, strings.Contains(r.out, c.says), r.out)
				left := old
				if c.exit == NotPutBack {
					left = next
				}
				eq(t, left, readFile(t, path))
				if c.exit == NotPutBack {
					check(t, !strings.Contains(r.out, "rolled back"), r.out)
					eq(t, old, readFile(t, path+".old"), "for the command on the node")
				} else {
					check(t, !exists(path+".old"), "a part of a copy, or one that is back")
				}
				check(t, !exists(path+".new"))
				log, _ := os.ReadFile(filepath.Join(dir, "host/systemctl.log"))
				eq(t, c.restarts, strings.Count(string(log), "restart"))
			})
		}
	}
}

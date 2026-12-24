package edge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The stub's agent stays up unless its program has the word "crash" in it, and is stopped while host/stopped exists.
const agentSystemctl = `#!/bin/sh
H=$QITS_HOST_ROOT
B=$H/usr/local/bin/nodes-agent
case "$1" in
  is-active)
    [ -f "$H/stopped" ] && { echo inactive; exit 3; }
    grep -q crash "$B" && { echo activating; exit 3; }
    echo active ;;
  show)
    if grep -q crash "$B"; then echo x >> "$H/pids"; wc -l < "$H/pids" | tr -d ' '; else echo 42; fi ;;
  *) echo "$*" >> "$H/systemctl.log" ;;
esac
`

const (
	buildA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	buildB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// anAgent is a program that prints a unit, with a build unless that is "".
func anAgent(build, word string) string {
	mark := ""
	if build != "" {
		mark = "\x00x" + "nodes-agent-build:" + build + "abc\x00\n"
	}
	return "#!/bin/sh\n[ \"$1\" = unit ] && printf '[Service]\\nExecStart=/usr/local/bin/nodes-agent run\\n# of " + word + "\\n'\nexit 0\n" + mark
}

type agentMachine struct{ dir, program, unit string }

func joinedAgent(t *testing.T, program string) agentMachine {
	dir := t.TempDir()
	m := agentMachine{dir, filepath.Join(dir, "host/usr/local/bin/nodes-agent"), filepath.Join(dir, "host/etc/systemd/system/nodes-agent.service")}
	for _, d := range []string{filepath.Dir(m.program), filepath.Dir(m.unit), filepath.Join(dir, "state/nodes-agent")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub(t, m.program, program)
	write(t, m.unit, "[Service]\n# the old unit\n")
	return m
}

func (m agentMachine) run(t *testing.T, args ...string) scriptRun {
	return runHostScript(t, m.dir, agentSystemctl, AgentScript, args...)
}

func (m agentMachine) install(t *testing.T, program string) scriptRun {
	write(t, filepath.Join(m.dir, "state", StagedAgent), program)
	return m.run(t, "install", Sha256([]byte(program)), Sha256([]byte(readFile(t, m.program))))
}

func (m agentMachine) log(t *testing.T) string {
	b, _ := os.ReadFile(filepath.Join(m.dir, "host/systemctl.log"))
	return string(b)
}

func (m agentMachine) leftovers(t *testing.T) []string {
	found, _ := filepath.Glob(filepath.Join(m.dir, "host/*/*/*/*.new"))
	return found
}

func TestTheAgentScriptReads(t *testing.T) {
	dir := t.TempDir()
	eq(t, scriptRun{0, "absent"}, runHostScript(t, dir, agentSystemctl, AgentScript, "read"))
	marked := anAgent(buildA, "old")
	m := joinedAgent(t, marked)
	eq(t, scriptRun{0, Sha256([]byte(marked)) + " " + buildA}, m.run(t, "read"))
	bare := anAgent("", "older")
	stub(t, m.program, bare)
	eq(t, scriptRun{0, Sha256([]byte(bare)) + " -"}, m.run(t, "read"))
	write(t, filepath.Join(m.dir, "host/stopped"), "")
	eq(t, scriptRun{0, "stopped"}, m.run(t, "read"))
	eq(t, "", m.log(t), "a read changes nothing")
}

func TestTheAgentScriptInstalls(t *testing.T) {
	old, next := anAgent(buildA, "old"), anAgent(buildB, "new")
	m := joinedAgent(t, old)
	eq(t, scriptRun{0, "updated"}, m.install(t, next))
	eq(t, next, readFile(t, m.program))
	check(t, strings.Contains(readFile(t, m.unit), "# of new"), "the unit comes with the program")
	eq(t, old, readFile(t, m.program+".old"))
	eq(t, "daemon-reload\nreset-failed nodes-agent\nrestart nodes-agent\n", m.log(t))
	eq(t, 0, len(m.leftovers(t)))

	eq(t, scriptRun{0, "restored"}, m.run(t, "restore", Sha256([]byte(next))))
	eq(t, old, readFile(t, m.program))
	eq(t, "[Service]\n# the old unit\n", readFile(t, m.unit))
	eq(t, 10, m.run(t, "restore", Sha256([]byte(next))).exit, "it is not the installed one any more")
}

func TestTheAgentScriptPutsTheOldOneBack(t *testing.T) {
	old := anAgent(buildA, "old")
	m := joinedAgent(t, old)
	eq(t, scriptRun{20, "rolled back"}, m.install(t, anAgent(buildB, "crash")))
	eq(t, old, readFile(t, m.program))
	eq(t, "[Service]\n# the old unit\n", readFile(t, m.unit))
	eq(t, 2, strings.Count(m.log(t), "restart nodes-agent\n"))
	eq(t, 0, len(m.leftovers(t)))

	m = joinedAgent(t, anAgent(buildA, "crash before"))
	eq(t, 21, m.install(t, anAgent(buildB, "crash")).exit)
}

func TestTheAgentScriptChangesNothingWhenItCannot(t *testing.T) {
	old := anAgent(buildA, "old")
	next := anAgent(buildB, "new")
	for name, c := range map[string]struct {
		exit int
		run  func(m agentMachine) scriptRun
	}{
		"another staged one": {11, func(m agentMachine) scriptRun {
			write(t, filepath.Join(m.dir, "state", StagedAgent), next+"x")
			return m.run(t, "install", Sha256([]byte(next)), Sha256([]byte(old)))
		}},
		"nothing staged":      {11, func(m agentMachine) scriptRun { return m.run(t, "install", Sha256([]byte(next)), Sha256([]byte(old))) }},
		"replaced meanwhile":  {10, func(m agentMachine) scriptRun { return m.run(t, "install", Sha256([]byte(next)), buildA) }},
		"it does not start":   {12, func(m agentMachine) scriptRun { return m.install(t, "#!/bin/sh\nexit 1\n") }},
		"it prints no unit":   {12, func(m agentMachine) scriptRun { return m.install(t, "#!/bin/sh\necho hello\n") }},
		"nothing to put back": {11, func(m agentMachine) scriptRun { return m.run(t, "restore", Sha256([]byte(old))) }},
		"somebody stopped it": {10, func(m agentMachine) scriptRun {
			write(t, filepath.Join(m.dir, "host/stopped"), "")
			return m.install(t, next)
		}},
		"a mode it has not got": {2, func(m agentMachine) scriptRun { return m.run(t, "join") }},
	} {
		t.Run(name, func(t *testing.T) {
			m := joinedAgent(t, old)
			r := c.run(m)
			eq(t, c.exit, r.exit, r.out)
			eq(t, old, readFile(t, m.program))
			eq(t, "", m.log(t))
			eq(t, 0, len(m.leftovers(t)))
		})
	}
	// Never on a machine without the agent.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "state/nodes-agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "state", StagedAgent), next)
	eq(t, scriptRun{10, "absent"}, runHostScript(t, dir, agentSystemctl, AgentScript, "install", Sha256([]byte(next)), Sha256([]byte(old))))
	check(t, !exists(filepath.Join(dir, "host/usr")))
}

func TestTheAgentsHelper(t *testing.T) {
	fake := newScripted()
	log, _ := newLog()
	h := &dockerAgentHost{docker: fake.docker(time.Second), runnerID: "28272007-x", image: func(context.Context) string { return "img:1" }, log: log}
	sha := strings.Repeat("1", 64)
	fake.prefix("docker run", ok(sha+" "+buildA+"\n"))
	got, okay := h.ReadAgent(bg)
	check(t, okay)
	eq(t, InstalledAgent{SHA256: sha, Build: buildA}, got)
	argv := strings.Join(fake.recorded()[0], " ")
	for _, part := range []string{"--name qits-system-runner-nodes-agent-", "--privileged", "--pid=host", "--network none", ":ro"} {
		check(t, strings.Contains(strings.ReplaceAll(argv, "--network=none", "--network none"), part), part, argv)
	}
	for out, want := range map[string]InstalledAgent{"absent": {Why: "absent"}, "stopped": {Why: "stopped"}, sha + " -": {SHA256: sha, Build: sha}} {
		fake.prefix("docker run", ok(out))
		got, okay = h.ReadAgent(bg)
		eq(t, true, okay)
		eq(t, want, got)
	}
	fake.prefix("docker run", ok("no such thing"))
	_, okay = h.ReadAgent(bg)
	eq(t, false, okay)
	h.image = func(context.Context) string { return "" }
	check(t, !h.InstallAgent(bg, sha, sha).OK())
}

// fails makes a tool of the helper fail when its arguments match a pattern of the shell. A copy that fails leaves a part, as
// on a full disk.
func (m agentMachine) fails(t *testing.T, tool, pattern string) {
	t.Helper()
	bin := filepath.Join(m.dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	part := ""
	if tool == "cp" {
		part = "for to; do :; done; echo part > \"$to\"; "
	}
	stub(t, filepath.Join(bin, tool), "#!/bin/sh\ncase \"$*\" in "+pattern+") "+part+"echo no space left >&2; exit 1;; esac\nexec /bin/"+tool+" \"$@\"\n")
}

// An answer says that the old agent is back only when its program and its unit are.
func TestTheAgentScriptSaysWhenTheOldOneIsNotBack(t *testing.T) {
	old, next, crash := anAgent(buildA, "old"), anAgent(buildB, "new"), anAgent(buildB, "crash")
	const oldUnit = "[Service]\n# the old unit\n"
	for name, c := range map[string]struct {
		tool, pattern string
		restore       bool
		program       string // that is installed
		exit          int
		says          string
		left, unit    string // what is in place afterwards
		restarts      int
	}{
		"install, no space to stage":                {"cp", "*/state/*", false, next, 11, "could not stage", old, oldUnit, 0},
		"install, no space to keep the old program": {"cp", "*nodes-agent.old", false, next, 11, "could not keep the old program", old, oldUnit, 0},
		"install, no space to keep the old unit":    {"cp", "*service.old", false, next, 11, "could not keep the old program", old, oldUnit, 0},
		"install, the program is not swapped":       {"mv", "*nodes-agent.new*", false, next, 11, "could not swap", old, oldUnit, 0},
		"install, the unit is not swapped":          {"mv", "*service.new*", false, next, 11, "could not swap", old, oldUnit, 0},
		"install, the program does not come back":   {"mv", "*nodes-agent.old*", false, crash, 22, "the old program could not be put back", crash, "# of crash", 1},
		"install, the unit does not come back":      {"mv", "*service.old*", false, crash, 22, "the old program could not be put back", old, "# of crash", 2},
		"install, neither swapped nor back":         {"mv", "*service.new*|*nodes-agent.old*", false, next, 22, "the old program could not be put back", next, oldUnit, 0},
		"install, coming back needs no space":       {"cp", "*.old*.new", false, crash, 20, "rolled back", old, oldUnit, 2},
		"restore, it needs no space":                {"cp", "*", true, next, 0, "restored", old, oldUnit, 2},
		"restore, the program does not come back":   {"mv", "*", true, next, 22, "the old program could not be put back", next, "# of new", 1},
		"restore, the unit does not come back":      {"mv", "*service*", true, next, 22, "the old program could not be put back", old, "# of new", 2},
	} {
		t.Run(name, func(t *testing.T) {
			m := joinedAgent(t, old)
			var r scriptRun
			if c.restore {
				eq(t, scriptRun{0, "updated"}, m.install(t, c.program))
				m.fails(t, c.tool, c.pattern)
				r = m.run(t, "restore", Sha256([]byte(c.program)))
			} else {
				m.fails(t, c.tool, c.pattern)
				r = m.install(t, c.program)
			}
			eq(t, c.exit, r.exit, r.out)
			check(t, strings.Contains(r.out, c.says), r.out)
			check(t, c.left == readFile(t, m.program), "the program in place is another one")
			check(t, strings.Contains(readFile(t, m.unit), c.unit), readFile(t, m.unit))
			eq(t, c.restarts, strings.Count(m.log(t), "restart nodes-agent\n"))
			eq(t, 0, len(m.leftovers(t)))
			if c.exit == agentNotStaged {
				kept, _ := filepath.Glob(filepath.Join(m.dir, "host/*/*/*/*.old"))
				eq(t, 0, len(kept), "a part of a copy is no old program")
			}
		})
	}
}

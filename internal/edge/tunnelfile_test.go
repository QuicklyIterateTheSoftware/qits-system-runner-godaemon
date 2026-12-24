package edge

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// NodeTunnelFileTest: the answer's validation and rendering, the rule for
// what may change, one round against a scripted node, server and probe, and
// the helper script's tunnel modes against a directory standing in for the host.

const (
	tunnelTarget = "28272007-0418-45c1-97f3-6505a89c6502"
	wgKey        = "AAAAAQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAc="
	accessURL    = "https://network-access.qits.example.eu/network-access"
)

// joined is what the access client's tunnel.Save left on the node at the join.
const joined = `{
  "peerId": "00000000-0000-4000-8000-000000000001",
  "tunnelIp": "100.96.0.11",
  "edge": {
    "publicKey": "AAAAAQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAc=",
    "publicAddress": "46.224.171.33",
    "listenPort": 47812,
    "dnsAddress": "100.96.0.1",
    "tunnelCidr": "100.96.0.0/24",
    "mtu": 1380,
    "domain": "wohlben.eu"
  }
}
`

// routed is the same node once the gateway routes qits-private, in the service's compact form.
const routed = `{"peerId":"00000000-0000-4000-8000-000000000001","tunnelIp":"100.96.0.11",` +
	`"edge":{"publicKey":"` + wgKey + `","publicAddress":"46.224.171.33",` +
	`"listenPort":47812,"dnsAddress":"100.96.0.1","tunnelCidr":"100.96.0.0/24",` +
	`"mtu":1380,"domain":"wohlben.eu","routedCidrs":["10.231.0.0/20"]}}`

func mustParse(t *testing.T, text string) Tunnel {
	t.Helper()
	tunnel, err := ParseTunnel(text)
	if err != nil {
		t.Fatal(err)
	}
	return tunnel
}

func TestRenderIsWhatTheAccessClientWrites(t *testing.T) {
	eq(t, joined, mustParse(t, joined).Render())
	r := mustParse(t, routed).Render()
	check(t, strings.HasSuffix(r, "    \"domain\": \"wohlben.eu\",\n"+
		"    \"routedCidrs\": [\n"+
		"      \"10.231.0.0/20\"\n"+
		"    ]\n"+
		"  }\n"+
		"}\n"), r)
	check(t, mustParse(t, routed).Equal(mustParse(t, r)))
	eq(t, "\"a\\u003cb\\u0026\\n\\u2028\"", quoteJSON("a<b&\n\u2028"))
}

func TestAnUnusableAnswerNamesEveryProblem(t *testing.T) {
	bad := strings.NewReplacer("100.96.0.11", "100.97.0.11", wgKey, "short", `"mtu":1380`, `"mtu":100`,
		"10.231.0.0/20", "10.231.0.1/20").Replace(routed)
	_, err := ParseTunnel(bad)
	check(t, err != nil)
	for _, part := range []string{"tunnelIp 100.97.0.11 is outside 100.96.0.0/24", "edge.publicKey", "edge.mtu 100",
		`"10.231.0.1/20" is not an IPv4 network`} {
		check(t, strings.Contains(err.Error(), part), err, " lacks ", part)
	}
	for what, text := range map[string]string{
		"not json":                    "not json",
		"no edge":                     "{}",
		"overlaps the tunnel network": strings.Replace(routed, "10.231.0.0/20", "100.96.0.0/16", 1),
		"routed networks overlap":     strings.Replace(routed, `"10.231.0.0/20"`, `"10.231.0.0/20","10.231.4.0/24"`, 1),
		"a port as a string":          strings.Replace(routed, "47812", `"47812"`, 1),
	} {
		if _, err := ParseTunnel(text); err == nil {
			t.Fatal(what)
		}
	}
	_, err = ParseTunnel("{}")
	eq(t, "the tunnel answer has no edge", err.Error())
}

func TestOnlyTheRoutesAndTheMtuMayChange(t *testing.T) {
	j := mustParse(t, joined)
	eq(t, "", j.DiffersBeyondRoutes(mustParse(t, routed)))
	eq(t, "", j.DiffersBeyondRoutes(mustParse(t, strings.Replace(routed, "1380", "1280", 1))))
	eq(t, "edge.publicKey", j.DiffersBeyondRoutes(mustParse(t, strings.Replace(routed, wgKey, "BAAAAQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAc=", 1))))
	eq(t, "edge.publicAddress", j.DiffersBeyondRoutes(mustParse(t, strings.Replace(routed, "46.224.171.33", "46.224.171.34", 1))))
	eq(t, "edge.listenPort", j.DiffersBeyondRoutes(mustParse(t, strings.Replace(routed, "47812", "47813", 1))))
	eq(t, "tunnelIp", j.DiffersBeyondRoutes(mustParse(t, strings.Replace(routed, "100.96.0.11", "100.96.0.12", 1))))
	eq(t, "routedCidrs [] -> [10.231.0.0/20]", j.DescribeChange(mustParse(t, routed)))
}

// --- one round ----------------------------------------------------------------------------------

type fileFixture struct {
	t           *testing.T
	dir         string
	calls       []string
	logged      []string
	probes      []bool
	hostFile    *string
	installExit int
	restoreExit int
	stdout      string // of an install
	stderr      string
}

func newFileFixture(t *testing.T) *fileFixture {
	j := joined
	return &fileFixture{t: t, dir: t.TempDir(), hostFile: &j}
}

func (f *fileFixture) ReadTunnel(context.Context) (string, bool) {
	f.calls = append(f.calls, "read")
	if f.hostFile == nil {
		return "", false
	}
	return *f.hostFile, true
}

func (f *fileFixture) InstallTunnel(_ context.Context, sha string) runner.DockerResult {
	f.calls = append(f.calls, "install")
	staged, err := os.ReadFile(filepath.Join(f.dir, StagedTunnelFile))
	if err != nil {
		f.t.Fatal(err)
	}
	eq(f.t, Sha256(staged), sha)
	if f.installExit == 0 || f.installExit == NotPutBack {
		s := string(staged)
		f.hostFile = &s
	}
	return runner.DockerResult{ExitCode: f.installExit, Stdout: f.stdout, Stderr: f.stderr}
}

func (f *fileFixture) RestoreTunnel(context.Context) runner.DockerResult {
	f.calls = append(f.calls, "restore")
	if f.restoreExit == 0 {
		j := joined
		f.hostFile = &j
	}
	return runner.DockerResult{ExitCode: f.restoreExit}
}

func (f *fileFixture) file(fetch Fetch) *TunnelFile {
	tf := NewTunnelFile(accessURL, tunnelTarget, f.dir, f, fetch,
		func(context.Context) (string, error) { return "the-bearer", nil },
		func(server netip.AddrPort, name string, _ time.Duration) bool {
			eq(f.t, "100.96.0.1", server.Addr().String())
			eq(f.t, "system.qits.example.eu", name)
			f.calls = append(f.calls, "probe")
			if len(f.probes) == 0 {
				return true
			}
			p := f.probes[0]
			f.probes = f.probes[1:]
			return p
		}, "system.qits.example.eu", func(context.Context, time.Duration) error { return nil }, nil)
	tf.log = func(level slog.Level, message string) {
		if level != slog.LevelDebug {
			f.logged = append(f.logged, message)
		}
	}
	return tf
}

func (f *fileFixture) serving(body string) Fetch {
	return func(_ context.Context, url, bearer string, _ []string) (Answer, error) {
		eq(f.t, accessURL+"/api/nodes/"+tunnelTarget+"/tunnel", url)
		eq(f.t, "the-bearer", bearer)
		f.calls = append(f.calls, "fetch")
		return Answer{Status: 200, Body: []byte(body)}, nil
	}
}

func (f *fileFixture) silentAfterTheFirst(n int) {
	f.probes = append([]bool{true}, make([]bool, n)...)
}

func TestANewRouteIsWrittenAndCheckedOnce(t *testing.T) {
	f := newFileFixture(t)
	tf := f.file(f.serving(routed))
	tf.Round(bg)
	eq(t, []string{"fetch", "read", "probe", "install", "probe"}, f.calls)
	eq(t, mustParse(t, routed).Render(), *f.hostFile)
	eq(t, "applied", tf.State())
	check(t, !exists(filepath.Join(f.dir, StagedTunnelFile)), "the staged file is removed")
	f.calls = nil
	tf.Round(bg)
	eq(t, []string{"fetch", "read"}, f.calls, "a current file writes nothing")
	eq(t, "current", tf.State())
}

func TestAnEqualAnswerWritesNothing(t *testing.T) {
	f := newFileFixture(t)
	f.file(f.serving(strings.ReplaceAll(joined, "\n", ""))).Round(bg)
	eq(t, []string{"fetch", "read"}, f.calls)
	eq(t, joined, *f.hostFile)
}

func TestATunnelThatDoesNotComeBackIsRestoredAndNotTriedAgain(t *testing.T) {
	f := newFileFixture(t)
	f.silentAfterTheFirst(100)
	tf := f.file(f.serving(routed))
	tf.Round(bg)
	eq(t, "restored", tf.State())
	eq(t, joined, *f.hostFile)
	check(t, slices.Contains(f.calls, "restore"), f.calls)
	probes := 0
	for _, c := range f.calls {
		if c == "probe" {
			probes++
		}
	}
	eq(t, 1+int(TunnelBack/TunnelProbeEvery), probes, "one probe before, then a bounded number after")
	f.calls = nil
	tf.Round(bg)
	eq(t, []string{"fetch", "read"}, f.calls, "the same answer is not tried again")
}

// Docker did not run the restore (its name was taken): the node must not stay without a tunnel.
func TestARestoreDockerDidNotRunIsTriedAgainFirstThingInTheNextRound(t *testing.T) {
	f := newFileFixture(t)
	f.silentAfterTheFirst(100)
	f.restoreExit = 125
	tf := f.file(f.serving(routed))
	tf.Round(bg)
	eq(t, "restore-failed", tf.State())
	check(t, strings.Contains(f.logged[len(f.logged)-1], "it tries again in the next round"), f.logged)
	f.calls = nil
	tf.Round(bg)
	eq(t, []string{"probe", "restore"}, f.calls, "before what needs the tunnel")
	f.restoreExit = 0
	f.calls = nil
	tf.Round(bg)
	eq(t, []string{"probe", "restore"}, f.calls)
	eq(t, "restored", tf.State())
	eq(t, joined, *f.hostFile)
	f.calls = nil
	f.probes = nil
	tf.Round(bg)
	eq(t, []string{"fetch", "read"}, f.calls)
}

// The helper's own answer is final, and a tunnel that answers again needs no restore.
func TestARestoreIsNotTriedAgainWhenItRanOrTheTunnelAnswers(t *testing.T) {
	for _, exit := range []int{21, 125} {
		f := newFileFixture(t)
		f.silentAfterTheFirst(int(TunnelBack / TunnelProbeEvery))
		f.restoreExit = exit
		tf := f.file(f.serving(routed))
		tf.Round(bg)
		eq(t, "restore-failed", tf.State())
		f.calls = nil
		tf.Round(bg)
		check(t, !slices.Contains(f.calls, "restore"), exit, f.calls)
	}
}

func TestAUnitThatDoesNotStayUpIsPutBackByTheHelper(t *testing.T) {
	f := newFileFixture(t)
	f.installExit = RolledBack
	tf := f.file(f.serving(routed))
	tf.Round(bg)
	eq(t, "rolled-back", tf.State())
	eq(t, joined, *f.hostFile)
	f.calls = nil
	tf.Round(bg)
	eq(t, []string{"fetch", "read"}, f.calls)
}

func TestAnOldFileThatIsNotBackIsAnErrorAndTheAnswerNotTriedAgain(t *testing.T) {
	f := newFileFixture(t)
	f.installExit = NotPutBack
	f.stdout, f.stderr = "on the way\nthe helper's sentence\n", "mv: no space left\n"
	tf := f.file(f.serving(routed))
	var errs []string
	tf.log = func(level slog.Level, message string) {
		if level == slog.LevelError {
			errs = append(errs, message)
		}
	}
	tf.Round(bg)
	eq(t, []string{"system-runner could not update tunnel.json (routedCidrs [] -> [10.231.0.0/20]): the helper's sentence. On the node:" +
		" mv -f /etc/qits/node-tunnel/tunnel.json.old /etc/qits/node-tunnel/tunnel.json && systemctl restart qits-node-tunnel"}, errs)
	eq(t, []string{"fetch", "read", "probe", "install"}, f.calls, "nothing to wait for")
	f.calls = nil
	tf.Round(bg)
	j := joined
	f.hostFile = &j // somebody put the old one back
	tf.Round(bg)
	eq(t, []string{"fetch", "read", "fetch", "read"}, f.calls)
	eq(t, 1, len(errs))
}

func TestATunnelSilentBeforeIsNotCheckedAfter(t *testing.T) {
	f := newFileFixture(t)
	f.probes = []bool{false}
	tf := f.file(f.serving(routed))
	tf.Round(bg)
	eq(t, []string{"fetch", "read", "probe", "install"}, f.calls)
	eq(t, "applied", tf.State())
}

func TestAnotherEndpointIsRefused(t *testing.T) {
	f := newFileFixture(t)
	tf := f.file(f.serving(strings.Replace(routed, "46.224.171.33", "203.0.113.7", 1)))
	tf.Round(bg)
	eq(t, []string{"fetch", "read"}, f.calls)
	eq(t, "foreign-edge.publicAddress", tf.State())
	eq(t, joined, *f.hostFile)
}

func TestARefusalLeavesTheNodeAndIsLoggedOncePerChange(t *testing.T) {
	f := newFileFixture(t)
	status := 403
	tf := f.file(func(context.Context, string, string, []string) (Answer, error) {
		f.calls = append(f.calls, "fetch")
		if status == 0 {
			return Answer{}, errors.New("connection refused")
		}
		return Answer{Status: status}, nil
	})
	tf.Round(bg)
	tf.Round(bg)
	tf.Round(bg)
	eq(t, 1, len(f.logged), f.logged)
	check(t, strings.Contains(f.logged[0], "403"), f.logged[0])
	status = 404
	tf.Round(bg)
	tf.Round(bg)
	status = 0
	tf.Round(bg)
	tf.Round(bg)
	status = 403
	tf.Round(bg)
	eq(t, 4, len(f.logged), f.logged)
	eq(t, []string{"fetch", "fetch", "fetch", "fetch", "fetch", "fetch", "fetch", "fetch"}, f.calls)
	eq(t, joined, *f.hostFile)
}

func TestAnInvalidAnswerOrFileTouchesNothing(t *testing.T) {
	f := newFileFixture(t)
	tf := f.file(f.serving(strings.Replace(routed, wgKey, "nope", 1)))
	tf.Round(bg)
	eq(t, "invalid-answer", tf.State())
	broken := "{ broken"
	f.hostFile = &broken
	g := f.file(f.serving(routed))
	g.Round(bg)
	eq(t, "invalid-file", g.State())
	absent := "absent"
	f.hostFile = &absent
	h := f.file(f.serving(routed))
	h.Round(bg)
	eq(t, "absent", h.State())
	f.hostFile = nil
	i := f.file(f.serving(routed))
	i.Round(bg)
	eq(t, "unreadable", i.State())
	check(t, !slices.Contains(f.calls, "install"), f.calls)
}

// --- the helper's tunnel modes, against a directory --------------------------------------------

// fileSystemctl keeps the unit up unless tunnel.json says "crash".
const fileSystemctl = "#!/bin/sh\n" +
	"T=\"$QITS_HOST_ROOT/etc/qits/node-tunnel/tunnel.json\"\n" +
	"echo \"$*\" >> \"$QITS_HOST_ROOT/systemctl.log\"\n" +
	"case \"$1\" in\n" +
	"  restart) exit 0 ;;\n" +
	"  show) if grep -q crash \"$T\"; then date +%N; else echo 42; fi ;;\n" +
	"  is-active) if grep -q crash \"$T\"; then echo activating; else echo active; fi ;;\n" +
	"esac\n"

func joinedFileHost(t *testing.T, dir string) string {
	host := filepath.Join(dir, "host")
	for _, d := range []string{"usr/local/bin", "etc/systemd/system", "etc/qits/node-tunnel"} {
		if err := os.MkdirAll(filepath.Join(host, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(host, "etc/systemd/system/qits-node-tunnel.service"), "[Unit]\n")
	write(t, filepath.Join(host, "usr/local/bin/qits-node-tunnel"), "binary\n")
	file := filepath.Join(host, "etc/qits/node-tunnel/tunnel.json")
	write(t, file, joined)
	if err := os.Chmod(file, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestTheScriptReadsTheFileOrSaysAbsent(t *testing.T) {
	dir := t.TempDir()
	r := runScript(t, dir, fileSystemctl, "tunnel-read", "")
	eq(t, scriptRun{0, "absent"}, r)
	joinedFileHost(t, dir)
	r = runScript(t, dir, fileSystemctl, "tunnel-read", "")
	eq(t, scriptRun{0, strings.TrimSpace(joined)}, r)
}

func TestTheScriptSwapsTheFileKeepsTheOldOneAndRestarts(t *testing.T) {
	dir := t.TempDir()
	file := joinedFileHost(t, dir)
	rendered := mustParse(t, routed).Render()
	stageAt(t, dir, StagedTunnelFile, []byte(rendered))
	r := runScript(t, dir, fileSystemctl, "tunnel-install", Sha256([]byte(rendered)))
	eq(t, 0, r.exit, r.out)
	eq(t, rendered, readFile(t, file))
	st, _ := os.Stat(file)
	eq(t, os.FileMode(0o600), st.Mode().Perm())
	eq(t, joined, readFile(t, file+".old"))
	check(t, !exists(file+".new"))
	check(t, strings.HasPrefix(readFile(t, filepath.Join(dir, "host/systemctl.log")), "restart"))

	back := runScript(t, dir, fileSystemctl, "tunnel-restore", "")
	eq(t, 0, back.exit, back.out)
	eq(t, joined, readFile(t, file))
}

func TestAFileThatDoesNotStayUpIsPutBack(t *testing.T) {
	dir := t.TempDir()
	file := joinedFileHost(t, dir)
	stageAt(t, dir, StagedTunnelFile, []byte("crash\n"))
	r := runScript(t, dir, fileSystemctl, "tunnel-install", Sha256([]byte("crash\n")))
	eq(t, RolledBack, r.exit, r.out)
	eq(t, joined, readFile(t, file))
	eq(t, 2, strings.Count(readFile(t, filepath.Join(dir, "host/systemctl.log")), "restart"))
}

func TestAStagedFileOfAnotherDigestTouchesNothing(t *testing.T) {
	dir := t.TempDir()
	file := joinedFileHost(t, dir)
	stageAt(t, dir, StagedTunnelFile, []byte(routed))
	r := runScript(t, dir, fileSystemctl, "tunnel-install", Sha256(nil))
	eq(t, 11, r.exit, r.out)
	eq(t, joined, readFile(t, file))
	check(t, !exists(filepath.Join(dir, "host/systemctl.log")))
}

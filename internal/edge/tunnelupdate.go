package edge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// The node's qits-node-tunnel follows the released one (qits-2385). Every
// TunnelEvery, from TunnelFirst after the first Ack, on a goroutine of its own:
// the host binary's SHA-256 (read once per process by the helper, mode
// digest; a host that has not joined ends the schedule with one INFO line);
// GET <network-access>/api/nodes/qits-node-tunnel with the runner's bearer and
// If-None-Match naming that digest (and the refused ones); a 200's body must
// be its SHA-256 ETag, is staged in the state volume, and the helper (mode
// install) swaps it in and restarts the unit, rolling back when it does not
// stay up. A digest that was rolled back, or whose old one could not be put
// back, is not tried again by this process. After each round, while the node
// has joined, TunnelFile refreshes tunnel.json through the same helper
// (qits-3259).
//
// The helper runs the runner's own image, privileged with the host's PID
// namespace, under one fixed name: a second runner on the node (a rollover's
// successor) fails its run rather than swap at the same time. A helper that
// holds the name and cannot be swapping is a leftover and is removed first
// (qits-4383). Never panics. Java: NodeTunnelUpdate.

const (
	// TunnelFirst is the first round's delay after Start.
	TunnelFirst = time.Minute
	// TunnelEvery is the delay between two rounds.
	TunnelEvery = 5 * time.Minute
	// LeaveWait is how long LeaveNetwork waits for a round under way.
	LeaveWait = 60 * time.Second
	// TunnelPurpose is the helper's name purpose: qits-system-runner-node-tunnel-<id8>.
	TunnelPurpose = "node-tunnel"
	// StagedTunnelBinary is where the staged binary sits below the state directory.
	StagedTunnelBinary = "node-tunnel/qits-node-tunnel"
	// VersionHeader names the served release.
	VersionHeader = "X-Qits-Version"
	// RolledBack is the helper's exit when the new file or binary did not stay up and the old one is back.
	RolledBack = 20
	// NotPutBack is the helper's exit when the old one could not be put back, or not whole.
	NotPutBack = 22
)

// TunnelScript is the helper's script; $1 is the mode (digest, install,
// tunnel-read, tunnel-install, tunnel-restore or leave), $2 the staged file's
// digest. QITS_HOST_ROOT and QITS_STAGE are unset in production and point a
// test at a directory.
//
// Both installs keep the old one as .old, and put it back by renaming, which
// needs no space, when the new one does not stay up. Their exits:
//
//   - 0: updated;
//   - 10, 11: not joined, or not prepared: nothing was changed;
//   - 20 (RolledBack), 21: the old one is back, and stays up or does not;
//   - 22 (NotPutBack): the old one is not back: the new one is still installed.
const TunnelScript = `set -u
H=${QITS_HOST_ROOT:-/proc/1/root}
S=${QITS_STAGE:-/state}
B=$H/usr/local/bin/qits-node-tunnel
U=qits-node-tunnel
if [ ! -f "$H/etc/systemd/system/$U.service" ] || [ ! -f "$B" ]; then
  echo absent
  case "$1" in digest|tunnel-read|leave) exit 0 ;; esac
  exit 10
fi
if [ "$1" = digest ]; then sha256sum "$B" | cut -d' ' -f1; exit 0; fi
F=$H/etc/qits/node-tunnel/tunnel.json
if [ "$1" = tunnel-read ]; then
  if [ -f "$F" ]; then cat "$F"; else echo absent; fi
  exit 0
fi
host() { nsenter -t 1 -m -u -i -n -p -- "$@"; }
if [ "$1" = leave ]; then
  host systemctl disable --now "$U" || { echo "could not disable $U"; exit 12; }
  echo left; exit 0
fi
up() {
  host systemctl restart "$U" || return 1
  sleep 3; a=$(host systemctl show -p MainPID --value "$U")
  sleep 7; b=$(host systemctl show -p MainPID --value "$U")
  [ "$(host systemctl is-active "$U")" = active ] && [ -n "$a" ] && [ "$a" != 0 ] && [ "$a" = "$b" ]
}
if [ "$1" = tunnel-install ]; then
  cp "$S/node-tunnel/tunnel.json" "$F.new" && chmod 0600 "$F.new" \
    || { rm -f "$F.new"; echo "could not stage $F.new"; exit 11; }
  if [ "$(sha256sum "$F.new" | cut -d' ' -f1)" != "$2" ]; then
    rm -f "$F.new"; echo "the staged file is not $2"; exit 11
  fi
  cp -p "$F" "$F.old" || { rm -f "$F.new" "$F.old"; echo "could not keep $F.old"; exit 11; }
  mv -f "$F.new" "$F" || { rm -f "$F.new"; echo "could not swap $F"; exit 11; }
  if up; then echo updated; exit 0; fi
  mv -f "$F.old" "$F" \
    || { echo "the new file did not stay up, and the old file could not be put back: the new one is still installed"; exit 22; }
  if up; then echo "rolled back"; exit 20; fi
  echo "rolled back, and the old file does not stay up either"; exit 21
fi
if [ "$1" = tunnel-restore ]; then
  [ -f "$F.old" ] || { echo "no $F.old"; exit 11; }
  cp -p "$F.old" "$F.new" && mv -f "$F.new" "$F" \
    || { rm -f "$F.new"; echo "could not restore $F"; exit 11; }
  if up; then echo restored; exit 0; fi
  echo "restored, and the unit does not stay up"; exit 21
fi
[ "$1" = install ] || { echo "unknown mode $1"; exit 2; }
cp "$S/node-tunnel/qits-node-tunnel" "$B.new" && chmod 0755 "$B.new" \
  || { rm -f "$B.new"; echo "could not stage $B.new"; exit 11; }
if [ "$(sha256sum "$B.new" | cut -d' ' -f1)" != "$2" ]; then
  rm -f "$B.new"; echo "the staged binary is not $2"; exit 11
fi
cp -p "$B" "$B.old" || { rm -f "$B.new" "$B.old"; echo "could not keep $B.old"; exit 11; }
mv -f "$B.new" "$B" || { rm -f "$B.new" "$B.old"; echo "could not swap $B"; exit 11; }
if up; then rm -f "$B.old"; echo updated; exit 0; fi
mv -f "$B.old" "$B" \
  || { echo "the new binary did not stay up, and the old binary could not be put back: the new one is still installed"; exit 22; }
if up; then echo "rolled back"; exit 20; fi
echo "rolled back, and the old binary does not stay up either"; exit 21
`

// TunnelHost is the node's side of the binary; the seam a test scripts.
type TunnelHost interface {
	// Digest is the host binary's digest, "absent" when the node has not joined; ok false when unreadable.
	Digest(ctx context.Context) (digest string, ok bool)
	// Install installs the staged binary of sha256: the helper's result.
	Install(ctx context.Context, sha256 string) runner.DockerResult
	// Leave stops the host's unit and keeps it from starting again: the helper's result.
	Leave(ctx context.Context) runner.DockerResult
	// SharedWithAnotherRunner is whether another target's runner runs on this node; known false when docker does not say.
	SharedWithAnotherRunner(ctx context.Context) (shared, known bool)
}

// TunnelUpdate keeps the node's qits-node-tunnel current.
type TunnelUpdate struct {
	url      string
	stateDir string
	host     TunnelHost
	fetch    Fetch
	bearer   Bearer
	file     *TunnelFile
	log      *slog.Logger

	mu      sync.Mutex
	started bool
	stopped bool
	stop    chan struct{}
	done    chan struct{}

	// Only the update goroutine touches these.
	hostDigest string
	refused    []string
}

// NewTunnelUpdate follows network-access at url ("" when none derives).
func NewTunnelUpdate(url, stateDir string, host TunnelHost, fetch Fetch, bearer Bearer, log *slog.Logger) *TunnelUpdate {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &TunnelUpdate{url: url, stateDir: stateDir, host: host, fetch: fetch, bearer: bearer, log: log,
		stop: make(chan struct{})}
}

// WithFile refreshes file after each round as well; before Start.
func (u *TunnelUpdate) WithFile(file *TunnelFile) *TunnelUpdate {
	u.file = file
	return u
}

// Start begins the schedule; once per process, a later call changes nothing.
func (u *TunnelUpdate) Start() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.started || u.stopped {
		return
	}
	u.started = true
	if u.url == "" {
		u.log.Info("system-runner does not follow qits-node-tunnel: its server URL is not" +
			" https://system.<platform domain>, so no network-access URL derives")
		return
	}
	u.done = make(chan struct{})
	go u.loop()
}

// Scheduled reports whether a schedule runs.
func (u *TunnelUpdate) Scheduled() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.done == nil {
		return false
	}
	select {
	case <-u.done:
		return false
	default:
		return true
	}
}

func (u *TunnelUpdate) loop() {
	defer close(u.done)
	// A round under way runs to its end, as the Java's executor.shutdown lets it.
	ctx := context.Background()
	wait := TunnelFirst
	for {
		t := time.NewTimer(wait)
		select {
		case <-u.stop:
			t.Stop()
			return
		case <-t.C:
		}
		if !u.checkSafely(ctx) {
			return
		}
		wait = TunnelEvery
	}
}

// Close ends the schedule; a round under way finishes. Java: close.
func (u *TunnelUpdate) Close() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.stopped {
		u.stopped = true
		close(u.stop)
	}
}

// Leave takes the node off the private network (qits-4390): the target was
// deleted, and its node's peer with it, so the host's tunnel is stopped and
// disabled. The binary, the key and the unit file stay for a later join.
// Another target's runner on the node keeps the tunnel. After a round under
// way (up to LeaveWait), since both use the helper's one name. Never panics.
func (u *TunnelUpdate) Leave(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			u.log.Warn(fmt.Sprintf("system-runner could not stop qits-node-tunnel: %v", r))
		}
	}()
	u.Close()
	u.mu.Lock()
	done := u.done
	u.mu.Unlock()
	if done != nil {
		t := time.NewTimer(LeaveWait)
		select {
		case <-done:
		case <-t.C:
			u.log.Warn("system-runner still updates qits-node-tunnel; it tries to stop it anyway")
		case <-ctx.Done():
		}
		t.Stop()
	}
	shared, known := u.host.SharedWithAnotherRunner(ctx)
	if !known || shared {
		why := "another runner is on this node"
		if !known {
			why = "docker did not say whether another runner is on this node"
		}
		u.log.Warn("system-runner leaves qits-node-tunnel running: " + why)
		return
	}
	left := u.host.Leave(ctx)
	if left.OK() {
		u.log.Info("system-runner took its node off the private network: " + strings.TrimSpace(left.Stdout))
	} else {
		u.log.Warn("system-runner could not stop qits-node-tunnel; run `systemctl disable --now" +
			" qits-node-tunnel` on the node: " + left.Detail())
	}
}

func (u *TunnelUpdate) checkSafely(ctx context.Context) bool {
	joined := true
	func() {
		defer func() {
			if r := recover(); r != nil {
				u.log.Warn(fmt.Sprintf("system-runner could not check qits-node-tunnel: %v", r))
			}
		}()
		joined = u.Check(ctx)
	}()
	if joined && u.file != nil {
		u.file.RoundSafely(ctx)
	}
	return joined
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Check is one round. It answers whether to go on.
func (u *TunnelUpdate) Check(ctx context.Context) bool {
	if u.hostDigest == "" {
		read, ok := u.host.Digest(ctx)
		if !ok {
			return true
		}
		if read == "absent" {
			u.log.Info("system-runner's node has not joined the private network; it does not follow qits-node-tunnel")
			u.Close()
			return false
		}
		u.hostDigest = read
	}
	bctx, cancel := context.WithTimeout(ctx, time.Minute)
	token, err := u.bearer(bctx)
	cancel()
	if err != nil {
		u.log.Warn("system-runner cannot ask for qits-node-tunnel: no bearer (" + err.Error() + ")")
		return true
	}
	known := append([]string{u.hostDigest}, u.refused...)
	answer, err := u.fetch(ctx, u.url+"/api/nodes/qits-node-tunnel", token, known)
	if err != nil {
		u.log.Warn("system-runner could not ask " + u.url + " for qits-node-tunnel: " + err.Error())
		return true
	}
	if answer.Status == 304 {
		u.log.Debug("system-runner's qits-node-tunnel " + briefDigest(u.hostDigest) + " is current")
		return true
	}
	if answer.Status != 200 {
		u.log.Warn("system-runner asked for qits-node-tunnel and got " + strconv.Itoa(answer.Status))
		return true
	}
	served := Sha256(answer.Body)
	etag := unquoteETag(answer.ETag)
	if !sha256Hex.MatchString(etag) {
		u.log.Warn("system-runner refuses a qits-node-tunnel download that states no SHA-256 ETag")
		return true
	}
	if etag != served {
		u.log.Warn(fmt.Sprintf("system-runner refuses a qits-node-tunnel download whose digest %s is not its ETag %s",
			briefDigest(served), briefDigest(etag)))
		return true
	}
	if served == u.hostDigest || slices.Contains(u.refused, served) {
		return true
	}
	release := answer.Version
	if release == "" {
		release = "unknown"
	}
	staged := filepath.Join(u.stateDir, StagedTunnelBinary)
	if err := os.MkdirAll(filepath.Dir(staged), 0o755); err != nil {
		u.log.Warn("system-runner could not stage qits-node-tunnel in " + staged + ": " + err.Error())
		return true
	}
	if err := os.WriteFile(staged, answer.Body, 0o644); err != nil {
		u.log.Warn("system-runner could not stage qits-node-tunnel in " + staged + ": " + err.Error())
		return true
	}
	defer func() { _ = os.Remove(staged) }()
	u.log.Info(fmt.Sprintf("system-runner updates qits-node-tunnel from %s to %s (qits-network-access %s)",
		briefDigest(u.hostDigest), briefDigest(served), release))
	result := u.host.Install(ctx, served)
	switch {
	case result.OK():
		u.log.Info(fmt.Sprintf("system-runner updated qits-node-tunnel from %s to %s (qits-network-access %s)",
			briefDigest(u.hostDigest), briefDigest(served), release))
		u.hostDigest = served
	case result.ExitCode == RolledBack:
		u.refused = append(u.refused, served)
		u.log.Warn(fmt.Sprintf("system-runner put qits-node-tunnel %s back: %s (qits-network-access %s) did not stay up",
			briefDigest(u.hostDigest), briefDigest(served), release))
	case result.ExitCode == NotPutBack:
		u.refused = append(u.refused, served)
		u.log.Error(fmt.Sprintf("system-runner could not update qits-node-tunnel from %s to %s (qits-network-access %s): %s. On the node: %s",
			briefDigest(u.hostDigest), briefDigest(served), release, notBack(result, "the old binary"), putBackByHand("/usr/local/bin/qits-node-tunnel")))
		// Read the host again next round: the new one is installed, unless somebody puts the old one back.
		u.hostDigest = ""
	default:
		timed := ""
		if result.TimedOut {
			timed = " (timed out)"
		}
		u.log.Warn(fmt.Sprintf("system-runner could not update qits-node-tunnel from %s to %s: exit %d%s, %s",
			briefDigest(u.hostDigest), briefDigest(served), result.ExitCode, timed, result.Detail()))
		// Read the host again next round: the swap may have happened.
		u.hostDigest = ""
	}
	return true
}

// putBackByHand is the node's command for what NotPutBack left undone at path.
func putBackByHand(path string) string {
	return "mv -f " + path + ".old " + path + " && systemctl restart qits-node-tunnel"
}

// briefDigest is "sha256:" and the first 12 hex digits.
func briefDigest(digest string) string {
	if len(digest) > 12 {
		digest = digest[:12]
	}
	return "sha256:" + digest
}

func unquoteETag(etag string) string {
	tag := strings.TrimSpace(etag)
	tag = strings.TrimPrefix(tag, "W/")
	if len(tag) >= 2 && strings.HasPrefix(tag, `"`) && strings.HasSuffix(tag, `"`) {
		tag = tag[1 : len(tag)-1]
	}
	return strings.ToLower(tag)
}

// Sha256 is the hex SHA-256 of b.
func Sha256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
var appName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
var digits = regexp.MustCompile(`^[0-9]+$`)

// NetworkAccessURL is qits-network-access's base, derived from the runner's
// server URL the way the edge names every application:
// https://system.qits.example.eu -> https://network-access.qits.example.eu/network-access.
// "" unless the URL is https and its host is system. followed by a parent of
// at least three DNS labels.
func NetworkAccessURL(hostURL string) string { return ApplicationURL(hostURL, "network-access") }

// ApplicationURL is application's base on the edge, derived as NetworkAccessURL derives network-access's.
func ApplicationURL(hostURL, application string) string {
	if hostURL == "" || !appName.MatchString(application) {
		return ""
	}
	u, err := url.Parse(strings.TrimSpace(hostURL))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" || u.Opaque != "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	labels := strings.Split(host, ".")
	if len(labels) < 4 || labels[0] != "system" {
		return ""
	}
	for _, l := range labels {
		if !dnsLabel.MatchString(l) {
			return ""
		}
	}
	if digits.MatchString(labels[len(labels)-1]) {
		return ""
	}
	port := ""
	if p := u.Port(); p != "" {
		port = ":" + p
	}
	return "https://" + application + host[strings.Index(host, "."):] + port + "/" + application
}

// --- the helper ---------------------------------------------------------------------------------

// hostHelper is a kind of helper on the host: one name, one script.
type hostHelper struct {
	purpose string
	script  string
	reads   []string // the modes that change nothing on the host
}

var tunnelHelper = hostHelper{purpose: TunnelPurpose, script: TunnelScript, reads: []string{"digest", "tunnel-read"}}

// TunnelHelperArgv is docker run --rm --name <helper> --label <owner> --privileged
// --pid=host --network none -v <state volume>:/state:ro --entrypoint /bin/sh
// <image> -c <TunnelScript> sh <mode> [<digest>].
func TunnelHelperArgv(a docker.Argv, runnerID, image, mode, digest string) ([]string, error) {
	modes := []string{mode}
	if digest != "" {
		modes = append(modes, digest)
	}
	return tunnelHelper.argv(a, runnerID, image, modes...)
}

func (h hostHelper) argv(a docker.Argv, runnerID, image string, args ...string) ([]string, error) {
	return a.HostRun(docker.HostRunRemovedSpec(image).
		Name(identity.MustNodeName(runnerID, h.purpose)).
		Label(identity.OwnerLabel(), runnerID).
		Privileged().
		PidHost().
		Network("none").
		Volume(identity.StateVolume(runnerID) + ":/state:ro").
		Entrypoint("/bin/sh").
		Args(append([]string{"-c", h.script, "sh"}, args...)...).
		Build())
}

// Leftover reports whether a helper, by docker's "<state>|<args as JSON>",
// may be removed: one that runs and changes the host never, as it may be
// between the swap and the check of what it swapped in.
func Leftover(stateAndArgs string) bool { return tunnelHelper.leftover(stateAndArgs) }

func (h hostHelper) leftover(stateAndArgs string) bool {
	state, args, ok := strings.Cut(strings.TrimSpace(stateAndArgs), "|")
	if !ok {
		return false
	}
	switch state {
	case "created", "exited", "dead":
		return true
	case "running":
		return slices.ContainsFunc(h.reads, func(read string) bool { return strings.HasSuffix(args, `"`+read+`"]`) })
	}
	return false
}

// tunnelHelp is one run of the tunnel's helper.
func tunnelHelp(ctx context.Context, d *runner.Docker, runnerID, image, mode, digest string, log *slog.Logger) runner.DockerResult {
	modes := []string{mode}
	if digest != "" {
		modes = append(modes, digest)
	}
	return tunnelHelper.run(ctx, d, runnerID, image, log, modes...)
}

// run is one helper's run; when a leftover holds its name, that is
// removed and it runs again. Removed by its id, and by force only when it is
// a read. A read that docker did not answer in time has its leftover removed
// in the background, the same way (qits-4386); a run that changes the host is
// never cut off.
func (h hostHelper) run(ctx context.Context, d *runner.Docker, runnerID, image string, log *slog.Logger, args ...string) runner.DockerResult {
	argv, err := h.argv(d.Argv, runnerID, image, args...)
	if err != nil {
		return runner.DockerResult{ExitCode: 1, Stderr: err.Error()}
	}
	ran := d.Run(ctx, argv)
	if ran.TimedOut && slices.Contains(h.reads, args[0]) {
		go h.removeLeftover(context.WithoutCancel(ctx), d, runnerID, log)
	}
	if ran.OK() || ran.TimedOut || !strings.Contains(ran.Detail(), "is already in use") {
		return ran
	}
	if !h.removeLeftover(ctx, d, runnerID, log) {
		return ran
	}
	return d.Run(ctx, argv)
}

func (h hostHelper) removeLeftover(ctx context.Context, d *runner.Docker, runnerID string, log *slog.Logger) bool {
	name := identity.MustNodeName(runnerID, h.purpose)
	inspect, err := d.Argv.InspectTypeContainerFormat(name, "{{.Id}}|{{.State.Status}}|{{json .Args}}")
	if err != nil {
		return false
	}
	holds := d.Run(ctx, inspect)
	id, rest, cut := strings.Cut(strings.TrimSpace(holds.Stdout), "|")
	if !holds.OK() || !cut || !h.leftover(rest) {
		return false
	}
	if _, err := docker.RequireReference(id); err != nil {
		return false
	}
	if log != nil {
		log.Info("system-runner removes the leftover " + name + " before its next run")
	}
	rm := []string{d.Binary, "rm", id}
	if strings.HasPrefix(rest, "running|") {
		rm = []string{d.Binary, "rm", "-f", id}
	}
	d.Run(ctx, rm)
	return true
}

// dockerTunnelHost is the production node: helpers from the runner's own image.
type dockerTunnelHost struct {
	docker   *runner.Docker
	runnerID string
	image    func(ctx context.Context) string
	log      *slog.Logger
}

var noImage = runner.DockerResult{ExitCode: 1, Stderr: "no image of its own"}

func (h *dockerTunnelHost) Digest(ctx context.Context) (string, bool) {
	image := h.image(ctx)
	if image == "" {
		return "", false
	}
	read := tunnelHelp(ctx, h.docker, h.runnerID, image, "digest", "", h.log)
	out := strings.TrimSpace(read.Stdout)
	if !read.OK() || !(out == "absent" || sha256Hex.MatchString(out)) {
		h.log.Warn("system-runner could not read the node's qits-node-tunnel: " + read.Detail())
		return "", false
	}
	return out, true
}

func (h *dockerTunnelHost) Install(ctx context.Context, sha string) runner.DockerResult {
	image := h.image(ctx)
	if image == "" {
		return noImage
	}
	return tunnelHelp(ctx, h.docker, h.runnerID, image, "install", sha, h.log)
}

func (h *dockerTunnelHost) Leave(ctx context.Context) runner.DockerResult {
	image := h.image(ctx)
	if image == "" {
		return noImage
	}
	argv, err := TunnelHelperArgv(h.docker.Argv, h.runnerID, image, "leave", "")
	if err != nil {
		return runner.DockerResult{ExitCode: 1, Stderr: err.Error()}
	}
	return h.docker.Run(ctx, argv)
}

func (h *dockerTunnelHost) SharedWithAnotherRunner(ctx context.Context) (bool, bool) {
	label := identity.ProcessLabel()
	argv, err := h.docker.Argv.PsFormatFirst(false, `{{.Label "`+label+`"}}`, []string{"label=" + label})
	if err != nil {
		return false, false
	}
	listed := h.docker.Run(ctx, argv)
	if !listed.OK() {
		return false, false
	}
	for _, id := range strings.Split(listed.Stdout, "\n") {
		if id = strings.TrimSpace(id); id != "" && id != h.runnerID {
			return true, true
		}
	}
	return false, true
}

func (h *dockerTunnelHost) ReadTunnel(ctx context.Context) (string, bool) {
	image := h.image(ctx)
	if image == "" {
		return "", false
	}
	read := tunnelHelp(ctx, h.docker, h.runnerID, image, "tunnel-read", "", h.log)
	out := strings.TrimSpace(read.Stdout)
	if !read.OK() || out == "" {
		h.log.Debug("system-runner could not read the node's tunnel.json: " + read.Detail())
		return "", false
	}
	return out, true
}

func (h *dockerTunnelHost) InstallTunnel(ctx context.Context, sha string) runner.DockerResult {
	image := h.image(ctx)
	if image == "" {
		return noImage
	}
	return tunnelHelp(ctx, h.docker, h.runnerID, image, "tunnel-install", sha, h.log)
}

func (h *dockerTunnelHost) RestoreTunnel(ctx context.Context) runner.DockerResult {
	image := h.image(ctx)
	if image == "" {
		return noImage
	}
	return tunnelHelp(ctx, h.docker, h.runnerID, image, "tunnel-restore", "", h.log)
}

// --- the download -------------------------------------------------------------------------------

// HTTPFetch is the production download asking for accept: no redirects, a
// 10 s connect timeout, 2 min in all, the bearer only over https.
func HTTPFetch(accept string) Fetch {
	client := &http.Client{
		Timeout: 2 * time.Minute,
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return func(ctx context.Context, target, bearer string, known []string) (Answer, error) {
		if !strings.HasPrefix(target, "https://") {
			return Answer{}, errors.New("refuses to send its bearer to a non-https URL")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return Answer{}, err
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Accept", accept)
		if len(known) > 0 {
			quoted := make([]string, len(known))
			for i, d := range known {
				quoted[i] = `"` + d + `"`
			}
			req.Header.Set("If-None-Match", strings.Join(quoted, ", "))
		}
		resp, err := client.Do(req)
		if err != nil {
			return Answer{}, err
		}
		defer resp.Body.Close()
		// The binary is tens of MB at most; past 256 MiB is no release.
		body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
		if err != nil {
			return Answer{}, err
		}
		return Answer{Status: resp.StatusCode, Body: body, ETag: resp.Header.Get("ETag"),
			Version: resp.Header.Get(VersionHeader)}, nil
	}
}

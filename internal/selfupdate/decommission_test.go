package selfupdate

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// The decommission helper's job, ported from the toolkit's DecommissionTest:
// every container of the runner, waited for and removed, its workloads, its
// labelled volumes, the teardown items that are its own, its state volume,
// and itself last, and nothing that is not its own. Plus RunnerLauncherTest's
// helper mode and the runner process's half.

const (
	helperID    = "dddddddddddd"
	stateVolume = "qits-system-runner-state-r1"
)

var fastHelper = HelperTiming{ExitWait: 500 * time.Millisecond, Poll: 20 * time.Millisecond, VolumeAttempts: 3}

func finish(f *fakeDocker, volume string, teardown []runner.TeardownItem) (int, []string) {
	var said []string
	code := Finish(context.Background(), f.docker(10*time.Second), "r1", volume, teardown, helperID, fastHelper,
		func(line string) { said = append(said, line) })
	return code, said
}

// removals are the removals in order, without the reads between them.
func removals(f *fakeDocker) [][]string {
	var out [][]string
	for _, c := range f.allCalls() {
		if c[0] == "rm" || (len(c) > 1 && (c[0] == "volume" || c[0] == "network") && c[1] == "rm") {
			out = append(out, c)
		}
	}
	return out
}

func TestTheHelperRemovesEveryRunnerContainerThenTheWorkloadsThenTheVolumeThenItself(t *testing.T) {
	f := newFakeDocker()
	f.answerFor("ps", "label=qits.system.runner.process=r1", 0, "aaaaaaaaaaaa|2026.928.1|running\nbbbbbbbbbbbb|2026.928.2|exited\n", "")
	f.answerFor("ps", "label=qits.system.runner=r1", 0, "work1\nwork2\n", "")
	f.answerFor("inspect", "aaaaaaaaaaaa", 0, "exited\n", "")
	f.answerFor("inspect", "bbbbbbbbbbbb", 0, "exited\n", "")
	for _, n := range []string{"aaaaaaaaaaaa", "bbbbbbbbbbbb", "work1", "work2"} {
		f.container(n, map[string]string{})
	}
	f.volume(stateVolume, map[string]string{})
	code, said := finish(f, stateVolume, nil)
	equal(t, 0, code, said)
	equal(t, [][]string{
		{"rm", "-f", "aaaaaaaaaaaa"}, {"rm", "-f", "bbbbbbbbbbbb"}, {"rm", "-f", "work1"}, {"rm", "-f", "work2"},
		{"volume", "rm", stateVolume}, {"rm", "-f", helperID}}, removals(f))
	calls := f.allCalls()
	check(t, index(calls, []string{"ps", "-aq", "--filter", "label=qits.system.runner=r1"}) >= 0,
		"the workloads are selected by the exact ownership label", calls)
	waited := index(calls, []string{"inspect", "--format", "{{.State.Status}}", "aaaaaaaaaaaa"})
	check(t, waited >= 0 && waited < index(calls, []string{"rm", "-f", "aaaaaaaaaaaa"}),
		"a running runner is waited for before it is removed")
	equal(t, "runner r1 is decommissioned", said[len(said)-1])
}

// qits-4739: a project's session volume carries the owner label and the prefix, so it goes too.
func TestTheHelperRemovesEveryProjectsSessionVolume(t *testing.T) {
	f := newFakeDocker()
	f.container(helperID, map[string]string{})
	mine := []string{"qits-system-runner-sessions-0b7c1f0e-3f54-4f0e-9a55-0d5c2f6c9e11-r1", "qits-system-runner-sessions-other_P-r1"}
	for _, v := range mine {
		f.volume(v, map[string]string{"qits.system.runner": "r1", "qits.system.runner.project": "p"})
	}
	f.volume("qits-system-runner-sessions-p-r2", map[string]string{"qits.system.runner": "r2"})
	code, said := finish(f, "", nil)
	equal(t, 0, code, said)
	equal(t, [][]string{{"volume", "rm", mine[0]}, {"volume", "rm", mine[1]}, {"rm", "-f", helperID}}, removals(f))
}

// Volumes by label=<labelRoot>=<id> and nothing else.
func TestTheHelperRemovesTheRunnersLabelledVolumesAndNoOther(t *testing.T) {
	f := newFakeDocker()
	f.volume("qits-system-runner-dot-claude-r1", map[string]string{"qits.system.runner": "r1"})
	f.volume("qits-system-runner-work-1", map[string]string{"qits.system.runner": "r1", "qits.system.runner.lease": "w1"})
	f.volume("qits-system-runner-dot-claude-r2", map[string]string{"qits.system.runner": "r2"})
	f.volume("qits-ci-runner-state-r1", map[string]string{"qits.ci.runner": "r1"})
	f.volume("qits-buildkitd-state", map[string]string{})
	f.volume("cs-volume", map[string]string{"qits.containers.managed": "volume"})
	f.volume("qits-system-runner-unlabelled", map[string]string{})
	f.container("qits-system-runner-work-r2", map[string]string{"qits.system.runner": "r2"})
	f.container("work-r1", map[string]string{"qits.system.runner": "r1"})
	code, said := finish(f, "", nil)
	equal(t, 0, code, said)
	equal(t, []string{"cs-volume", "qits-buildkitd-state", "qits-ci-runner-state-r1", "qits-system-runner-dot-claude-r2",
		"qits-system-runner-unlabelled"}, f.volumeNames())
	equal(t, []string{"qits-system-runner-work-r2"}, f.containerNames())
	check(t, index(f.allCalls(), []string{"volume", "ls", "-q", "--filter", "label=qits.system.runner=r1"}) >= 0, f.allCalls())
}

// A label is anybody's to write; a name is what a removal is held to.
func TestALabelledVolumeWithoutThePrefixIsRefusedAndLeavesTheHelperStanding(t *testing.T) {
	f := newFakeDocker()
	f.volume("qits-system-runner-dot-claude-r1", map[string]string{"qits.system.runner": "r1"})
	f.volume("qits-buildkitd-state", map[string]string{"qits.system.runner": "r1"})
	f.volume("someone-elses-data", map[string]string{"qits.system.runner": "r1"})
	code, said := finish(f, "", nil)
	equal(t, 1, code, said)
	equal(t, []string{"qits-buildkitd-state", "someone-elses-data"}, f.volumeNames())
	equal(t, [][]string{{"volume", "rm", "qits-system-runner-dot-claude-r1"}}, removals(f),
		"only the prefixed volume, and not the helper itself")
	for _, foreign := range []string{"qits-buildkitd-state", "someone-elses-data"} {
		found := false
		for _, line := range said {
			found = found || (strings.HasPrefix(line, "refused to remove the labelled volume "+foreign) &&
				strings.Contains(line, "does not start with qits-system-runner-"))
		}
		check(t, found, foreign, said)
	}
	check(t, strings.Contains(said[len(said)-1], "incomplete; this helper stays"), said)
}

func TestATeardownItemWithoutThePrefixIsRefused(t *testing.T) {
	f := newFakeDocker()
	offered := []runner.TeardownItem{
		{Kind: runner.TeardownContainer, Name: "qits-ci-runner-buildkitd"},
		{Kind: runner.TeardownVolume, Name: "qits-buildkitd-state"},
		{Kind: runner.TeardownNetwork, Name: "qits-ci-runner"},
		{Kind: runner.TeardownContainer, Name: "qits-system-runnerx-builder"},
		{Kind: runner.TeardownContainer, Name: "qits-system-runner-builder-r1"},
		{Kind: runner.TeardownNetwork, Name: "qits-system-runner-net-r1"},
	}
	code, said := finish(f, "", offered)
	equal(t, 0, code, said)
	equal(t, [][]string{{"rm", "-f", "qits-system-runner-builder-r1"}, {"network", "rm", "qits-system-runner-net-r1"},
		{"rm", "-f", helperID}}, removals(f), "only the items with this runner's prefix are removed")
	for _, foreign := range []string{"qits-ci-runner-buildkitd", "qits-buildkitd-state", "qits-ci-runner"} {
		check(t, !strings.Contains(f.allString(), foreign+"\n") && !strings.Contains(f.allString(), foreign+" "), foreign, f.allCalls())
		found := false
		for _, line := range said {
			found = found || (strings.HasPrefix(line, "refused") && strings.Contains(line, foreign))
		}
		check(t, found, foreign, said)
	}
}

func TestAStateVolumeOfAnotherNameIsTheOperatorsAndIsLeft(t *testing.T) {
	f := newFakeDocker()
	code, said := finish(f, "operators-own-state", nil)
	equal(t, 0, code, said)
	check(t, !strings.Contains(f.allString(), "operators-own-state"))
	check(t, strings.Contains(strings.Join(said, "\n"), "refused to remove the state volume"), said)
}

func TestAFailingTeardownRemovalIsSaidAndDoesNotFailTheDecommission(t *testing.T) {
	f := newFakeDocker()
	f.answerFor("rm", "qits-system-runner-builder-r1", 1, "", "Error response from daemon: cannot remove container")
	code, said := finish(f, "", []runner.TeardownItem{{Kind: runner.TeardownContainer, Name: "qits-system-runner-builder-r1"}})
	equal(t, 0, code, said)
	check(t, strings.Contains(strings.Join(said, "\n"), "could not remove the container"), said)
}

func TestAVolumeStillInUseIsRetriedAndOneThatStaysLeavesTheHelperStanding(t *testing.T) {
	f := newFakeDocker()
	f.answerFor("volume-rm", stateVolume, 1, "", "Error response from daemon: remove x: volume is in use")
	code, _ := finish(f, stateVolume, nil)
	equal(t, 1, code)
	n := 0
	for _, c := range f.callsOf("volume") {
		if contains(c, stateVolume) {
			n++
		}
	}
	equal(t, 3, n, "retried, since a volume is released late")
	check(t, index(f.allCalls(), []string{"rm", "-f", helperID}) < 0, "a helper that failed stays, with its log")
}

func TestAnAbsentVolumeIsAsGoodAsARemovedOne(t *testing.T) {
	f := newFakeDocker()
	f.answer("volume-rm", 1, "", "Error response from daemon: get x: no such volume")
	code, _ := finish(f, stateVolume, nil)
	equal(t, 0, code)
	check(t, index(f.allCalls(), []string{"rm", "-f", helperID}) >= 0)
}

func TestAListingThatFailsLeavesTheHelperStanding(t *testing.T) {
	f := newFakeDocker()
	f.answerFor("ps", "label=qits.system.runner=r1", 1, "", "Cannot connect to the daemon")
	code, _ := finish(f, "", nil)
	equal(t, 1, code)
	check(t, index(f.allCalls(), []string{"rm", "-f", helperID}) < 0)
}

func TestWithNoVolumeNamedNoNamedVolumeIsTouched(t *testing.T) {
	f := newFakeDocker()
	code, _ := finish(f, "", nil)
	equal(t, 0, code)
	equal(t, [][]string{{"volume", "ls", "-q", "--filter", "label=qits.system.runner=r1"}}, f.callsOf("volume"))
}

// --- helper mode (RunnerLauncherTest) ------------------------------------------------------------

func helperWith(f *fakeDocker) (Helper, *string) {
	var binary string
	return NewHelper(func(b string) *runner.Docker { binary = b; return f.docker(10 * time.Second) },
		func() string { return helperID }, fastHelper), &binary
}

func TestTheDecommissionVariableIsHelperModeNotARunner(t *testing.T) {
	f := newFakeDocker()
	f.volume("qits-system-runner-state-r1", map[string]string{})
	f.volume("qits-system-runner-cache-r1", map[string]string{"qits.system.runner": "r1"})
	f.volume("qits-ci-runner-state-r1", map[string]string{"qits.ci.runner": "r1"})
	f.container("qits-system-runner-builder-r1", map[string]string{})
	f.container("qits-ci-runner-buildkitd", map[string]string{})
	helper, binary := helperWith(f)
	var out bytes.Buffer
	code := helper(context.Background(), settings.MapEnv(map[string]string{
		"QITS_SYSTEM_RUNNER_DECOMMISSION":          "r1",
		"QITS_SYSTEM_RUNNER_DECOMMISSION_VOLUME":   "qits-system-runner-state-r1",
		"QITS_SYSTEM_RUNNER_DECOMMISSION_TEARDOWN": "container:qits-system-runner-builder-r1,container:qits-ci-runner-buildkitd",
		"QITS_SYSTEM_RUNNER_DOCKER_BINARY":         "/usr/local/bin/docker",
	}), "r1", &out)
	equal(t, 0, code, out.String())
	equal(t, "/usr/local/bin/docker", *binary)
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		check(t, strings.HasPrefix(line, "qits-system-runner decommission: "), line)
	}
	check(t, strings.Contains(out.String(), "refused to remove the container qits-ci-runner-buildkitd"), out.String())
	equal(t, []string{"qits-ci-runner-state-r1"}, f.volumeNames())
	equal(t, []string{"qits-ci-runner-buildkitd"}, f.containerNames())
}

func TestAHelperThatCannotReachDockerFailsAndStaysWithItsLog(t *testing.T) {
	f := newFakeDocker()
	f.answer("ps", -1, "", "could not run /no/such/docker: no such file")
	f.answer("volume-ls", -1, "", "could not run /no/such/docker: no such file")
	helper, binary := helperWith(f)
	var out bytes.Buffer
	code := helper(context.Background(), settings.MapEnv(map[string]string{"QITS_SYSTEM_RUNNER_DECOMMISSION": "r1"}), "r1", &out)
	equal(t, 1, code, out.String())
	equal(t, "docker", *binary, "the default binary")
	check(t, strings.Contains(out.String(), "this helper stays"), out.String())
}

func TestATeardownTheHelperCannotReadFailsIt(t *testing.T) {
	helper, _ := helperWith(newFakeDocker())
	var out bytes.Buffer
	code := helper(context.Background(), settings.MapEnv(map[string]string{
		"QITS_SYSTEM_RUNNER_DECOMMISSION_TEARDOWN": "image:x"}), "r1", &out)
	equal(t, 1, code)
	equal(t, "qits-system-runner decommission: failed: teardown entry 'image:x' has no known type\n", out.String())
}

// --- the runner process's half (Decommission.leave) ----------------------------------------------

func TestADecommissionForgetsTheClientStaysDownAndStartsTheHelper(t *testing.T) {
	f := newFakeDocker()
	r := newRig(t, f, selfID)
	state := r.env.Settings.StateDir
	check(t, os.WriteFile(filepath.Join(state, "client.json"), []byte("{}"), 0o600) == nil)
	doc, _ := json.Marshal([]any{map[string]any{"Id": selfID, "Image": "sha256:own",
		"Mounts": []any{map[string]any{"Type": "volume", "Name": stateVolume, "Destination": state}}}})
	f.answerFor("inspect", selfID, 0, string(doc), "")
	r.u.Decommission(context.Background(), []runner.TeardownItem{
		{Kind: runner.TeardownContainer, Name: "qits-system-runner-builder-r1"},
		{Kind: runner.TeardownNetwork, Name: "qits-buildkit"},
	})
	_, err := os.Stat(filepath.Join(state, "client.json"))
	check(t, os.IsNotExist(err), "the revoked client is deleted")
	calls := f.allCalls()
	equal(t, []string{"update", "--restart=no", selfID}, calls[0], "the restart policy goes before anything can fail")
	equal(t, []string{"run", "-d", "--name", "qits-system-runner-r1-decommission", "--network", "none",
		"--label", "qits.system.runner.decommission=r1", "-v", "/var/run/docker.sock:/var/run/docker.sock",
		"-e", "QITS_SYSTEM_RUNNER_DECOMMISSION=r1", "-e", "QITS_SYSTEM_RUNNER_DECOMMISSION_VOLUME=" + stateVolume,
		"-e", "QITS_SYSTEM_RUNNER_DECOMMISSION_TEARDOWN=container:qits-system-runner-builder-r1", "sha256:own"},
		calls[len(calls)-1])
	check(t, !strings.Contains(f.allString(), "qits-buildkit"), "a neighbour's name appears in no argv")
	check(t, strings.Contains(r.said.String(), "refused its domain's teardown network qits-buildkit"), r.said.String())
	check(t, strings.Contains(r.said.String(), "started qits-system-runner-r1-decommission to remove its container and the volume "+stateVolume))
}

func TestADecommissionOutsideAContainerRemovesNothingButTheClient(t *testing.T) {
	f := newFakeDocker()
	r := newRig(t, f, "")
	r.u.Decommission(context.Background(), nil)
	equal(t, 0, len(f.allCalls()))
	check(t, strings.Contains(r.said.String(), "there is no container to remove"), r.said.String())
}

// The session's ctx is the socket's, which a RUNNER_DELETED close is ending
// as the decommission runs: the decommission goes ahead regardless.
func TestADecommissionOutlivesTheSessionsContext(t *testing.T) {
	f := newFakeDocker()
	r := newRig(t, f, selfID)
	doc, _ := json.Marshal([]any{map[string]any{"Id": selfID, "Image": "sha256:own"}})
	f.answerFor("inspect", selfID, 0, string(doc), "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	seen := []error{}
	r.u.docker = runner.NewFakeDocker("docker", 10*time.Second, func(c context.Context, argv []string, d time.Duration) docker.Separated {
		seen = append(seen, c.Err())
		return f.run(c, argv, d)
	})
	r.u.Decommission(ctx, nil)
	r.u.Leave(ctx)
	check(t, len(seen) == 4, f.allCalls())
	for _, err := range seen {
		check(t, err == nil, "a docker call was handed the session's ended ctx")
	}
}

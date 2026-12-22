package housekeeping

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
)

// The port of DockerOperationsTest: each op's argv exactly, ownership by name
// and label before anything else runs, the runner's own container and its
// mirror refused for the mutating ops, the limits and caps, and the
// container's own secrets redacted from logs and exec.

const (
	doTarget   = "r1"
	doLease    = "qits-system-runner-lease-l1-r1"
	doSelf     = "qits-system-runner-r1"
	doVolume   = "qits-system-runner-work-ws-42-r1"
	doToken    = "qits_tok_SECRET123"
	doPassword = "hunter22"
	doLegacy   = "qits-workspaces-runner-ws-5053-8d45fd1d"
)

var (
	doLegacyID    = strings.Repeat("a", 64)
	doMirror      = identity.MustNodeName(doTarget, "mirror")
	doMirrorState = identity.MustNodeName(doTarget, "mirror-state")
	doMirrorImgs  = identity.MustNodeName(doTarget, "mirror-images")
	doOtherMirror = identity.MustNodeName("r2", "mirror")
	doOtherState  = identity.MustNodeName("r2", "mirror-state")
)

type opsFixture struct {
	fake    *fakeDocker
	ops     *DockerOperations
	mu      sync.Mutex
	clock   time.Time
	elapses time.Duration
	now     time.Time
}

func newOpsFixture() *opsFixture {
	f := &opsFixture{fake: newFake(), clock: time.Unix(0, 0), now: time.Date(2026, 12, 22, 0, 37, 41, 0, time.UTC)}
	f.fake.fallback = docker.Separated{ExitCode: 1, StderrTail: "Error response from daemon: No such object"}
	f.fake.before = func([]string) {
		f.mu.Lock()
		f.clock = f.clock.Add(f.elapses)
		f.mu.Unlock()
	}
	d := f.fake.docker()
	f.ops = NewDockerOperations(doTarget, d, NewHostCleanup(doTarget, d), nil)
	f.ops.mono = func() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.clock }
	f.ops.now = func() time.Time { return f.now }
	return f
}

func (f *opsFixture) ask(op protocol.DockerOp, name *string) protocol.DockerResult {
	return f.ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: op, Name: name})
}

func inspectJSON(labels map[string]string, env ...string) string {
	c := map[string]any{"Id": "abc", "Name": "/x", "Config": map[string]any{"Env": env, "Labels": labels}}
	b, _ := json.Marshal([]any{c})
	return string(b)
}

func (f *opsFixture) leaseContainer() {
	f.fake.answer("docker inspect --type container "+doLease, inspectJSON(
		map[string]string{"qits.system.runner": doTarget, "qits.system.runner.lease": "l1"},
		"QITS_TOKEN="+doToken, "DB_PASSWORD="+doPassword, "GH_AUTH=short", "TZ=Europe/Berlin", "PATH=/usr/bin"))
}

func (f *opsFixture) volume(name string, labels map[string]string) {
	b, _ := json.Marshal([]any{map[string]any{"Name": name, "Mountpoint": "/var/lib/docker/volumes/" + name + "/_data", "Labels": labels}})
	f.fake.answer("docker volume inspect "+name, string(b))
}

func (f *opsFixture) adoptedLease() {
	f.fake.answer("docker ps -a -q --no-trunc --filter label=qits.system.runner=r1", doLegacyID+"\n")
	c := map[string]any{
		"Id":     doLegacyID,
		"Config": map[string]any{"Labels": map[string]string{"qits.system.runner": doTarget}},
		"Mounts": []any{
			map[string]any{"Type": "volume", "Name": doLegacy, "Destination": "/workspace"},
			map[string]any{"Type": "bind", "Source": "/var/run/docker.sock", "Destination": "/var/run/docker.sock"},
			map[string]any{"Type": "volume", "Name": doVolume, "Destination": "/caches"},
		},
	}
	b, _ := json.Marshal([]any{c})
	f.fake.answer("docker inspect --type container "+doLegacyID, string(b))
}

func (f *opsFixture) noOwnedContainers() { f.fake.answer("docker ps -a -q", "") }

func rowsOf(t *testing.T, body string) []map[string]any {
	t.Helper()
	var rows []map[string]any
	if err := json.Unmarshal([]byte(body), &rows); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return rows
}

func objectOf(t *testing.T, body string) map[string]any {
	t.Helper()
	var o map[string]any
	if err := json.Unmarshal([]byte(body), &o); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return o
}

func verbs(f *fakeDocker) []string {
	var out []string
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		out = append(out, c[1])
	}
	return out
}

// --- the listings ------------------------------------------------------------------------------

func TestTheContainerListingSelectsByTheOwnerLabelAndAnswersOneJsonArray(t *testing.T) {
	f := newOpsFixture()
	f.fake.answer("docker ps -a --filter label=qits.system.runner=r1",
		`{"Names":"`+doLease+`","State":"running"}`+"\n"+`{"Names":"b"}`+"\n")
	f.fake.answer("docker ps -a --filter label=qits.system.runner.mirror", "")
	r := f.ask(protocol.DockerListContainers, nil)
	equalSlices(t, []string{
		"docker ps -a --filter label=qits.system.runner=r1 --format " + ContainerFormat,
		"docker ps -a --filter label=qits.system.runner.mirror --format " + ContainerFormat,
	}, f.fake.lines())
	equal(t, false, strings.Contains(ContainerFormat, ".Size"), "no Size (qits-4366)")
	equal(t, protocol.StatusOK, r.Status)
	equal(t, requestID, r.RequestID)
	rows := rowsOf(t, r.Body)
	equal(t, 2, len(rows))
	equal(t, doLease, rows[0]["Names"].(string))
	equal(t, "label", rows[0]["ownedBy"].(string))
	equal(t, false, r.Truncated)
	equal(t, `{"Names":"`+doLease+`","State":"running","ownedBy":"label"}`, strings.Split(r.Body, ",{")[0][1:],
		"docker's row as it spelled it, ownedBy last")
}

func TestTheFirstContainerListingGetsTheListingDeadlineNotTheDockerOne(t *testing.T) {
	f := newOpsFixture()
	f.fake.answer("docker ps -a --filter label=qits.system.runner=r1", "")
	f.fake.answer("docker ps -a --filter label=qits.system.runner.mirror", "")
	equal(t, protocol.StatusOK, f.ask(protocol.DockerListContainers, nil).Status)
	equalSlices(t, []time.Duration{12 * time.Second, 12 * time.Second}, f.fake.deadlines, "no time passed: the whole budget")
}

func TestTheMirrorListingGetsOnlyWhatTheFirstLeft(t *testing.T) {
	f := newOpsFixture()
	f.fake.answer("docker ps -a --filter label=qits.system.runner=r1", "")
	f.fake.answer("docker ps -a --filter label=qits.system.runner.mirror", "")
	f.elapses = 5 * time.Second
	equal(t, protocol.StatusOK, f.ask(protocol.DockerListContainers, nil).Status)
	equalSlices(t, []time.Duration{12 * time.Second, 7 * time.Second}, f.fake.deadlines)
}

func TestAContainerListingThatTimesOutFailsAndTheMirrorListingIsNeverAsked(t *testing.T) {
	f := newOpsFixture()
	f.fake.timeout("docker ps -a --filter label=qits.system.runner=r1")
	r := f.ask(protocol.DockerListContainers, nil)
	equal(t, protocol.StatusFailed, r.Status)
	if !strings.Contains(r.Body, "within 12s") {
		t.Fatal(r.Body)
	}
	equal(t, 1, len(f.fake.lines()), "the mirror listing was never run")
}

func TestNoBudgetLeftAfterTheFirstListingFailsWithoutRunningTheMirrorListing(t *testing.T) {
	f := newOpsFixture()
	f.fake.answer("docker ps -a --filter label=qits.system.runner=r1", "")
	f.fake.answer("docker ps -a --filter label=qits.system.runner.mirror", "")
	f.elapses = 12 * time.Second
	r := f.ask(protocol.DockerListContainers, nil)
	equal(t, protocol.StatusFailed, r.Status)
	if !strings.Contains(r.Body, "did not answer within 12s") {
		t.Fatal(r.Body)
	}
	equal(t, 1, len(f.fake.lines()))
}

func TestTheVolumeListingSelectsByTheOwnerLabelAndAFailedListingIsFailedNeverEmpty(t *testing.T) {
	f := newOpsFixture()
	f.noOwnedContainers()
	f.fake.answer("docker volume ls", `{"Name":"`+doVolume+`"}`+"\n")
	r := f.ask(protocol.DockerListVolumes, nil)
	equal(t, "docker volume ls --filter label=qits.system.runner=r1 --format {{json .}}", f.fake.lines()[0])
	rows := rowsOf(t, r.Body)
	equal(t, doVolume, rows[0]["Name"].(string))
	equal(t, "label", rows[0]["ownedBy"].(string))
	equal(t, 3, len(f.fake.lines()), "the labelled listing, the mirror's and the owned containers")

	f.fake.clear()
	f.fake.answerWith("docker volume ls", 1, "", "Cannot connect to the Docker daemon")
	failedResult := f.ask(protocol.DockerListVolumes, nil)
	equal(t, protocol.StatusFailed, failedResult.Status)
	equal(t, "Cannot connect to the Docker daemon", failedResult.Body)
}

// --- ownership ---------------------------------------------------------------------------------

func TestANameOutsideTheRunnersPrefixIsNotFoundWithoutAskingDocker(t *testing.T) {
	f := newOpsFixture()
	for _, op := range []protocol.DockerOp{protocol.DockerInspectContainer, protocol.DockerLogs, protocol.DockerStop, protocol.DockerRemove} {
		for _, name := range []string{"postgres", "qits-buildkitd", "qits-system-runner", ""} {
			equal(t, protocol.StatusNotFound, f.ask(op, ptr(name)).Status, string(op), name)
		}
		equal(t, protocol.StatusNotFound, f.ask(op, nil).Status, string(op))
	}
	equal(t, protocol.StatusNotFound, f.ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: protocol.DockerExec,
		Name: ptr("postgres"), Argv: []string{"id"}}).Status)
	for _, name := range []string{"", "--all", "a b"} {
		equal(t, protocol.StatusNotFound, f.ask(protocol.DockerInspectVolume, ptr(name)).Status, name)
	}
	equal(t, protocol.StatusNotFound, f.ask(protocol.DockerInspectVolume, nil).Status)
	equal(t, 0, len(f.fake.lines()), "docker never heard of them")
}

func TestAVolumeOutsideThePrefixThatNoOwnedContainerMountsIsNotFoundAndNeverInspected(t *testing.T) {
	f := newOpsFixture()
	f.adoptedLease()
	f.volume("postgres-data", map[string]string{})
	for _, name := range []string{"postgres-data", "qits-buildkitd", "qits-system-runner"} {
		equal(t, protocol.StatusNotFound, f.ask(protocol.DockerInspectVolume, ptr(name)).Status, name)
	}
	for _, l := range f.fake.lines() {
		if strings.Contains(l, "volume") {
			t.Fatalf("only the owned containers were read: %v", f.fake.lines())
		}
	}
}

func TestAPrefixedContainerOrVolumeOfAnotherTargetIsNotFoundAndNothingIsDoneToIt(t *testing.T) {
	f := newOpsFixture()
	f.fake.answer("docker inspect --type container "+doLease, inspectJSON(map[string]string{"qits.system.runner": "other-target"}, "QITS_TOKEN="+doToken))
	f.volume(doVolume, map[string]string{"qits.system.runner": "other-target"})
	for _, op := range []protocol.DockerOp{protocol.DockerInspectContainer, protocol.DockerLogs, protocol.DockerStop, protocol.DockerRemove} {
		r := f.ask(op, ptr(doLease))
		equal(t, protocol.StatusNotFound, r.Status, string(op))
		equal(t, false, strings.Contains(r.Body, doToken))
	}
	f.noOwnedContainers()
	equal(t, protocol.StatusNotFound, f.ask(protocol.DockerInspectVolume, ptr(doVolume)).Status)
	for _, v := range verbs(f.fake) {
		if v == "stop" || v == "rm" {
			t.Fatal(f.fake.lines())
		}
	}
}

func TestAContainerDockerDoesNotKnowIsNotFoundAndADockerThatDidNotAnswerIsFailed(t *testing.T) {
	f := newOpsFixture()
	equal(t, protocol.StatusNotFound, f.ask(protocol.DockerInspectContainer, ptr(doLease)).Status)
	f.fake.timeout("docker inspect")
	r := f.ask(protocol.DockerInspectContainer, ptr(doLease))
	equal(t, protocol.StatusFailed, r.Status)
	equal(t, "docker inspect --type did not answer within 10s", r.Body)
}

func TestTheRunnersOwnContainerMayBeReadButIsRefusedForExecStopAndRemove(t *testing.T) {
	f := newOpsFixture()
	f.fake.answer("docker inspect --type container "+doSelf, inspectJSON(map[string]string{"qits.system.runner.process": doTarget}, "QITS_SYSTEM_RUNNER_ID=r1"))
	f.fake.answer("docker logs", "runner says hello\n")
	equal(t, protocol.StatusOK, f.ask(protocol.DockerInspectContainer, ptr(doSelf)).Status)
	equal(t, "runner says hello\n", f.ask(protocol.DockerLogs, ptr(doSelf)).Body)
	for _, op := range []protocol.DockerOp{protocol.DockerStop, protocol.DockerRemove} {
		equal(t, protocol.StatusRefused, f.ask(op, ptr(doSelf)).Status, string(op))
	}
	equal(t, protocol.StatusRefused, f.ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: protocol.DockerExec,
		Name: ptr(doSelf), Argv: []string{"sh"}}).Status)
	for _, v := range verbs(f.fake) {
		if v == "stop" || v == "rm" || v == "exec" {
			t.Fatal(f.fake.lines())
		}
	}
}

// --- the node mirror (qits-3677) ---------------------------------------------------------------

func TestTheContainerListingAddsTheNodeMirrorByItsStampLabelAndDerivedNameAndNoOtherRunnersMirror(t *testing.T) {
	f := newOpsFixture()
	f.fake.answer("docker ps -a --filter label=qits.system.runner=r1", `{"Names":"`+doLease+`","State":"running"}`+"\n")
	f.fake.answer("docker ps -a --filter label=qits.system.runner.mirror",
		`{"Names":"`+doOtherMirror+`","State":"running"}`+"\n"+`{"Names":"`+doMirror+`","State":"running","Status":"Up 3 hours (healthy)"}`+"\n")
	r := f.ask(protocol.DockerListContainers, nil)
	equal(t, protocol.StatusOK, r.Status, r.Body)
	rows := rowsOf(t, r.Body)
	equal(t, 2, len(rows), r.Body)
	equal(t, doLease, rows[0]["Names"].(string))
	equal(t, "label", rows[0]["ownedBy"].(string))
	equal(t, doMirror, rows[1]["Names"].(string))
	equal(t, "mirror", rows[1]["ownedBy"].(string))
	equal(t, "Up 3 hours (healthy)", rows[1]["Status"].(string))

	f.fake.clear()
	f.fake.answer("docker ps -a --filter label=qits.system.runner=r1", "")
	f.fake.answerWith("docker ps -a --filter label=qits.system.runner.mirror", 1, "", "daemon gone")
	equal(t, protocol.StatusFailed, f.ask(protocol.DockerListContainers, nil).Status, "never a listing without the mirror")
}

func TestTheVolumeListingAddsTheNodeMirrorsVolumesByItsStampLabelAndDerivedNames(t *testing.T) {
	f := newOpsFixture()
	f.noOwnedContainers()
	f.fake.answer("docker volume ls --filter label=qits.system.runner=r1", `{"Name":"`+doVolume+`"}`+"\n")
	f.fake.answer("docker volume ls --filter label=qits.system.runner.mirror",
		`{"Name":"`+doMirrorState+`","Labels":"qits.system.runner.mirror=state"}`+"\n"+
			`{"Name":"`+doOtherState+`"}`+"\n"+`{"Name":"`+doMirrorImgs+`"}`+"\n")
	rows := rowsOf(t, f.ask(protocol.DockerListVolumes, nil).Body)
	equal(t, 3, len(rows))
	equal(t, doVolume, rows[0]["Name"].(string))
	equal(t, "label", rows[0]["ownedBy"].(string))
	equal(t, doMirrorState, rows[1]["Name"].(string))
	equal(t, "mirror", rows[1]["ownedBy"].(string))
	equal(t, doMirrorImgs, rows[2]["Name"].(string))
	equal(t, "mirror", rows[2]["ownedBy"].(string))
}

func TestTheNodeMirrorsVolumeIsInspectableUnderItsStampLabelAndOnlyUnderIt(t *testing.T) {
	f := newOpsFixture()
	f.noOwnedContainers()
	f.volume(doMirrorState, map[string]string{"qits.system.runner.mirror": "state"})
	r := f.ask(protocol.DockerInspectVolume, ptr(doMirrorState))
	equal(t, protocol.StatusOK, r.Status, r.Body)
	equal(t, doMirrorState, objectOf(t, r.Body)["Name"].(string))
	f.volume(doMirrorImgs, map[string]string{})
	equal(t, protocol.StatusNotFound, f.ask(protocol.DockerInspectVolume, ptr(doMirrorImgs)).Status,
		"a volume under the mirror's name without its label is somebody else's")
}

func TestTheNodeMirrorMayBeInspectedAndReadButIsRefusedForExecStopAndRemove(t *testing.T) {
	f := newOpsFixture()
	f.fake.answer("docker inspect --type container "+doMirror, inspectJSON(map[string]string{"qits.system.runner.mirror": "f00d"},
		"QITS_MIRROR_NODE_CLIENT_SECRET="+doToken))
	f.fake.answer("docker logs", "mirror up with "+doToken+"\n")
	equal(t, protocol.StatusOK, f.ask(protocol.DockerInspectContainer, ptr(doMirror)).Status)
	equal(t, "mirror up with ***\n", f.ask(protocol.DockerLogs, ptr(doMirror)).Body)
	for _, op := range []protocol.DockerOp{protocol.DockerStop, protocol.DockerRemove} {
		r := f.ask(op, ptr(doMirror))
		equal(t, protocol.StatusRefused, r.Status, string(op))
		if !strings.Contains(r.Body, "reset-mirror") {
			t.Fatal(r.Body)
		}
	}
	equal(t, protocol.StatusRefused, f.ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: protocol.DockerExec,
		Name: ptr(doMirror), Argv: []string{"df"}}).Status)
	for _, v := range verbs(f.fake) {
		if v == "stop" || v == "rm" || v == "exec" {
			t.Fatal(f.fake.lines())
		}
	}
}

func TestAContainerUnderTheMirrorsNameWithoutItsStampLabelIsNotFound(t *testing.T) {
	f := newOpsFixture()
	f.fake.answer("docker inspect --type container "+doMirror, inspectJSON(map[string]string{}))
	equal(t, protocol.StatusNotFound, f.ask(protocol.DockerInspectContainer, ptr(doMirror)).Status)
	f.fake.answer("docker inspect --type container "+doOtherMirror, inspectJSON(map[string]string{"qits.system.runner.mirror": "f00d"}))
	equal(t, protocol.StatusNotFound, f.ask(protocol.DockerInspectContainer, ptr(doOtherMirror)).Status,
		"another runner's mirror is not this target's")
}

// --- the node's disk use -----------------------------------------------------------------------

func TestTheDiskUsageIsDockerSystemDfUnderItsOwnDeadlineAnsweredAsTypes(t *testing.T) {
	f := newOpsFixture()
	f.fake.answer("docker system df",
		`{"Type":"Images","TotalCount":"12","Active":"3","Size":"8.1GB","Reclaimable":"5GB (61%)"}`+"\n"+
			`{"Type":"Local Volumes","TotalCount":"9","Active":"4","Size":"40GB","Reclaimable":"1GB (2%)"}`+"\n")
	r := f.ask(protocol.DockerDiskUsage, nil)
	equal(t, protocol.StatusOK, r.Status, r.Body)
	equalSlices(t, []string{"docker system df --format {{json .}}"}, f.fake.lines())
	equal(t, DiskUsageDeadline, f.fake.deadlines[0])
	types := objectOf(t, r.Body)["types"].([]any)
	equal(t, 2, len(types))
	equal(t, "Local Volumes", types[1].(map[string]any)["Type"].(string))
	equal(t, "40GB", types[1].(map[string]any)["Size"].(string))

	f.fake.clear()
	f.ops.SetDiskUsageBackoff(0)
	f.fake.timeout("docker system df")
	late := f.ask(protocol.DockerDiskUsage, nil)
	equal(t, protocol.StatusFailed, late.Status)
	if !strings.Contains(late.Body, "120s") {
		t.Fatal(late.Body)
	}
}

func TestAfterADiskUsageTimeoutItAnswersAtOnceWithoutDockerUntilTheBackoffHasPassed(t *testing.T) {
	f := newOpsFixture()
	f.ops.SetDiskUsageBackoff(time.Hour)
	f.fake.timeout("docker system df")
	equal(t, protocol.StatusFailed, f.ask(protocol.DockerDiskUsage, nil).Status)
	equal(t, 1, len(f.fake.lines()))

	f.now = f.now.Add(59 * time.Minute)
	backing := f.ask(protocol.DockerDiskUsage, nil)
	equal(t, protocol.StatusFailed, backing.Status)
	equal(t, 1, len(f.fake.lines()), "docker is not asked within the backoff")
	if !strings.Contains(backing.Body, "backing off since 2026-12-22T00:37:41Z") {
		t.Fatal(backing.Body)
	}

	f.now = f.now.Add(2 * time.Minute)
	f.fake.answer("docker system df", `{"Type":"Images","Size":"8.1GB"}`+"\n")
	equal(t, protocol.StatusOK, f.ask(protocol.DockerDiskUsage, nil).Status)
	equal(t, 2, len(f.fake.lines()), "asked again once the backoff has passed")
	equal(t, protocol.StatusOK, f.ask(protocol.DockerDiskUsage, nil).Status, "an answer ends the backoff")
	equal(t, 3, len(f.fake.lines()))
}

func TestADiskUsageBackoffIsTheSettingsAndItsDefaultIsAnHour(t *testing.T) {
	f := newOpsFixture()
	equal(t, time.Hour, f.ops.diskUsageBackoff)
}

func TestAZeroDiskUsageBackoffAsksDockerEveryTime(t *testing.T) {
	f := newOpsFixture()
	f.ops.SetDiskUsageBackoff(0)
	f.fake.timeout("docker system df")
	f.ask(protocol.DockerDiskUsage, nil)
	f.ask(protocol.DockerDiskUsage, nil)
	equal(t, 2, len(f.fake.lines()))
}

func (f *opsFixture) ownedVolumesForSizes() {
	f.noOwnedContainers()
	f.fake.answer("docker volume ls --filter label=qits.system.runner=r1", `{"Name":"`+doVolume+`"}`+"\n")
	f.fake.answer("docker volume ls --filter label=qits.system.runner.mirror",
		`{"Name":"`+doMirrorState+`"}`+"\n"+`{"Name":"`+doOtherState+`"}`+"\n")
}

func TestTheVolumeSizesAreDockerSystemDfVerboseUnderItsOwnDeadlineAndOnlyThisTargetsVolumes(t *testing.T) {
	f := newOpsFixture()
	f.ownedVolumesForSizes()
	f.fake.answer("docker system df -v", doVolume+"|1|1.5GB\n"+doMirrorState+"|1|12.3MB\n"+doOtherState+"|1|9GB\nsomebody-elses-volume|0|40GB\n")
	r := f.ask(protocol.DockerVolumeSizes, nil)
	equal(t, protocol.StatusOK, r.Status, r.Body)
	ls := f.fake.lines()
	equal(t, `docker system df -v --format {{range .Volumes}}{{.Name}}|{{.Links}}|{{.Size}}\n{{end}}`, ls[len(ls)-1])
	equal(t, 120*time.Second, f.fake.deadlines[len(f.fake.deadlines)-1])
	rows := objectOf(t, r.Body)["volumes"].([]any)
	equal(t, 2, len(rows))
	labelled := rows[0].(map[string]any)
	equal(t, doVolume, labelled["name"].(string))
	equal(t, "label", labelled["ownedBy"].(string))
	equal(t, 1.5e9, labelled["sizeBytes"].(float64))
	equal(t, 1.0, labelled["links"].(float64))
	mirror := rows[1].(map[string]any)
	equal(t, doMirrorState, mirror["name"].(string))
	equal(t, "mirror", mirror["ownedBy"].(string))
	equal(t, true, mirror["sizeBytes"].(float64) > 12_000_000)
	equal(t, false, strings.Contains(r.Body, "somebody-elses-volume"))
	equal(t, false, strings.Contains(r.Body, doOtherState))
	equal(t, false, r.Truncated)
}

func TestASizeOrCountDockerDidNotMeasureIsNullNeverZero(t *testing.T) {
	f := newOpsFixture()
	f.ownedVolumesForSizes()
	f.fake.answer("docker system df -v", doVolume+"|N/A|N/A\n")
	r := f.ask(protocol.DockerVolumeSizes, nil)
	rows := objectOf(t, r.Body)["volumes"].([]any)
	equal(t, 2, len(rows))
	first := rows[0].(map[string]any)
	if v, present := first["sizeBytes"]; !present || v != nil || first["links"] != nil {
		t.Fatal(r.Body)
	}
	second := rows[1].(map[string]any)
	equal(t, doMirrorState, second["name"].(string))
	equal(t, true, second["sizeBytes"] == nil, "owned but unnamed by df -v: listed, unmeasured")
}

func TestAVolumeSizesReadThatFailedTimedOutOrWasCutIsFailedNeverAShortList(t *testing.T) {
	f := newOpsFixture()
	f.ownedVolumesForSizes()
	f.fake.answerWith("docker system df -v", 1, "", "Cannot connect to the Docker daemon")
	r := f.ask(protocol.DockerVolumeSizes, nil)
	equal(t, protocol.StatusFailed, r.Status)
	if !strings.Contains(r.Body, "Cannot connect to the Docker daemon") {
		t.Fatal(r.Body)
	}
	f.fake.timeout("docker system df -v")
	late := f.ask(protocol.DockerVolumeSizes, nil)
	equal(t, protocol.StatusFailed, late.Status)
	if !strings.Contains(late.Body, "120s") {
		t.Fatal(late.Body)
	}
	f.fake.set("docker system df -v", docker.Separated{Stdout: doVolume + "|1|1GB\n", StdoutTruncated: true})
	cut := f.ask(protocol.DockerVolumeSizes, nil)
	equal(t, protocol.StatusFailed, cut.Status)
	if !strings.Contains(cut.Body, "not read short") {
		t.Fatal(cut.Body)
	}
	f.fake.clear()
	f.fake.answerWith("docker volume ls", 1, "", "Cannot connect to the Docker daemon")
	equal(t, protocol.StatusFailed, f.ask(protocol.DockerVolumeSizes, nil).Status)
	for _, l := range f.fake.lines() {
		if strings.Contains(l, " df") {
			t.Fatal("no slow walk when the owned volumes cannot be listed")
		}
	}
}

func TestThePlainVolumeListingNeverAsksForSizes(t *testing.T) {
	f := newOpsFixture()
	f.ownedVolumesForSizes()
	f.ask(protocol.DockerListVolumes, nil)
	for _, l := range f.fake.lines() {
		if strings.Contains(l, " df") {
			t.Fatal(f.fake.lines())
		}
	}
}

// --- one container -----------------------------------------------------------------------------

func TestAnInspectAnswersTheContainersObjectAsDockerSaidIt(t *testing.T) {
	f := newOpsFixture()
	f.leaseContainer()
	r := f.ask(protocol.DockerInspectContainer, ptr(doLease))
	equal(t, protocol.StatusOK, r.Status)
	equalSlices(t, []string{"docker inspect --type container " + doLease}, f.fake.lines())
	equal(t, "abc", objectOf(t, r.Body)["Id"].(string))
	equal(t, true, strings.Contains(r.Body, doToken), "the inspect is answered whole: qits-system redacts it")
}

func TestLogsDefaultToTwoHundredLinesCapAtFiveThousandAndCarrySince(t *testing.T) {
	f := newOpsFixture()
	f.leaseContainer()
	f.fake.answer("docker logs", "out\n")
	f.ask(protocol.DockerLogs, ptr(doLease))
	f.ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: protocol.DockerLogs, Name: ptr(doLease), Tail: ptr(100_000), Since: ptr("10m")})
	f.ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: protocol.DockerLogs, Name: ptr(doLease), Tail: ptr(42), Since: ptr("2026-10-26T10:00:00Z")})
	equalSlices(t, []string{
		"docker logs --tail 200 " + doLease,
		"docker logs --tail 5000 --since 10m " + doLease,
		"docker logs --tail 42 --since 2026-10-26T10:00:00Z " + doLease,
	}, f.fake.starting("docker logs"))
}

func TestASinceThatIsNotATimeIsRefusedBeforeDockerIsAsked(t *testing.T) {
	f := newOpsFixture()
	f.leaseContainer()
	r := f.ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: protocol.DockerLogs, Name: ptr(doLease), Since: ptr("--follow")})
	equal(t, protocol.StatusRefused, r.Status)
	equal(t, 0, len(f.fake.lines()))
}

func TestLogsCombineBothStreamsAndRedactTheContainersOwnSecrets(t *testing.T) {
	f := newOpsFixture()
	f.leaseContainer()
	f.fake.answerWith("docker logs", 0, "starting with token "+doToken+" in TZ Europe/Berlin\n", "auth failed for password "+doPassword+" (short)\n")
	r := f.ask(protocol.DockerLogs, ptr(doLease))
	equal(t, protocol.StatusOK, r.Status)
	equal(t, "starting with token *** in TZ Europe/Berlin\nauth failed for password *** (short)\n", r.Body,
		"a secret-named value is gone; a short one and a plain one stay")
	equal(t, false, r.Truncated)
}

func TestLogsPastTheCapAreCutAndSaySo(t *testing.T) {
	f := newOpsFixture()
	f.leaseContainer()
	f.fake.answer("docker logs", strings.Repeat("x", OutputCap+10))
	r := f.ask(protocol.DockerLogs, ptr(doLease))
	equal(t, OutputCap, len(r.Body))
	equal(t, true, r.Truncated)
	f.fake.answerWith("docker logs", 0, "head", strings.Repeat("e", docker.StderrTailChars))
	equal(t, true, f.ask(protocol.DockerLogs, ptr(doLease)).Truncated, "the stderr tail is full: some went before")
	f.fake.set("docker logs", docker.Separated{Stdout: "head", StdoutTruncated: true})
	equal(t, true, f.ask(protocol.DockerLogs, ptr(doLease)).Truncated, "docker's own stdout cap")
}

// --- a page of the log (qits-3372) ---------------------------------------------------------------

func TestALogPageIsTheTimestampedLogSinceTheGivenTimeFromTheStartWhenNoneIsGiven(t *testing.T) {
	f := newOpsFixture()
	f.leaseContainer()
	f.fake.answer("docker logs", "2026-12-07T16:00:00.000000001Z one\n")
	f.ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: protocol.DockerLogPage, Name: ptr(doLease)})
	f.ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: protocol.DockerLogPage, Name: ptr(doLease), Tail: ptr(42),
		Since: ptr("2026-12-07T16:00:00.000000001Z")})
	equalSlices(t, []string{
		"docker logs --timestamps --since 0 " + doLease,
		"docker logs --timestamps --since 2026-12-07T16:00:00.000000001Z " + doLease,
	}, f.fake.starting("docker logs"), "no tail: a page reads on from its since")
}

func TestALogPageIsStdoutAloneRedactedAndWholeWhenItFits(t *testing.T) {
	f := newOpsFixture()
	f.leaseContainer()
	f.fake.answerWith("docker logs", 0, "2026-12-07T16:00:00.1Z token "+doToken+"\n2026-12-07T16:00:00.2Z done\n", "2026-12-07T16:00:00.15Z from stderr\n")
	r := f.ask(protocol.DockerLogPage, ptr(doLease))
	equal(t, protocol.StatusOK, r.Status)
	equal(t, "2026-12-07T16:00:00.1Z token ***\n2026-12-07T16:00:00.2Z done\n", r.Body)
	equal(t, false, r.Truncated)
}

func TestALogPagePastTheCapEndsOnAWholeLineAndSaysMoreFollows(t *testing.T) {
	f := newOpsFixture()
	f.leaseContainer()
	line := "2026-12-07T16:00:00.000000001Z " + strings.Repeat("x", 1000) + "\n"
	f.fake.answer("docker logs", strings.Repeat(line, OutputCap/len(line)+5))
	r := f.ask(protocol.DockerLogPage, ptr(doLease))
	equal(t, true, r.Truncated)
	equal(t, true, strings.HasSuffix(r.Body, "\n"))
	equal(t, 0, len(r.Body)%len(line))
	equal(t, true, len(r.Body) <= OutputCap)
	f.fake.set("docker logs", docker.Separated{Stdout: line + "2026-12-07T16:00:01Z half", StdoutTruncated: true})
	cut := f.ask(protocol.DockerLogPage, ptr(doLease))
	equal(t, line, cut.Body, "docker's own cap cut a line: it waits for the next page")
	equal(t, true, cut.Truncated)
}

func TestWholeLinesEndsAtTheLastNewlineAndKeepsALineLongerThanThePageWhole(t *testing.T) {
	equal(t, "abc", WholeLines("abc"))
	equal(t, "a\n", WholeLines("a\nbc"))
	equal(t, "a\nb\n", WholeLines("a\nb\n"))
}

func TestALogPageWithASinceThatIsNotATimeIsRefusedAndOneOfAnotherTargetIsNotFound(t *testing.T) {
	f := newOpsFixture()
	f.leaseContainer()
	equal(t, protocol.StatusRefused, f.ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: protocol.DockerLogPage,
		Name: ptr(doLease), Since: ptr("--follow")}).Status)
	equal(t, 0, len(f.fake.lines()))
	equal(t, protocol.StatusNotFound, f.ask(protocol.DockerLogPage, ptr("postgres")).Status)
	equal(t, 0, len(f.fake.lines()), "never asked docker")
}

func TestTheCapNeverSplitsACharacter(t *testing.T) {
	text, cut := Cap("aé€", 4)
	equal(t, "aé", text)
	equal(t, true, cut)
	text, cut = Cap("aé€", 6)
	equal(t, "aé€", text)
	equal(t, false, cut)
}

func TestAnExecRunsTheArgvWithoutTtyOrStdinUnderItsTimeoutAndAnswersBothStreamsRedacted(t *testing.T) {
	f := newOpsFixture()
	f.leaseContainer()
	f.fake.answerWith("docker exec", 3, "env says "+doToken+"\n", "and "+doPassword+" too\n")
	r := f.ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: protocol.DockerExec, Name: ptr(doLease),
		Argv: []string{"sh", "-c", "env; exit 3"}, TimeoutSeconds: ptr(60)})
	f.fake.mu.Lock()
	last := f.fake.calls[len(f.fake.calls)-1]
	f.fake.mu.Unlock()
	equalSlices(t, []string{"docker", "exec", doLease, "sh", "-c", "env; exit 3"}, last, "no -i, no -t")
	equal(t, 60*time.Second, f.fake.deadlines[len(f.fake.deadlines)-1])
	equal(t, protocol.StatusOK, r.Status, "the command ran; its exit code is its own")
	equal(t, 3, *r.ExitCode)
	equal(t, "env says ***\n", r.Body)
	equal(t, "and *** too\n", *r.Stderr)
	equal(t, false, r.Truncated)
}

func TestAnExecTimeoutDefaultsToThirtySecondsAndNeverExceedsTwoMinutes(t *testing.T) {
	f := newOpsFixture()
	f.leaseContainer()
	f.fake.answer("docker exec", "")
	f.ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: protocol.DockerExec, Name: ptr(doLease), Argv: []string{"id"}})
	equal(t, 30*time.Second, f.fake.deadlines[len(f.fake.deadlines)-1])
	f.ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: protocol.DockerExec, Name: ptr(doLease), Argv: []string{"id"}, TimeoutSeconds: ptr(3600)})
	equal(t, 120*time.Second, f.fake.deadlines[len(f.fake.deadlines)-1])
}

func TestAnExecWithoutACommandIsRefusedAndOneThatTimedOutIsFailed(t *testing.T) {
	f := newOpsFixture()
	f.leaseContainer()
	equal(t, protocol.StatusRefused, f.ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: protocol.DockerExec, Name: ptr(doLease), Argv: []string{}}).Status)
	equal(t, protocol.StatusRefused, f.ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: protocol.DockerExec, Name: ptr(doLease)}).Status)
	f.fake.set("docker exec", docker.Separated{ExitCode: -1, Stdout: "partial", TimedOut: true})
	r := f.ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: protocol.DockerExec, Name: ptr(doLease), Argv: []string{"sleep", "9"}, TimeoutSeconds: ptr(5)})
	equal(t, protocol.StatusFailed, r.Status)
	equal(t, "the exec did not finish within 5s", r.Body)
	equal(t, true, r.ExitCode == nil)
}

func TestStopGivesTenSecondsAndRemoveForcesBothAfterTheOwnershipCheck(t *testing.T) {
	f := newOpsFixture()
	f.leaseContainer()
	f.fake.answer("docker stop", doLease+"\n")
	f.fake.answer("docker rm", doLease+"\n")
	stopped := f.ask(protocol.DockerStop, ptr(doLease))
	ls := f.fake.lines()
	equal(t, "docker stop -t 10 "+doLease, ls[len(ls)-1])
	equal(t, 20*time.Second, f.fake.deadlines[len(f.fake.deadlines)-1], "docker's deadline plus the grace")
	equal(t, protocol.DockerResult{RequestID: requestID, Status: protocol.StatusOK, Body: doLease}, stopped)
	removed := f.ask(protocol.DockerRemove, ptr(doLease))
	ls = f.fake.lines()
	equal(t, "docker rm -f "+doLease, ls[len(ls)-1])
	equal(t, protocol.StatusOK, removed.Status)
	equalSlices(t, []string{"inspect", "stop", "inspect", "rm"}, verbs(f.fake))
}

// --- one volume --------------------------------------------------------------------------------

func TestAVolumeInspectIsDockersVolumeInspectAloneWithoutAnyDf(t *testing.T) {
	f := newOpsFixture()
	f.volume(doVolume, map[string]string{"qits.system.runner": doTarget})
	r := f.ask(protocol.DockerInspectVolume, ptr(doVolume))
	equal(t, protocol.StatusOK, r.Status)
	v := objectOf(t, r.Body)
	equal(t, doVolume, v["Name"].(string))
	_, sized := v["Size"]
	equal(t, false, sized)
	equalSlices(t, []string{"docker volume inspect " + doVolume}, f.fake.lines())
}

func TestAnUnlabelledVolumeAnOwnedContainerMountsIsListedAndInspectable(t *testing.T) {
	f := newOpsFixture()
	f.adoptedLease()
	f.fake.answer("docker volume ls --filter", `{"Name":"`+doVolume+`","Driver":"local","Scope":"local"}`+"\n")
	f.fake.answer("docker volume ls --format",
		`{"Name":"postgres-data","Driver":"local","Scope":"local"}`+"\n"+
			`{"Name":"`+doLegacy+`","Driver":"local","Scope":"local"}`+"\n"+
			`{"Name":"`+doVolume+`","Driver":"local","Scope":"local"}`+"\n")
	listed := f.ask(protocol.DockerListVolumes, nil)
	equal(t, protocol.StatusOK, listed.Status)
	rows := rowsOf(t, listed.Body)
	equal(t, 2, len(rows), "each volume once, no foreign one")
	equal(t, doVolume, rows[0]["Name"].(string))
	equal(t, "label", rows[0]["ownedBy"].(string))
	equal(t, doLegacy, rows[1]["Name"].(string))
	equal(t, "mount", rows[1]["ownedBy"].(string))
	equal(t, "local", rows[1]["Driver"].(string))
	equalSlices(t, []string{
		"docker volume ls --filter label=qits.system.runner=r1 --format {{json .}}",
		"docker volume ls --filter label=qits.system.runner.mirror --format {{json .}}",
		"docker ps -a -q --no-trunc --filter label=qits.system.runner=r1",
		"docker inspect --type container " + doLegacyID,
		"docker volume ls --format {{json .}}",
	}, f.fake.lines())

	f.fake.mu.Lock()
	f.fake.calls = nil
	f.fake.mu.Unlock()
	f.volume(doLegacy, map[string]string{})
	inspected := f.ask(protocol.DockerInspectVolume, ptr(doLegacy))
	equal(t, protocol.StatusOK, inspected.Status, inspected.Body)
	equal(t, doLegacy, objectOf(t, inspected.Body)["Name"].(string))
	ls := f.fake.lines()
	equal(t, "docker volume inspect "+doLegacy, ls[len(ls)-1])
}

func TestAPrefixedVolumeWithoutTheLabelIsAdmittedOnlyWhenAnOwnedContainerMountsIt(t *testing.T) {
	f := newOpsFixture()
	unmounted := "qits-system-runner-work-ws-7-r1"
	f.adoptedLease()
	f.volume(unmounted, map[string]string{})
	equal(t, protocol.StatusNotFound, f.ask(protocol.DockerInspectVolume, ptr(unmounted)).Status)
}

func TestTheOwnedContainersThatCannotBeReadFailTheVolumeOpsNeverWidenThem(t *testing.T) {
	f := newOpsFixture()
	f.fake.answerWith("docker ps -a -q", 1, "", "Cannot connect to the Docker daemon")
	f.fake.answer("docker volume ls", "")
	equal(t, protocol.StatusFailed, f.ask(protocol.DockerListVolumes, nil).Status)
	equal(t, protocol.StatusFailed, f.ask(protocol.DockerInspectVolume, ptr(doLegacy)).Status)
}

func TestAnUnreadableAnswerIsFailedNeverThrown(t *testing.T) {
	f := newOpsFixture()
	f.fake.answer("docker inspect", "not json")
	r := f.ask(protocol.DockerInspectContainer, ptr(doLease))
	equal(t, protocol.StatusFailed, r.Status)
	equal(t, requestID, r.RequestID)
}

func TestOnlySecretNamedValuesOfSixOrMoreCharactersAreRedactedLongestFirst(t *testing.T) {
	secrets := Secrets([]any{"API_KEY=abcdef", "apikey=abcdefgh", "PRIVATE_KEY=-----BEGIN", "MY_CREDENTIALS=credvalue",
		"SECRET=12345", "GIT_AUTHOR_NAME=someone", "QITS_GIT_AUTH_HOST=githost.example:8080", "BASIC_AUTH=basicvalue",
		"HOME=/home/someone", "NOEQUALS", 42})
	equalSlices(t, []string{"-----BEGIN", "basicvalue", "credvalue", "abcdefgh", "abcdef"}, secrets)
	equal(t, "x *** y", Redact("x abcdefgh y", secrets))
	equal(t, "/home/someone", Redact("/home/someone", secrets))
}

func TestSecretKeysAreReadBySegmentNeverBySubstring(t *testing.T) {
	for key, want := range map[string]bool{
		"QITS_TOKEN_SUBJECT": true, "DB_PASSWORD": true, "HTTP_AUTHORIZATION": true, "X_API_KEY": true,
		"SSH_PRIVATE_KEY": true, "qits.auth.header": true, "BASIC_AUTH": true, "QITS_GIT_AUTH_HOST": false,
		"GIT_AUTHOR_NAME": false, "TOKENIZER_PATH": false, "": false, "KEY": false,
	} {
		equal(t, want, IsSecretKey(key), key)
	}
}

func TestAnUnknownOpIsRefusedAndNeverReachesDocker(t *testing.T) {
	f := newOpsFixture()
	equal(t, protocol.StatusRefused, f.ask(protocol.DockerOp("PRUNE_EVERYTHING"), nil).Status)
	equal(t, 0, len(f.fake.lines()))
}

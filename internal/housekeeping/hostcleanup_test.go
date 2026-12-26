package housekeeping

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// The HostCleanup and HostCleanupPass port of HostCleanupTest: each cleanup's
// keep and remove decisions, OWN vs NODE, the dry run, the report shapes, the
// request's fail-safe readings, the pacing (qits-4367) and the scheduled subset.

const (
	hcTarget  = "r1"
	hcBuilder = "qits-system-runner-buildkitd-r1"
	hcOld     = "2026-08-18 04:46:43 +0200 CEST"
)

var (
	hcNow      = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	idInUse    = "sha256:" + strings.Repeat("1", 64)
	idProt     = "sha256:" + strings.Repeat("2", 64)
	idPinned   = "sha256:" + strings.Repeat("3", 64)
	idPrefixed = "sha256:" + strings.Repeat("4", 64)
	idYoung    = "sha256:" + strings.Repeat("5", 64)
	idDangling = "sha256:" + strings.Repeat("6", 64)
	idUnpinned = "sha256:" + strings.Repeat("7", 64)
	idBig      = "sha256:" + strings.Repeat("8", 64)
	idSmall    = "sha256:" + strings.Repeat("9", 64)
	idMoved    = "sha256:" + strings.Repeat("d", 64)
	cRunning   = strings.Repeat("e", 64)
	cStopped   = strings.Repeat("f", 64)
	anonOld    = strings.Repeat("a", 64)
	anonYoung  = strings.Repeat("b", 64)
	anonLabel  = "build-scratch"
	namedVol   = "postgres-data"
	mountedVol = strings.Repeat("c", 64)
	pins       = []string{"registry.qits.example/pinned:7"}
	pinPrefix  = []string{"qits/build-images/"}
)

type cleanupFixture struct {
	fake     *fakeDocker
	cleanup  *HostCleanup
	scope    Scope
	builder  string
	building bool
	pauses   []time.Duration
	cleaned  []string
	reclaims int64
	fails    string
}

func newCleanupFixture() *cleanupFixture {
	f := &cleanupFixture{fake: newFake(), scope: ScopeNode, builder: hcBuilder}
	c := NewHostCleanup(hcTarget, f.fake.docker())
	c.Scope = func() Scope { return f.scope }
	c.Protected = func(context.Context) []string { return []string{"registry.qits.example/qits/workspace:1"} }
	c.OwnBuilder = func(context.Context) (string, bool) { return f.builder, f.builder != "" }
	c.CleanBuilder = func(_ context.Context, dryRun bool, pins []string) (int64, string, string) {
		f.cleaned = append(f.cleaned, fmt.Sprintf("dryRun=%t pins=%v", dryRun, pins))
		return f.reclaims, "kept 3 layers", f.fails
	}
	c.Now = func() time.Time { return hcNow }
	c.BuildRunning = func() bool { return f.building }
	c.Sleep = func(_ context.Context, d time.Duration) error { f.pauses = append(f.pauses, d); return nil }
	f.cleanup = c
	return f
}

// node is one image of each kind, and the containers that name the in-use one.
func (f *cleanupFixture) node() {
	f.fake.answer("docker ps -a --no-trunc --format {{.Image}}", "registry.qits.example/app:in-use\n")
	f.fake.answer("docker image ls --all --no-trunc", strings.Join([]string{
		idInUse + "|registry.qits.example/app|in-use|" + hcOld + "|100MB",
		idProt + "|registry.qits.example/qits/workspace|1|" + hcOld + "|1GB",
		idPinned + "|registry.qits.example/pinned|7|" + hcOld + "|2MB",
		idPrefixed + "|registry.qits.example/qits/build-images/ci|9|" + hcOld + "|3MB",
		idYoung + "|fresh|1|2026-12-20 11:30:00 +0000 UTC|4MB",
		idDangling + "|<none>|<none>|" + hcOld + "|5MB",
		idUnpinned + "|old/thing|a|" + hcOld + "|6MB",
		idUnpinned + "|old/thing|b|" + hcOld + "|6MB",
	}, "\n"))
}

func (f *cleanupFixture) bigAndSmall() {
	f.fake.answer("docker image ls --all --no-trunc", strings.Join([]string{
		idBig + "|<none>|<none>|" + hcOld + "|13.4GB",
		idSmall + "|<none>|<none>|" + hcOld + "|5MB",
	}, "\n"))
}

func imageReasons(outcomes []ImageOutcome) map[string]string {
	out := map[string]string{}
	for _, o := range outcomes {
		out[o.ID] = o.Reason
	}
	return out
}

func volumeReasons(outcomes []VolumeOutcome) map[string]string {
	out := map[string]string{}
	for _, o := range outcomes {
		out[o.Name] = o.Reason
	}
	return out
}

var ctx = context.Background()

// --- images ------------------------------------------------------------------------------------

func TestOnANodeTargetTheImageCleanupKeepsByTheDriversRulesAndRemovesDanglingAndUnpinned(t *testing.T) {
	f := newCleanupFixture()
	f.node()
	r := f.cleanup.Images(ctx, false, 2*time.Hour, pins, pinPrefix)
	body := r.Images
	equal(t, ScopeNode, body.Scope)
	equal(t, hcTarget, body.TargetID)
	equal(t, false, body.DryRun)
	equal(t, 7, body.Examined)
	equalMaps(t, map[string]string{idInUse: "IN_USE", idProt: "PROTECTED", idPinned: "PINNED",
		idPrefixed: "PINNED", idYoung: "TOO_YOUNG"}, imageReasons(body.Kept), "kept")
	equalMaps(t, map[string]string{idDangling: "DANGLING", idUnpinned: "UNPINNED"}, imageReasons(body.Removed), "removed")
	equal(t, int64(11_000_000), body.BytesReclaimed)
	equalSlices(t, []string{"docker image rm " + idDangling, "docker image rm old/thing:a old/thing:b"},
		f.fake.starting("docker image rm"))
	for _, l := range f.fake.lines() {
		if strings.Contains(l, " -f") || strings.Contains(l, "--force") {
			t.Fatalf("a forced call: %s", l)
		}
	}
	equal(t, 0, len(body.Failed))
	equal(t, GCDeadline, f.fake.deadlines[0])
	if !strings.Contains(r.Encode(), `"failed":[]`) || !strings.Contains(r.Encode(), `"stopped":null`) {
		t.Fatalf("report shape: %s", r.Encode())
	}
}

func TestOnAnOwnTargetOnlyDanglingImagesGoAndAnUnpinnedOneIsKeptOutOfScope(t *testing.T) {
	f := newCleanupFixture()
	f.scope = ScopeOwn
	f.node()
	body := f.cleanup.Images(ctx, false, 2*time.Hour, nil, nil).Images
	equal(t, ScopeOwn, body.Scope)
	equalMaps(t, map[string]string{idDangling: "DANGLING"}, imageReasons(body.Removed))
	equal(t, "OUT_OF_SCOPE", imageReasons(body.Kept)[idUnpinned])
	equal(t, "OUT_OF_SCOPE", imageReasons(body.Kept)[idPinned])
	equalSlices(t, []string{"docker image rm " + idDangling}, f.fake.starting("docker image rm"))
}

func TestAnImageDryRunDecidesAndReportsButRemovesNothing(t *testing.T) {
	f := newCleanupFixture()
	f.node()
	body := f.cleanup.Images(ctx, true, 2*time.Hour, nil, nil).Images
	equal(t, true, body.DryRun)
	equal(t, 4, len(body.Removed))
	equal(t, 0, len(f.fake.starting("docker image rm")))
}

func TestAContainerListingDockerDidNotAnswerFailsTheRunBeforeAnyImageIsLookedAt(t *testing.T) {
	f := newCleanupFixture()
	f.fake.answerWith("docker ps -a --no-trunc --format {{.Image}}", 1, "", "Cannot connect")
	r := f.cleanup.Images(ctx, false, 0, nil, nil)
	equal(t, false, r.OK())
	equal(t, false, r.Refused)
	if !strings.Contains(r.Failure, "Cannot connect") {
		t.Fatal(r.Failure)
	}
	equal(t, 0, len(f.fake.starting("docker image")))
}

func TestAnImageDockerRefusesIsAFailedRowAndTheRunCarriesOn(t *testing.T) {
	f := newCleanupFixture()
	f.node()
	f.fake.answerWith("docker image rm "+idDangling, 1, "", "image has dependent child images")
	body := f.cleanup.Images(ctx, false, 2*time.Hour, nil, nil).Images
	equal(t, "UNPINNED", imageReasons(body.Removed)[idUnpinned])
	equal(t, "", imageReasons(body.Removed)[idDangling])
	equal(t, idDangling, body.Failed[0].ID)
	equal(t, "image has dependent child images", body.Failed[0].Error)
}

func TestARequestWithoutAMinAgeKeepsImagesOfTheLastSixHoursAndOneOfZeroKeepsNone(t *testing.T) {
	f := newCleanupFixture()
	f.node()
	defaults := f.cleanup.ImagesRequest(ctx, ptr(`{"dryRun":true,"keep":["registry.qits.example/pinned:7"]}`)).Images
	equal(t, "TOO_YOUNG", imageReasons(defaults.Kept)[idYoung])
	equal(t, "PINNED", imageReasons(defaults.Kept)[idPinned])
	none := f.cleanup.ImagesRequest(ctx, ptr(`{"dryRun":true,"minAge":"PT0S"}`)).Images
	equal(t, "UNPINNED", imageReasons(none.Removed)[idYoung])
}

func TestAMissingBodyOrDryRunIsADryRunAndAMalformedOneIsRefused(t *testing.T) {
	f := newCleanupFixture()
	f.node()
	equal(t, true, f.cleanup.ImagesRequest(ctx, nil).Images.DryRun)
	equal(t, true, f.cleanup.ImagesRequest(ctx, ptr(`{"minAge":"PT1H"}`)).Images.DryRun)
	equal(t, 0, len(f.fake.starting("docker image rm")))
	equal(t, true, f.cleanup.ImagesRequest(ctx, ptr(`{"minAge":"two hours"}`)).Refused)
	equal(t, true, f.cleanup.ImagesRequest(ctx, ptr(`not json`)).Refused)
	equal(t, true, f.cleanup.BuildCacheRequest(ctx, ptr(`{"dryRun":false,"keepStorageBytes":-1}`)).Refused)
}

func TestImageLinesFoldPerIdAndReadSizeAndCreation(t *testing.T) {
	images := docker.ReadImages(idUnpinned + "|a|1|" + hcOld + "|1.5GB\n" + idUnpinned + "|a|2|" + hcOld + "|1.5GB\n")
	equal(t, 1, len(images))
	equalSlices(t, []string{"a:1", "a:2"}, images[0].Tags)
	equal(t, int64(1_500_000_000), images[0].SizeBytes)
	equal(t, true, images[0].CreatedAt.Equal(time.Date(2026, 8, 18, 2, 46, 43, 0, time.UTC)))
}

func TestJavaDurationsReadAsJavaReadsThem(t *testing.T) {
	for text, want := range map[string]time.Duration{
		"PT6H": 6 * time.Hour, "PT0S": 0, "pt1h": time.Hour, "P1DT2H": 26 * time.Hour,
		"PT1.5S": 1500 * time.Millisecond, "-PT1H": -time.Hour, "PT-30M": -30 * time.Minute,
	} {
		got, ok := javaDuration(text)
		if !ok || got != want {
			t.Fatalf("%s: want %v, got %v (%v)", text, want, got, ok)
		}
	}
	for _, text := range []string{"", "P", "PT", "6h", "two hours", "3600", "P1H"} {
		if _, ok := javaDuration(text); ok {
			t.Fatalf("%q read as a duration", text)
		}
	}
}

// --- pacing and the in-use ids (qits-4367) -----------------------------------------------------

func TestAnImageOverTheSizeIsKeptBusyWhileAnImageBuildRunsAndASmallOneStillGoes(t *testing.T) {
	f := newCleanupFixture()
	f.bigAndSmall()
	f.building = true
	body := f.cleanup.Images(ctx, false, 2*time.Hour, nil, nil).Images
	equalMaps(t, map[string]string{idBig: "BUSY"}, imageReasons(body.Kept))
	equalMaps(t, map[string]string{idSmall: "DANGLING"}, imageReasons(body.Removed))
	equalSlices(t, []string{"docker image rm " + idSmall}, f.fake.starting("docker image rm"))
	equal(t, 0, len(body.Failed))
	equal(t, true, body.Stopped == nil)
	dry := f.cleanup.Images(ctx, true, 2*time.Hour, nil, nil).Images
	equalMaps(t, map[string]string{idBig: "BUSY"}, imageReasons(dry.Kept), "a dry run decides the same")
}

func TestABusyImageIsRemovedByTheNextPassOnceNoImageBuildRuns(t *testing.T) {
	f := newCleanupFixture()
	f.bigAndSmall()
	f.building = true
	f.cleanup.Images(ctx, false, 2*time.Hour, nil, nil)
	f.building = false
	next := f.cleanup.Images(ctx, false, 2*time.Hour, nil, nil).Images
	equal(t, "DANGLING", imageReasons(next.Removed)[idBig])
	equal(t, int64(13_405_000_000), next.BytesReclaimed)
}

func TestTheSizeThresholdIsTheSettingsAndAnImageAtItGoesUnderABuild(t *testing.T) {
	f := newCleanupFixture()
	f.bigAndSmall()
	f.building = true
	f.cleanup.SetSettings(settings.HostCleanup{BusyImageBytes: 13_400_000_000})
	body := f.cleanup.Images(ctx, false, 2*time.Hour, nil, nil).Images
	equalMaps(t, map[string]string{idBig: "DANGLING", idSmall: "DANGLING"}, imageReasons(body.Removed))
}

func TestImagesAreRemovedOneAtATimeWithTheProbeBeforeEachAndThePauseBetween(t *testing.T) {
	f := newCleanupFixture()
	f.node()
	f.cleanup.SetSettings(settings.HostCleanup{BusyImageBytes: 1_000_000_000, RemovalPause: 7 * time.Second})
	f.cleanup.Images(ctx, false, 2*time.Hour, pins, pinPrefix)
	var paced []string
	for _, l := range f.fake.lines() {
		if strings.HasPrefix(l, "docker version") || strings.HasPrefix(l, "docker image rm") {
			paced = append(paced, l)
		}
	}
	equalSlices(t, []string{
		"docker version --format {{.Server.Version}}",
		"docker image rm " + idDangling,
		"docker version --format {{.Server.Version}}",
		"docker image rm old/thing:a old/thing:b",
	}, paced)
	equalSlices(t, []time.Duration{7 * time.Second}, f.pauses, "a pause between two, none before one")
	equal(t, LivenessDeadline, f.fake.deadlineOf("docker version --format {{.Server.Version}}"))
}

func TestTheDefaultPauseIsTenSecondsAndADryRunNeitherPausesNorProbes(t *testing.T) {
	f := newCleanupFixture()
	equal(t, 10*time.Second, f.cleanup.Settings().RemovalPause)
	equal(t, int64(1_000_000_000), f.cleanup.Settings().BusyImageBytes)
	f.node()
	f.cleanup.Images(ctx, true, 2*time.Hour, nil, nil)
	equal(t, 0, len(f.pauses))
	equal(t, 0, len(f.fake.starting("docker version")))
}

func TestAProbeDockerDoesNotAnswerStopsThePassAndTheRestAreNotAttemptedRatherThanFailed(t *testing.T) {
	f := newCleanupFixture()
	f.node()
	f.fake.timeout("docker version")
	body := f.cleanup.Images(ctx, false, 2*time.Hour, nil, nil).Images
	equal(t, 0, len(f.fake.starting("docker image rm")))
	equal(t, 1, len(f.fake.starting("docker version")), "one probe, then the pass stops")
	equal(t, "NOT_ATTEMPTED", imageReasons(body.Kept)[idDangling])
	equal(t, "NOT_ATTEMPTED", imageReasons(body.Kept)[idUnpinned])
	equal(t, 0, len(body.Removed))
	equal(t, 0, len(body.Failed))
	equal(t, int64(0), body.BytesReclaimed)
	if body.Stopped == nil || !strings.Contains(*body.Stopped, "did not answer within 10s") {
		t.Fatalf("stopped: %v", body.Stopped)
	}
}

func TestAProbeThatFailsAfterTheFirstRemovalStopsTheRest(t *testing.T) {
	f := newCleanupFixture()
	f.node()
	f.builder = ""
	probes := []docker.Separated{
		{Stdout: "29.1.0\n"},
		{ExitCode: 1, StderrTail: "Cannot connect to the Docker daemon"},
	}
	f.fake.hook = func(argv []string) (docker.Separated, bool) {
		if strings.Join(argv, " ") == "docker version --format {{.Server.Version}}" {
			p := probes[0]
			probes = probes[1:]
			return p, true
		}
		return docker.Separated{}, false
	}
	body := f.cleanup.Images(ctx, false, 2*time.Hour, pins, pinPrefix).Images
	equalSlices(t, []string{"docker image rm " + idDangling}, f.fake.starting("docker image rm"))
	equal(t, "NOT_ATTEMPTED", imageReasons(body.Kept)[idUnpinned])
	if body.Stopped == nil || !strings.Contains(*body.Stopped, "Cannot connect") {
		t.Fatalf("stopped: %v", body.Stopped)
	}
}

func TestAnImageAContainerRunsOnIsKeptInUseByItsIdEvenAfterItsTagHasMoved(t *testing.T) {
	f := newCleanupFixture()
	f.fake.answer("docker ps -a --no-trunc --format {{.Image}}", "registry.qits.example/app:1\n")
	f.fake.answer("docker ps -a -q --no-trunc", cRunning+"\n"+cStopped+"\n")
	f.fake.answer("docker inspect --type container --format {{.Image}}", idMoved+"\n"+idSmall+"\n")
	f.fake.answer("docker image ls --all --no-trunc", strings.Join([]string{
		idMoved + "|<none>|<none>|" + hcOld + "|900MB",
		idSmall + "|old/app|2|" + hcOld + "|5MB",
		idBig + "|registry.qits.example/app|1|" + hcOld + "|13.4GB",
	}, "\n"))
	body := f.cleanup.Images(ctx, false, 2*time.Hour, nil, nil).Images
	equalMaps(t, map[string]string{idMoved: "IN_USE", idSmall: "IN_USE", idBig: "IN_USE"}, imageReasons(body.Kept))
	equal(t, 0, len(f.fake.starting("docker image rm")))
	equalSlices(t, []string{"docker inspect --type container --format {{.Image}} " + cRunning + " " + cStopped},
		f.fake.starting("docker inspect"))
}

func TestTheContainersAreInspectedInBatches(t *testing.T) {
	f := newCleanupFixture()
	var list []string
	for i := 0; i < InspectBatch+1; i++ {
		list = append(list, hex64(i+1))
	}
	f.fake.answer("docker ps -a -q --no-trunc", strings.Join(list, "\n")+"\n")
	f.bigAndSmall()
	f.cleanup.Images(ctx, true, 0, nil, nil)
	inspects := f.fake.starting("docker inspect")
	equal(t, 2, len(inspects))
	equal(t, InspectBatch+6, len(strings.Split(inspects[0], " ")))
	equal(t, 1+6, len(strings.Split(inspects[1], " ")))
}

func hex64(i int) string {
	const digits = "0123456789abcdef"
	b := []byte(strings.Repeat("0", 64))
	for p := 63; i > 0; p-- {
		b[p] = digits[i%16]
		i /= 16
	}
	return string(b)
}

func TestAContainerGoneBetweenTheListingAndTheInspectProtectsNothingButAnyOtherFailureFailsThePass(t *testing.T) {
	f := newCleanupFixture()
	f.bigAndSmall()
	f.fake.answer("docker ps -a -q --no-trunc", cRunning+"\n"+cStopped+"\n")
	f.fake.answerWith("docker inspect --type container", 1, idSmall+"\n",
		"Error response from daemon: No such container: "+cStopped)
	gone := f.cleanup.Images(ctx, false, 2*time.Hour, nil, nil)
	equal(t, true, gone.OK())
	equal(t, "IN_USE", imageReasons(gone.Images.Kept)[idSmall])

	f.fake.mu.Lock()
	f.fake.calls = nil
	f.fake.mu.Unlock()
	f.fake.answerWith("docker inspect --type container", 1, "", "permission denied")
	broken := f.cleanup.Images(ctx, false, 2*time.Hour, nil, nil)
	equal(t, false, broken.OK())
	if !strings.Contains(broken.Failure, "permission denied") {
		t.Fatal(broken.Failure)
	}
	equal(t, 0, len(f.fake.starting("docker image")))

	f.fake.timeout("docker ps -a -q --no-trunc")
	late := f.cleanup.Images(ctx, false, 2*time.Hour, nil, nil)
	equal(t, false, late.OK())
	if !strings.Contains(late.Failure, "docker ps -a -q did not answer") {
		t.Fatal(late.Failure)
	}
}

func TestAnImageBuildRunsWhileTheEstateWantsOneTheLastInventoryDoesNotReportEnded(t *testing.T) {
	spec := &protocol.LeaseSpec{Image: "registry.qits.example/qits/build-images/x:1"}
	build := protocol.LeaseEntry{LeaseID: "b1", SlotType: protocol.SlotImageBuild, Desired: protocol.DesiredRunning, Spec: spec}
	ws := protocol.LeaseEntry{LeaseID: "w1", SlotType: protocol.SlotWorkspace, Desired: protocol.DesiredRunning, Spec: spec}
	estate := &protocol.Estate{Leases: []protocol.LeaseEntry{build, ws}}
	inv := func(state protocol.LeaseState) *protocol.Inventory {
		return &protocol.Inventory{Leases: []protocol.LeaseReport{{LeaseID: "b1", State: state}}}
	}
	equal(t, false, ImageBuildRunning(nil, nil))
	equal(t, true, ImageBuildRunning(estate, nil), "not reported yet: running")
	equal(t, true, ImageBuildRunning(estate, inv(protocol.LeaseRunning)))
	equal(t, false, ImageBuildRunning(estate, inv(protocol.LeaseExited)))
	equal(t, false, ImageBuildRunning(&protocol.Estate{Leases: []protocol.LeaseEntry{ws}}, nil), "a workspace is no image build")
	ended := build
	ended.Desired = protocol.DesiredEnded
	equal(t, false, ImageBuildRunning(&protocol.Estate{Leases: []protocol.LeaseEntry{ended}}, nil), "an ended one is not wanted")
}

func TestTheSettingsAreReadFromTheEnvironmentAndAnUnreadableOneIsTheDefault(t *testing.T) {
	// The parser is internal/settings'; this pins the values the cleanup reads.
	size, ok := settings.CleanupSize("512MiB")
	equal(t, true, ok)
	equal(t, int64(512*1024*1024), size)
	d, ok := settings.CleanupDuration("3")
	equal(t, true, ok)
	equal(t, 3*time.Second, d)
	_, ok = settings.CleanupDuration("-PT1S")
	equal(t, false, ok)
	equal(t, settings.HostCleanup{BusyImageBytes: 1_000_000_000, RemovalPause: 10 * time.Second, DiskUsageBackoff: time.Hour},
		settings.DefaultHostCleanup)
}

// --- volumes -----------------------------------------------------------------------------------

func (f *cleanupFixture) volumes() {
	f.fake.answer("docker volume ls --format {{.Name}}", strings.Join([]string{anonOld, anonYoung, anonLabel, namedVol, mountedVol}, "\n"))
	f.fake.answer("docker volume ls --filter dangling=true", strings.Join([]string{
		anonOld + "|",
		anonYoung + "|com.docker.volume.anonymous=",
		anonLabel + "|com.docker.volume.anonymous=,x=y",
		namedVol + "|com.docker.compose.project=db",
	}, "\n"))
	f.fake.answer("docker volume inspect --format", "2026-12-01T10:00:00+01:00\n")
	f.fake.answer("docker volume inspect --format "+docker.VolumeDetailFormat+" "+anonYoung,
		"2026-12-20T11:30:00Z\ncom.docker.volume.anonymous=\n")
}

func TestOnANodeTargetOnlyOldAnonymousVolumesNoContainerMountsAreRemoved(t *testing.T) {
	f := newCleanupFixture()
	f.volumes()
	r := f.cleanup.Volumes(ctx, false, time.Hour)
	body := r.Volumes
	equal(t, ScopeNode, body.Scope)
	equal(t, 5, body.Examined)
	equalMaps(t, map[string]string{anonOld: "ANONYMOUS_UNUSED", anonLabel: "ANONYMOUS_UNUSED"}, volumeReasons(body.Removed))
	equalMaps(t, map[string]string{anonYoung: "TOO_YOUNG", namedVol: "NAMED", mountedVol: "IN_USE"}, volumeReasons(body.Kept))
	equalMaps(t, map[string]int{"ANONYMOUS_UNUSED": 2}, body.RemovedByReason)
	equalMaps(t, map[string]int{"IN_USE": 1, "NAMED": 1, "TOO_YOUNG": 1}, body.KeptByReason)
	equalSlices(t, []string{"docker volume rm " + anonOld, "docker volume rm " + anonLabel}, f.fake.starting("docker volume rm"))
	if !strings.Contains(r.Encode(), `"keptByReason":{"IN_USE":1,"NAMED":1,"TOO_YOUNG":1}`) {
		t.Fatal(r.Encode())
	}
}

func TestOnAnOwnTargetTheVolumeCleanupRemovesNothingAndKeepsEveryVolumeOutOfScope(t *testing.T) {
	f := newCleanupFixture()
	f.scope = ScopeOwn
	f.volumes()
	body := f.cleanup.Volumes(ctx, false, time.Hour).Volumes
	equal(t, ScopeOwn, body.Scope)
	equal(t, 0, len(body.Removed))
	equalMaps(t, map[string]int{"OUT_OF_SCOPE": 5}, body.KeptByReason)
	equal(t, 0, len(f.fake.starting("docker volume rm")))
	equal(t, 0, len(f.fake.starting("docker volume ls --filter")))
}

func TestAVolumeDryRunRemovesNothing(t *testing.T) {
	f := newCleanupFixture()
	f.volumes()
	equal(t, 2, len(f.cleanup.Volumes(ctx, true, time.Hour).Volumes.Removed))
	equal(t, 0, len(f.fake.starting("docker volume rm")))
}

func TestAnonymityIsTheHexNameOrDockersLabel(t *testing.T) {
	equal(t, true, Anonymous(anonOld, ""))
	equal(t, true, Anonymous("x", "a=b,com.docker.volume.anonymous="))
	equal(t, false, Anonymous("x", "com.docker.volume.anonymous.not=1"))
	equal(t, false, Anonymous(strings.Repeat("a", 63), ""))
}

// --- build cache -------------------------------------------------------------------------------

func TestTheBuildCachePruneBoundsDockersCacheAndCleansTheRunnersBuilderByThePins(t *testing.T) {
	f := newCleanupFixture()
	f.scope = ScopeOwn
	f.fake.answerWith("docker builder prune", 0, "ID\tRECLAIMABLE\nTotal:\t1.2GB\n", "Flag --keep-storage has been deprecated")
	f.reclaims = 300_000_000
	body := f.cleanup.BuildCacheRequest(ctx, ptr(`{"dryRun":false,"keepImages":["golang:1.27","qits/workspace:1"]}`)).Cache
	equalSlices(t, []string{
		"docker builder prune --all --force --keep-storage 10737418240",
	}, f.fake.lines())
	equalSlices(t, []string{"dryRun=false pins=[golang:1.27 qits/workspace:1]"}, f.cleaned)
	equal(t, int64(1_200_000_000), body.Host.ReclaimedBytes)
	equal(t, true, body.Host.Error == nil)
	equal(t, hcBuilder, body.Builders[0].Container)
	equal(t, int64(300_000_000), body.Builders[0].ReclaimedBytes)
	equal(t, ScopeOwn, body.Scope)
}

func TestOnANodeTargetEveryBuildxBuilderIsPrunedToTheBuilderKeepStorage(t *testing.T) {
	f := newCleanupFixture()
	f.fake.answer("docker ps -a --filter name=buildx_buildkit_", "buildx_buildkit_boot0\n")
	f.builder = ""
	body := f.cleanup.BuildCacheRequest(ctx, ptr(`{"dryRun":false,"keepStorageBytes":2000000000,"builderKeepStorageBytes":1000000}`)).Cache
	equalSlices(t, []string{
		"docker builder prune --all --force --keep-storage 2000000000",
		"docker ps -a --filter name=buildx_buildkit_ --format {{.Names}}",
		"docker exec buildx_buildkit_boot0 buildctl prune --keep-storage 1",
	}, f.fake.lines())
	equal(t, "buildx_buildkit_boot0", body.Builders[0].Container)
}

func TestABuildCacheDryRunReadsEachCacheAndReclaimsNothing(t *testing.T) {
	f := newCleanupFixture()
	f.scope = ScopeOwn
	f.fake.answer("docker buildx du", "Reclaimable:\t290MB\nTotal:\t1GB\n")
	r := f.cleanup.BuildCacheRequest(ctx, nil)
	body := r.Cache
	equalSlices(t, []string{"docker buildx du"}, f.fake.lines())
	equalSlices(t, []string{"dryRun=true pins=[]"}, f.cleaned)
	equal(t, true, body.DryRun)
	equal(t, int64(0), body.Host.ReclaimedBytes)
	equal(t, "Reclaimable: 290MB; Total: 1GB", *body.Host.Detail)
	if !strings.HasPrefix(r.Encode(), `{"scope":"OWN","targetId":"r1","dryRun":true,"host":{"reclaimedBytes":0,"detail":`) {
		t.Fatal(r.Encode())
	}
}

func TestACacheDockerFailsIsItsOwnErrorAndTheOthersStillRun(t *testing.T) {
	f := newCleanupFixture()
	f.scope = ScopeOwn
	f.fake.answerWith("docker builder prune", 1, "", "buildx: permission denied")
	body := f.cleanup.BuildCacheRequest(ctx, ptr(`{"dryRun":false}`)).Cache
	equal(t, "buildx: permission denied", *body.Host.Error)
	equal(t, 1, len(body.Builders))
	f.fails = "buildctl du: no answer"
	body = f.cleanup.BuildCacheRequest(ctx, ptr(`{"dryRun":false}`)).Cache
	equal(t, "buildctl du: no answer", *body.Builders[0].Error)
}

// --- through the docker frame ------------------------------------------------------------------

const requestID = "6f1e2d3c-4b5a-4968-8776-655443322110"

func TestTheDockerFrameAnswersTheReportAMalformedRequestRefusedAndADockerFailureFailed(t *testing.T) {
	f := newCleanupFixture()
	ops := NewDockerOperations(hcTarget, f.cleanup.Docker, f.cleanup, nil)
	f.volumes()
	okResult := ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: protocol.DockerGCVolumes})
	equal(t, protocol.StatusOK, okResult.Status)
	var body map[string]any
	if err := json.Unmarshal([]byte(okResult.Body), &body); err != nil {
		t.Fatal(err)
	}
	equal(t, true, body["dryRun"].(bool))
	equal(t, hcTarget, body["targetId"].(string))

	refusedResult := ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: protocol.DockerGCImages, GC: ptr(`{"minAge":"x"}`)})
	equal(t, protocol.StatusRefused, refusedResult.Status)

	f.fake.answerWith("docker ps -a --no-trunc --format {{.Image}}", 1, "", "Cannot connect")
	failedResult := ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: protocol.DockerGCImages})
	equal(t, protocol.StatusFailed, failedResult.Status)
	if !strings.Contains(failedResult.Body, "Cannot connect") {
		t.Fatal(failedResult.Body)
	}
}

func TestADockerOperationsWithoutAScopeIsOwn(t *testing.T) {
	f := newCleanupFixture()
	ops := NewDockerOperations(hcTarget, f.cleanup.Docker, nil, nil)
	f.volumes()
	r := ops.Answer(ctx, protocol.Docker{RequestID: requestID, Op: protocol.DockerGCVolumes, GC: ptr(`{"dryRun":false}`)})
	if !strings.Contains(r.Body, `"scope":"OWN"`) {
		t.Fatal(r.Body)
	}
	equal(t, 0, len(f.fake.starting("docker volume rm")))
}

func TestTheScopeIsNodeOnlyWhenTheEstateSaysSo(t *testing.T) {
	equal(t, ScopeNode, ScopeOf(ptr("NODE")))
	equal(t, ScopeNode, ScopeOf(ptr(" node ")))
	equal(t, ScopeOwn, ScopeOf(ptr("OWN")))
	equal(t, ScopeOwn, ScopeOf(nil))
	equal(t, ScopeOwn, ScopeOf(ptr("EVERYTHING")))
}

// --- the scheduled pass ------------------------------------------------------------------------

func TestTheScheduledPassOnAnOwnTargetPrunesTheBuildCacheAloneAndNeverTouchesAnImage(t *testing.T) {
	f := newCleanupFixture()
	f.scope = ScopeOwn
	f.volumes()
	_ = HostCleanupPass{Cleanup: f.cleanup, Log: discard()}.Run(ctx)
	equalSlices(t, []string{
		"docker builder prune --all --force --keep-storage 10737418240",
	}, f.fake.lines())
	equalSlices(t, []string{"dryRun=false pins=[]"}, f.cleaned)
}

func TestTheScheduledPassOnANodeTargetAlsoRemovesOldAnonymousVolumesButNeverAnImage(t *testing.T) {
	f := newCleanupFixture()
	f.volumes()
	f.node()
	_ = HostCleanupPass{Cleanup: f.cleanup, Log: discard()}.Run(ctx)
	if !strings.HasPrefix(f.fake.lines()[0], "docker builder prune --all --force --keep-storage") {
		t.Fatal(f.fake.lines())
	}
	equalSlices(t, []string{"docker volume rm " + anonOld, "docker volume rm " + anonLabel}, f.fake.starting("docker volume rm"))
	equal(t, 0, len(f.fake.starting("docker image")))
	equal(t, 0, len(f.fake.starting("docker ps -a --no-trunc")))
}

func TestTheSummaryIsOneLineWithTheCounts(t *testing.T) {
	f := newCleanupFixture()
	f.volumes()
	equal(t, `scope=NODE dryRun examined=5 removed=2 removedByReason={"ANONYMOUS_UNUSED":2} keptByReason={"IN_USE":1,"NAMED":1,"TOO_YOUNG":1} failed=0`,
		f.cleanup.Volumes(ctx, true, time.Hour).Summary())
	f.node()
	equal(t, "scope=NODE examined=7 removed=2 bytesReclaimed=11000000 kept=5 failed=0",
		f.cleanup.Images(ctx, false, 2*time.Hour, pins, pinPrefix).Summary())
	equal(t, "scope=NODE builders=1 reclaimedBytes=0 errors=0", f.cleanup.BuildCache(ctx, false, 1, 1).Summary())
}

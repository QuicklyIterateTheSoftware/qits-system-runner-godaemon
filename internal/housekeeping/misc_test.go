package housekeeping

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/docker"
)

// HostUsageTest, RunnerImagesTest, SelfContainerTest, OwnResourcesTest and
// the namespaces' prefix rule.

const meminfoText = "MemTotal:       32768000 kB\nMemFree:         1000000 kB\nMemAvailable:   20480000 kB\n"

func statText(user, system, idle, iowait int) string {
	return "cpu  " + itoa(user) + " 0 " + itoa(system) + " " + itoa(idle) + " " + itoa(iowait) +
		" 0 0 0 0 0\ncpu0 1 2 3 4 5 6 7 8 9 10\nintr 12345\n"
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	s := ""
	for ; i > 0; i /= 10 {
		s = string(rune('0'+i%10)) + s
	}
	return s
}

func write(t *testing.T, dir, name, text string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// --- HostUsage ---------------------------------------------------------------------------------

func TestTheCpuShareIsTheBusyTimeSinceTheLastSampleAndTheFirstHasNone(t *testing.T) {
	dir := t.TempDir()
	stat := write(t, dir, "stat", statText(100, 100, 700, 100))
	u := NewHostUsage(stat, write(t, dir, "meminfo", meminfoText), write(t, dir, "online", "0-15\n"), "", func() int { return 4 })
	first := u.Sample()
	equal(t, true, first.CPUBusyPercent == nil, "nothing to compare the first sample with")
	equal(t, 16, *first.CPUCount)
	equal(t, int64(32768000*1024), *first.MemoryTotalBytes)
	equal(t, int64(20480000*1024), *first.MemoryAvailableBytes)
	write(t, dir, "stat", statText(250, 250, 800, 100))
	equal(t, 75.0, *u.Sample().CPUBusyPercent)
	equal(t, true, u.Sample().CPUBusyPercent == nil, "no time passed")
}

func TestTheDiskIsTheFilesystemUnderTheStateDirectory(t *testing.T) {
	dir := t.TempDir()
	s := NewHostUsage(filepath.Join(dir, "missing-stat"), filepath.Join(dir, "missing"), "", dir, nil).Sample()
	if s.DiskTotalBytes == nil || s.DiskUsedBytes == nil {
		t.Skip("no statfs on this platform")
	}
	equal(t, true, *s.DiskUsedBytes <= *s.DiskTotalBytes)
}

func TestAnUnreadableSourceReadsAsNullAndNeverThrows(t *testing.T) {
	dir := t.TempDir()
	s := NewHostUsage(filepath.Join(dir, "no-stat"), filepath.Join(dir, "no-meminfo"), "", "", func() int { return 4 }).Sample()
	equal(t, true, s.CPUBusyPercent == nil && s.CPUCount == nil && s.MemoryTotalBytes == nil &&
		s.MemoryAvailableBytes == nil && s.DiskTotalBytes == nil && s.DiskUsedBytes == nil)
}

func TestTheCpuLineIsUserThroughStealAndIdleIsIdlePlusIowait(t *testing.T) {
	times, ok := CPUTimes(ptr("cpu  1 2 3 4 5 6 7 8 9 10\n"))
	equal(t, true, ok)
	equal(t, [2]int64{36, 9}, times)
	times, _ = CPUTimes(ptr("cpu 1 2 3 4\n"))
	equal(t, [2]int64{10, 4}, times)
	for _, text := range []*string{ptr("cpu0 1 2 3 4 5\n"), ptr("cpu 1 x 3 4 5\n"), nil} {
		_, ok := CPUTimes(text)
		equal(t, false, ok)
	}
}

func TestTheShareIsRoundedToOneDecimal(t *testing.T) {
	equal(t, 33.3, *BusyPercent([2]int64{0, 0}, [2]int64{3, 2}))
	equal(t, 0.0, *BusyPercent([2]int64{0, 0}, [2]int64{10, 10}))
	equal(t, true, BusyPercent([2]int64{10, 5}, [2]int64{10, 5}) == nil)
}

func TestTheOnlineCpusAreCountedFromTheList(t *testing.T) {
	n, ok := OnlineCPUs("0-3,8,10-11\n")
	equal(t, true, ok)
	equal(t, 7, n)
	_, ok = OnlineCPUs("3-1")
	equal(t, false, ok)
}

// --- RunnerImages ------------------------------------------------------------------------------

const imagesRepo = "registry.qits.example/qits/qits-system-runner-go"

func imagesFake() *fakeDocker {
	f := newFake()
	f.fallback = docker.Separated{ExitCode: 1, StderrTail: "No such image"}
	f.answer("docker image ls --no-trunc --format {{.Repository}}:{{.Tag}}|{{.ID}}", strings.Join([]string{
		imagesRepo + ":2026.1.1|sha256:own",
		"qits/qits-system-runner-go:latest|sha256:own",
		imagesRepo + ":2026.1.0|sha256:old",
		imagesRepo + ":2026.0.9|sha256:used",
		"qits/qits-system-runner-go:<none>|sha256:dangling",
		"alpine:3|sha256:alpine",
		imagesRepo + "-other:1|sha256:other",
		"registry.qits.example/qits/qits-system-runner:2026.1.0|sha256:java",
		"registry.example:5000/qits/qits-ci-runner:2026.1.0|sha256:neighbour",
		"",
	}, "\n"))
	f.answer("docker inspect --format {{.Image}} 0123456789ab", "sha256:own\n")
	for ref, id := range map[string]string{imagesRepo + ":2026.1.1": "own", "qits/qits-system-runner-go:latest": "own",
		imagesRepo + ":2026.1.0": "old", imagesRepo + ":2026.0.9": "used"} {
		f.answer("docker image inspect --format {{.Id}} "+ref, "sha256:"+id+"\n")
	}
	f.answer("docker ps -a -q --filter ancestor=sha256:used", "cafebabe0000\n")
	f.answer("docker ps -a -q --filter ancestor=", "")
	f.answer("docker image rm", "")
	return f
}

func TestTheLeftoverSweepRemovesOnlyUnusedRunnerImagesAndSparesTheRunningOne(t *testing.T) {
	f := imagesFake()
	equal(t, 1, NewRunnerImages(f.docker(), "0123456789ab", nil).SweepLeftovers(ctx))
	equalSlices(t, []string{"docker image rm " + imagesRepo + ":2026.1.0"}, f.starting("docker image rm"))
	equal(t, true, contains(f.lines(), "docker image ls --no-trunc --format {{.Repository}}:{{.Tag}}|{{.ID}}"))
	for _, l := range f.lines() {
		if strings.Contains(l, "qits-ci-runner") {
			t.Fatal("a neighbouring runner's image is not even looked at")
		}
	}
}

func TestARunnerThatCannotTellItsOwnImageRemovesNothing(t *testing.T) {
	f := imagesFake()
	equal(t, 0, NewRunnerImages(f.docker(), "", nil).SweepLeftovers(ctx))
	f2 := imagesFake()
	f2.answerWith("docker inspect --format {{.Image}} 0123456789ab", 1, "", "No such container")
	equal(t, 0, NewRunnerImages(f2.docker(), "0123456789ab", nil).SweepLeftovers(ctx))
	equal(t, 0, len(f.starting("docker image")), "it does not even list them")
	equal(t, 0, len(f2.starting("docker image")))
}

func TestARunnerRepositoryIsRecognisedUnderAnyRegistryAndNothingElseIs(t *testing.T) {
	equal(t, true, IsRunnerRepository("qits/qits-system-runner-go"))
	// The Java runner's images are its own housekeeping's, never this runner's (qits-4294).
	equal(t, false, IsRunnerRepository("qits/qits-system-runner"))
	equal(t, false, IsRunnerRepository("registry.qits.example/qits/qits-system-runner"))
	equal(t, true, IsRunnerRepository(imagesRepo))
	equal(t, false, IsRunnerRepository(imagesRepo+"-x"))
	equal(t, false, IsRunnerRepository("registry.qits.example/other/qits-system-runner2"))
	equal(t, false, IsRunnerRepository("registry.qits.example/qits/qits-ci-runner"))
}

func TestTheRunnerImagesPassIsTheLeftoverSweep(t *testing.T) {
	f := imagesFake()
	p := RunnerImagesPass{Images: NewRunnerImages(f.docker(), "0123456789ab", nil)}
	equal(t, "runner-images", p.Name())
	equal(t, true, p.Run(ctx) == nil)
	equal(t, 1, len(f.starting("docker image rm")))
}

func TestTheDanglingImagesPassPrunesDanglingOnlyAndAFailureIsALogLine(t *testing.T) {
	f := newFake()
	f.answerWith("docker image prune", 1, "", "daemon gone")
	p := DanglingImagesPass{C: Context{Docker: f.docker(), Log: discard()}}
	equal(t, "dangling-images", p.Name())
	equal(t, true, p.Run(ctx) == nil)
	equalSlices(t, []string{"docker image prune -f"}, f.lines())
}

// --- SelfContainer ------------------------------------------------------------------------------

const selfID = "137a7ce88caaea8690032dd0fdf96f0905ae2ed8fb03a7914d62b79deb58faa8"

func TestTheFullIdComesFromTheFilesDockerMountsIntoTheContainer(t *testing.T) {
	mountinfo := "1504 1460 8:1 /var/lib/docker/containers/" + selfID +
		"/resolv.conf /etc/resolv.conf rw,relatime - ext4 /dev/sda1 rw\n" +
		"1505 1460 8:1 /var/lib/docker/containers/" + selfID + "/hostname /etc/hostname rw,relatime - ext4 /dev/sda1 rw\n"
	equal(t, selfID, SelfFrom(mountinfo, "someone-set-a-hostname"))
	equal(t, "137a7ce88caa", SelfFrom("", "137a7ce88caa"))
	equal(t, "", SelfFrom("25 1 8:1 / / rw - ext4 /dev/sda1 rw\n", "buildhost"))
	equal(t, "", SelfFrom("", ""))
	equal(t, true, SameImage(selfID, "137a7ce88caa"))
	equal(t, true, SameImage("137a7ce88caa", selfID))
	equal(t, false, SameImage(selfID, "aaaaaaaaaaaa"))
	equal(t, false, SameImage("", selfID))
}

// --- OwnResources ------------------------------------------------------------------------------

// containersFake is a docker holding labelled containers, answering ps -aq by
// label filters and rm -f by removing.
type containersFake struct {
	*fakeDocker
	containers map[string]map[string]string
}

func newContainersFake() *containersFake {
	c := &containersFake{fakeDocker: newFake(), containers: map[string]map[string]string{}}
	c.hook = func(argv []string) (docker.Separated, bool) {
		switch {
		case len(argv) > 2 && argv[1] == "ps" && argv[2] == "-aq":
			var out []string
			for name, labels := range c.containers {
				if matches(labels, argv[3:]) {
					out = append(out, name)
				}
			}
			return docker.Separated{Stdout: strings.Join(sorted(out), "\n")}, true
		case len(argv) > 3 && argv[1] == "rm" && argv[2] == "-f":
			for _, name := range argv[3:] {
				delete(c.containers, name)
			}
			return docker.Separated{}, true
		}
		return docker.Separated{}, false
	}
	return c
}

func matches(labels map[string]string, filters []string) bool {
	for i := 0; i+1 < len(filters); i += 2 {
		k, v, _ := strings.Cut(strings.TrimPrefix(filters[i+1], "label="), "=")
		if labels[k] != v {
			return false
		}
	}
	return true
}

func sorted(s []string) []string {
	for i := range s {
		for j := i + 1; j < len(s); j++ {
			if s[j] < s[i] {
				s[i], s[j] = s[j], s[i]
			}
		}
	}
	return s
}

func TestTheLabelsAreTheOwnershipLabelAndTheWorkItemLabel(t *testing.T) {
	own := NewOwnResources("r1", newFake().docker(), nil)
	labels, err := own.Labels("item1")
	equal(t, true, err == nil)
	equalMaps(t, map[string]string{"qits.system.runner": "r1", "qits.system.runner.lease": "item1"}, labels)
	_, err = own.Labels("a b")
	equal(t, true, err != nil)
}

func TestReconcileRemovesOwnContainersOutsideTheKeepSetAndNothingElse(t *testing.T) {
	c := newContainersFake()
	c.containers["qits-system-runner-item-keep"] = map[string]string{"qits.system.runner": "r1", "qits.system.runner.lease": "keep"}
	c.containers["qits-system-runner-item-stale"] = map[string]string{"qits.system.runner": "r1", "qits.system.runner.lease": "stale"}
	c.containers["qits-system-runner-unworked"] = map[string]string{"qits.system.runner": "r1"}
	c.containers["qits-system-runner-item-other"] = map[string]string{"qits.system.runner": "r2", "qits.system.runner.lease": "stale"}
	c.containers["qits-ci-runner-item-x"] = map[string]string{"qits.ci.runner": "r1"}
	c.containers["qits-system-runner-r1"] = map[string]string{"qits.system.runner.process": "r1"}
	c.containers["qits-system-runner-unlabelled"] = map[string]string{}
	equal(t, 2, NewOwnResources("r1", c.docker(), nil).Reconcile(ctx, []string{"keep"}))
	equal(t, 5, len(c.containers))
	equal(t, true, c.containers["qits-system-runner-item-keep"] != nil)
	equalSlices(t, []string{
		"docker ps -aq --filter label=qits.system.runner=r1",
		"docker ps -aq --filter label=qits.system.runner=r1 --filter label=qits.system.runner.lease=keep",
	}, c.starting("docker ps"))
	equalSlices(t, []string{"docker rm -f qits-system-runner-item-stale", "docker rm -f qits-system-runner-unworked"},
		c.starting("docker rm"))
}

func TestAListingFailureSweepsNothing(t *testing.T) {
	c := newContainersFake()
	c.containers["qits-system-runner-item-stale"] = map[string]string{"qits.system.runner": "r1", "qits.system.runner.lease": "stale"}
	inner := c.hook
	c.hook = func(argv []string) (docker.Separated, bool) {
		if strings.Contains(strings.Join(argv, " "), "qits.system.runner.lease=keep") {
			return docker.Separated{ExitCode: 1, StderrTail: "Cannot connect to the Docker daemon"}, true
		}
		return inner(argv)
	}
	own := NewOwnResources("r1", c.docker(), nil)
	equal(t, 0, own.Reconcile(ctx, []string{"keep"}))
	equal(t, 0, len(c.starting("docker rm")))
	c.hook = func([]string) (docker.Separated, bool) {
		return docker.Separated{ExitCode: 1, StderrTail: "Cannot connect to the Docker daemon"}, true
	}
	equal(t, 0, own.Reconcile(ctx, nil))
	_, err := own.Containers(ctx)
	var failed *ListingFailed
	equal(t, true, errors.As(err, &failed))
	equal(t, true, strings.Contains(failed.Message, "Cannot connect"))
	equal(t, 1, len(c.containers))
}

func TestReconcileNeverRemovesAVolumeAndTheVolumesAreListedByTheSameFilter(t *testing.T) {
	c := newContainersFake()
	c.containers["qits-system-runner-item-stale"] = map[string]string{"qits.system.runner": "r1", "qits.system.runner.lease": "stale"}
	c.answer("docker volume ls", "qits-system-runner-dot-claude-r1\nqits-system-runner-item-stale\n")
	own := NewOwnResources("r1", c.docker(), nil)
	equal(t, 1, own.Reconcile(ctx, nil))
	equal(t, 0, len(c.starting("docker volume")))
	volumes, err := own.Volumes(ctx)
	equal(t, true, err == nil)
	equalSlices(t, []string{"qits-system-runner-dot-claude-r1", "qits-system-runner-item-stale"}, volumes)
	equalSlices(t, []string{"docker volume ls -q --filter label=qits.system.runner=r1"}, c.starting("docker volume"))
}

// --- the namespaces -----------------------------------------------------------------------------

func TestNoRunnerKindsNamePrefixIsAnotherKindsPrefix(t *testing.T) {
	for _, a := range AllRoots {
		for _, b := range AllRoots {
			if a != b && strings.HasPrefix(a.NamePrefix+"-", b.NamePrefix+"-") {
				t.Fatalf("%s is under %s", a.NamePrefix, b.NamePrefix)
			}
		}
	}
	equal(t, true, RootSystem.LabelRoot == "qits.system.runner")
}

package selfupdate

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// The argv IS the sandbox, so it is asserted element for element. Ported from
// the toolkit's LifecycleArgvTest: its Shapes.SYSTEM cases as they are, its
// CI-shaped cases spelled for the system identity (the one this binary has),
// which reads the host's cgroups, the kernel log and uses kvm. A Java runner
// rolling over to a Go one and back runs exactly these command lines.

var a = docker.Argv{Binary: "docker"}

const longID = "3f2a9c1e-0000-4000-8000-000000000001"

var systemBinds = []string{
	"/var/run/docker.sock:/var/run/docker.sock",
	"qits-system-runner-state-3f2a9c1e:/var/lib/qits-system-runner",
}

// self is LifecycleArgvTest.self for the system identity: a container on the
// default bridge with the install's env (the token among it) and binds.
func self(labels map[string]string) SelfSpec {
	return SelfSpec{
		ID: "0123456789ab", Image: "sha256:old",
		Env: map[string]string{
			"QITS_SYSTEM_RUNNER_URL":                "https://system.qits.example.eu",
			"QITS_SYSTEM_RUNNER_ID":                 longID,
			"QITS_SYSTEM_RUNNER_SLOTS":              "2",
			"QITS_SYSTEM_RUNNER_REGISTRATION_TOKEN": "qits_tok_SPENT",
		},
		Labels:  labels,
		Binds:   append(append([]string(nil), systemBinds...), HostCgroupBind),
		Mounts:  nil,
		Restart: "unless-stopped",
		Network: "default",
	}
}

func systemSelf(binds, mounts []string, kernelLog, kvm bool) SelfSpec {
	return SelfSpec{ID: "0123456789ab", Image: "sha256:old", Env: map[string]string{},
		Labels:  map[string]string{"qits.system.runner.process": "r1", "qits.system.runner.version": "1"},
		Binds:   binds, Mounts: mounts, Restart: "unless-stopped", Network: "default", KernelLog: kernelLog, KVM: kvm}
}

func succ(version, image string, dns ...string) Successor {
	return Successor{RunnerID: "r1", Version: version, Image: image, DNS: dns}
}

func TestTheSuccessorIsTheContainerContractWithANewImageNameAndVersionAndNoToken(t *testing.T) {
	got := get(RunSuccessor(a, Successor{RunnerID: longID, Version: "2026.929.1",
		Image: "registry.qits.example.eu/qits/qits-system-runner:2026.929.1"},
		self(map[string]string{"qits.system.runner.process": longID, "qits.system.runner.version": "2026.928.93942"})))
	equal(t, []string{
		"docker", "run", "-d", "--name", "qits-system-runner-3f2a9c1e-2026.929.1",
		"--restart", "unless-stopped",
		"--label", "qits.system.runner.process=" + longID,
		"--label", "qits.system.runner.version=2026.929.1",
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"-v", "qits-system-runner-state-3f2a9c1e:/var/lib/qits-system-runner",
		"-v", "/sys/fs/cgroup:/qits/host-cgroup:ro",
		"-e", "QITS_SYSTEM_RUNNER_ID=" + longID,
		"-e", "QITS_SYSTEM_RUNNER_SLOTS=2",
		"-e", "QITS_SYSTEM_RUNNER_URL=https://system.qits.example.eu",
		"registry.qits.example.eu/qits/qits-system-runner:2026.929.1"}, got)
}

// The decommission helper removes every container labelled <labelRoot>=<id>:
// a runner container that carried it would be removed by its own runner.
func TestARunnerContainerCanNeverMatchItsOwnSweep(t *testing.T) {
	sweep := a.PsByLabels(map[string]string{"qits.system.runner": "r1"})
	equal(t, "label=qits.system.runner=r1", sweep[len(sweep)-1])
	successor := get(RunSuccessor(a, succ("2", "r/qits/qits-system-runner:2"),
		self(map[string]string{"qits.system.runner": "r1", "qits.system.runner.lease": "run-1", "keep": "me"})))
	for i := 0; i < len(successor)-1; i++ {
		if successor[i] == "--label" {
			l := successor[i+1]
			check(t, !strings.HasPrefix(l, "qits.system.runner=") && !strings.HasPrefix(l, "qits.system.runner.lease="), l)
		}
	}
	check(t, contains(successor, "keep=me"), "an operator's own label is carried")
	check(t, contains(successor, "qits.system.runner.process=r1"))
	ps := get(PsProcess(a, "r1"))
	equal(t, "label=qits.system.runner.process=r1", ps[len(ps)-1])
}

func TestASuccessorOnAnOperatorsNetworkStaysOnIt(t *testing.T) {
	onNet := SelfSpec{ID: "i", Image: "sha256:old", Mounts: []string{"type=volume,source=x,target=/x"},
		Restart: "always", Network: "qits-net", Binds: []string{HostCgroupBind}}
	equal(t, []string{"docker", "run", "-d", "--name", "qits-system-runner-r1-2", "--restart", "always",
		"--network", "qits-net", "--label", "qits.system.runner.process=r1", "--label",
		"qits.system.runner.version=2", "-v", "/sys/fs/cgroup:/qits/host-cgroup:ro",
		"--mount", "type=volume,source=x,target=/x", "r/i:2"},
		get(RunSuccessor(a, succ("2", "r/i:2"), onNet)))
}

// qits-2090: the resolvers decided for this rollover, one --dns each, in
// order, right after the restart policy and the network.
func TestTheSuccessorsResolversFollowTheRestartPolicyAndNetworkInOrder(t *testing.T) {
	onNet := SelfSpec{ID: "i", Image: "sha256:old", Restart: "always", Network: "qits-net", Binds: []string{HostCgroupBind}}
	equal(t, []string{"docker", "run", "-d", "--name", "qits-system-runner-r1-2", "--restart", "always",
		"--network", "qits-net", "--dns", "100.96.0.1", "--dns", "192.168.188.1", "--label",
		"qits.system.runner.process=r1", "--label", "qits.system.runner.version=2",
		"-v", "/sys/fs/cgroup:/qits/host-cgroup:ro", "r/i:2"},
		get(RunSuccessor(a, succ("2", "r/i:2", "100.96.0.1", "192.168.188.1"), onNet)))
	onBridge := get(RunSuccessor(a, succ("2", "r/i:2", "fd00::53"), self(map[string]string{})))
	equal(t, []string{"--restart", "unless-stopped", "--dns", "fd00::53", "--label"}, onBridge[5:10],
		"on the default bridge the resolvers follow the restart policy directly")
}

func TestNoResolversIsTodaysArgv(t *testing.T) {
	s := self(map[string]string{"k": "v"})
	today := get(RunSuccessor(a, succ("2", "r/i:2"), s))
	equal(t, today, get(RunSuccessor(a, Successor{RunnerID: "r1", Version: "2", Image: "r/i:2", DNS: []string{}}, s)))
	check(t, !contains(today, "--dns"), today)
}

// qits-2775: a successor that joins a network is the same container as a
// create, then one join per network, then a start.
func TestACreatedSuccessorIsTheRunFlagForFlagThenJoinedThenStarted(t *testing.T) {
	s := self(map[string]string{"k": "v"})
	sc := succ("2", "r/i:2", "10.231.2.106", "185.12.64.1")
	run := get(RunSuccessor(a, sc, s))
	create := get(CreateSuccessor(a, sc, s))
	equal(t, []string{"docker", "run", "-d"}, run[:3])
	equal(t, []string{"docker", "create"}, create[:2])
	equal(t, run[3:], create[2:])
	id := "0123456789ab"
	equal(t, []string{"docker", "network", "connect", "qits-private", id}, get(JoinSuccessor(a, "qits-private", id)))
	equal(t, []string{"docker", "start", id}, get(StartSuccessor(a, id)))
	for _, bad := range []string{"evil;rm", "", "-net", "a b"} {
		_, err := JoinSuccessor(a, bad, id)
		check(t, err != nil, bad)
		_, err = JoinSuccessor(a, "qits-private", bad)
		check(t, err != nil, bad)
	}
}

func TestAResolverThatIsNotAnIpLiteralIsRefused(t *testing.T) {
	for _, bad := range []string{"evil;rm", "host.example", "1.2.3.256", "", "100.96.0.1 -v"} {
		_, err := RunSuccessor(a, succ("2", "r/i:2", "100.96.0.1", bad), self(map[string]string{}))
		check(t, err != nil, bad)
	}
}

// qits-1818: the read-only host-cgroup bind is gained after the carried binds,
// before the mounts, and never given twice, as a bind or as a mount.
func TestACgroupReadingSuccessorGainsTheHostCgroupBindOnce(t *testing.T) {
	mounts := []string{"type=volume,source=x,target=/x"}
	gained := get(RunSuccessor(a, succ("2", "r/i:2"), systemSelf(systemBinds, mounts, false, false)))
	equal(t, []string{"docker", "run", "-d", "--name", "qits-system-runner-r1-2", "--restart",
		"unless-stopped", "--label", "qits.system.runner.process=r1", "--label",
		"qits.system.runner.version=2", "-v", "/var/run/docker.sock:/var/run/docker.sock", "-v",
		"qits-system-runner-state-3f2a9c1e:/var/lib/qits-system-runner", "-v",
		"/sys/fs/cgroup:/qits/host-cgroup:ro", "--mount", "type=volume,source=x,target=/x", "r/i:2"}, gained)
	withBind := append(append([]string(nil), systemBinds...), HostCgroupBind)
	equal(t, gained, get(RunSuccessor(a, succ("2", "r/i:2"), systemSelf(withBind, mounts, false, false))),
		"a predecessor that has the bind hands it on as it is, once")
	asMount := get(RunSuccessor(a, succ("2", "r/i:2"),
		systemSelf(systemBinds, []string{"type=bind,source=/sys/fs/cgroup,target=/qits/host-cgroup"}, false, false)))
	check(t, !contains(asMount, HostCgroupBind), "a mount already on /qits/host-cgroup got a second one", asMount)
}

func TestTheDecommissionHelperNeedsTheSocketOnly(t *testing.T) {
	helper := get(RunDecommissioner(a, "r1", "sha256:i", "", nil))
	for _, word := range []string{"cgroup", "kmsg", "kvm"} {
		for _, el := range helper {
			check(t, !strings.Contains(el, word), "the decommission helper needs the socket only", helper)
		}
	}
}

// qits-3206: the kernel log's device and capability right after the
// host-cgroup bind, only where the node has the device.
func TestAKernelLogReadingSuccessorGetsTheDeviceOnlyWhereTheNodeHasOne(t *testing.T) {
	mounts := []string{"type=volume,source=x,target=/x"}
	without := systemSelf(systemBinds, mounts, false, false)
	with := systemSelf(systemBinds, mounts, true, false)
	head := []string{"docker", "run", "-d", "--name", "qits-system-runner-r1-2", "--restart",
		"unless-stopped", "--label", "qits.system.runner.process=r1", "--label",
		"qits.system.runner.version=2", "-v", "/var/run/docker.sock:/var/run/docker.sock", "-v",
		"qits-system-runner-state-3f2a9c1e:/var/lib/qits-system-runner", "-v",
		"/sys/fs/cgroup:/qits/host-cgroup:ro"}
	tail := []string{"--mount", "type=volume,source=x,target=/x", "r/i:2"}
	plain := cat(head, tail)
	withDevice := cat(head, []string{"--device", "/dev/kmsg:/dev/kmsg:r", "--cap-add", "SYSLOG"}, tail)
	probed := succ("2", "r/i:2")
	probed.NodeGivesKernelLog = true

	equal(t, plain, get(RunSuccessor(a, succ("2", "r/i:2"), without)),
		"no device on the container and no probe: nothing a node without one would refuse")
	equal(t, withDevice, get(RunSuccessor(a, probed, without)), "the probe said the node can")
	equal(t, withDevice, get(RunSuccessor(a, succ("2", "r/i:2"), with)), "the running container has it")
	equal(t, withDevice, get(RunSuccessor(a, probed, with)), "once, not twice")
	equal(t, withDevice[3:], get(CreateSuccessor(a, probed, without))[2:])
	equal(t, plain[3:], get(CreateSuccessor(a, succ("2", "r/i:2"), without))[2:])
}

// The probe is the successor's image in its version-printing mode, with exactly
// the two flags, on no network, removed by docker when it ends.
func TestTheKernelLogProbeRunsTheImagesVersionProbeWithTheTwoFlags(t *testing.T) {
	equal(t, []string{"docker", "run", "--rm", "--network", "none", "--device", "/dev/kmsg:/dev/kmsg:r",
		"--cap-add", "SYSLOG", "-e", "QITS_SYSTEM_RUNNER_PRINT_VERSION=true", "r/i:2"},
		get(KernelLogProbe(a, "r/i:2")))
	for _, bad := range []string{"", "evil;rm", "-v", "a b"} {
		_, err := KernelLogProbe(a, bad)
		check(t, err != nil, bad)
	}
}

// qits-2397: --device /dev/kvm right after the kernel-log flags, on the kernel
// log's terms, decided independently of it.
func TestAKvmUsingSuccessorGetsTheDeviceOnlyWhereTheNodeHasOne(t *testing.T) {
	mounts := []string{"type=volume,source=x,target=/x"}
	without := systemSelf(systemBinds, mounts, false, false)
	withKVM := systemSelf(systemBinds, mounts, false, true)
	withBoth := systemSelf(systemBinds, mounts, true, true)
	head := []string{"docker", "run", "-d", "--name", "qits-system-runner-r1-2", "--restart",
		"unless-stopped", "--label", "qits.system.runner.process=r1", "--label",
		"qits.system.runner.version=2", "-v", "/var/run/docker.sock:/var/run/docker.sock", "-v",
		"qits-system-runner-state-3f2a9c1e:/var/lib/qits-system-runner", "-v",
		"/sys/fs/cgroup:/qits/host-cgroup:ro"}
	tail := []string{"--mount", "type=volume,source=x,target=/x", "r/i:2"}
	kvmOnly := cat(head, []string{"--device", "/dev/kvm"}, tail)
	both := cat(head, []string{"--device", "/dev/kmsg:/dev/kmsg:r", "--cap-add", "SYSLOG", "--device", "/dev/kvm"}, tail)
	plain := cat(head, tail)
	s := func(kernelLog, kvm bool) Successor {
		x := succ("2", "r/i:2")
		x.NodeGivesKernelLog, x.NodeGivesKVM = kernelLog, kvm
		return x
	}
	equal(t, plain, get(RunSuccessor(a, s(false, false), without)))
	equal(t, kvmOnly, get(RunSuccessor(a, s(false, true), without)), "the probe said the node can")
	equal(t, kvmOnly, get(RunSuccessor(a, s(false, false), withKVM)), "the running container has it")
	equal(t, both, get(RunSuccessor(a, s(true, true), withBoth)), "once each, kvm after the kernel log")
	equal(t, both, get(RunSuccessor(a, s(true, true), without)))
	equal(t, both[3:], get(CreateSuccessor(a, s(true, true), without))[2:])
}

func TestTheKvmProbeRunsTheImagesVersionProbeWithTheDevice(t *testing.T) {
	equal(t, []string{"docker", "run", "--rm", "--network", "none", "--device", "/dev/kvm", "-e",
		"QITS_SYSTEM_RUNNER_PRINT_VERSION=true", "r/i:2"}, get(KVMProbe(a, "r/i:2")))
	for _, bad := range []string{"", "evil;rm", "-v", "a b"} {
		_, err := KVMProbe(a, bad)
		check(t, err != nil, bad)
	}
}

// qits-2302: a slashed label key, a relabelled bind beside ro, a long mount are carried as they are.
func TestASlashedLabelKeyARelabelledBindAndALongMountAreCarriedAsTheyAre(t *testing.T) {
	carried := SelfSpec{ID: "i", Image: "sha256:old",
		Env:    map[string]string{"TZ": "Europe/Berlin"},
		Labels: map[string]string{"io.example/owner": "ops", "com.example.note": ""},
		Binds: []string{"/srv/runner-conf:/etc/runner:ro,Z", "qits-system-runner-state-r1:/var/lib/qits-system-runner",
			HostCgroupBind},
		Mounts:  []string{"type=volume,source=cache,target=/cache,readonly"},
		Restart: "on-failure:5", Network: "bridge"}
	equal(t, []string{"docker", "run", "-d", "--name", "qits-system-runner-r1-2", "--restart", "on-failure:5",
		"--label", "com.example.note=", "--label", "io.example/owner=ops", "--label",
		"qits.system.runner.process=r1", "--label", "qits.system.runner.version=2", "-v",
		"/srv/runner-conf:/etc/runner:ro,Z", "-v", "qits-system-runner-state-r1:/var/lib/qits-system-runner",
		"-v", "/sys/fs/cgroup:/qits/host-cgroup:ro", "--mount",
		"type=volume,source=cache,target=/cache,readonly", "-e", "TZ=Europe/Berlin", "r/i:2"},
		get(RunSuccessor(a, succ("2", "r/i:2"), carried)))
}

// The toolkit's own belts run first, so a refusal names the toolkit's words.
func TestTheToolkitsBeltsRefuseBeforeTheLibrarySeesAValue(t *testing.T) {
	_, err := RunSuccessor(a, succ("2", "r/i:2"), self(map[string]string{"bad key": "v"}))
	equal(t, "invalid label key: 'bad key'", err.Error())
	_, err = RunDecommissioner(a, "r1", "-x", "", nil)
	equal(t, "invalid image: '-x'", err.Error())
	_, err = State(a, "-f")
	equal(t, "invalid container id: '-f'", err.Error())
	_, err = RunSuccessor(a, succ("2", "r/i:2"), SelfSpec{Env: map[string]string{"K": "a\nb"}, Restart: "no"})
	equal(t, "invalid environment value: it spans lines", err.Error())
}

func TestAVersionOutsideItsCharsetNamesNoContainer(t *testing.T) {
	_, err := ContainerName("r1", "2;rm -rf /")
	check(t, err != nil)
	_, err = ContainerName("r1", "")
	check(t, err != nil)
	equal(t, "qits-system-runner-abcdefgh-1.2", get(ContainerName("abcdefghijk", "1.2")))
}

func TestTheSelfUpdateReadsAreWholeDocumentsAndOneLineAnswers(t *testing.T) {
	equal(t, []string{"docker", "inspect", "0123456789ab"}, get(InspectSelf(a, "0123456789ab")))
	equal(t, []string{"docker", "image", "inspect", "sha256:old"}, get(ImageConfig(a, "sha256:old")))
	equal(t, []string{"docker", "image", "inspect", "--format", "{{json .RepoDigests}}", "r/i:2"},
		get(RepoDigests(a, "r/i:2")))
	equal(t, []string{"docker", "inspect", "--format", "{{.State.Status}}", "abc"}, get(State(a, "abc")))
	equal(t, []string{"docker", "update", "--restart=no", "abc"}, get(NoRestart(a, "abc")))
	equal(t, []string{"docker", "--config", "/tmp/login", "pull", "r/i:2"}, get(Pull(a, "/tmp/login", "r/i:2")))
	equal(t, []string{"docker", "pull", "r/i:2"}, get(Pull(a, "", "r/i:2")))
	equal(t, []string{"docker", "ps", "-a", "--format",
		`{{.ID}}|{{.Label "qits.system.runner.version"}}|{{.State}}|{{.Image}}`,
		"--filter", "label=qits.system.runner.process=r1"}, get(PsProcess(a, "r1")))
	equal(t, []string{"docker", "rm", "-f", "qits-system-runner-r1-2026.1.2"}, get(Rm(a, "qits-system-runner-r1-2026.1.2")),
		"a successor's derived name, dots and all")
	_, err := InspectSelf(a, "-f")
	check(t, err != nil)
	_, err = NoRestart(a, "--all")
	check(t, err != nil)
}

func TestTheDecommissionHelperIsTheRunnersOwnImageInHelperModeWithTheSocketAndNothingElse(t *testing.T) {
	id := "c4374992-0000-4000-8000-000000000000"
	equal(t, []string{"docker", "run", "-d", "--name", "qits-system-runner-c4374992-decommission",
		"--network", "none", "--label", "qits.system.runner.decommission=" + id,
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"-e", "QITS_SYSTEM_RUNNER_DECOMMISSION=" + id,
		"-e", "QITS_SYSTEM_RUNNER_DECOMMISSION_VOLUME=qits-system-runner-state-c4374992",
		"sha256:0123abcd"},
		get(RunDecommissioner(a, id, "sha256:0123abcd", "qits-system-runner-state-c4374992", nil)))
	noVolume := get(RunDecommissioner(a, "r1", "sha256:0123abcd", "", nil))
	for _, el := range noVolume {
		check(t, !strings.Contains(el, "VOLUME"), noVolume)
		check(t, !strings.HasPrefix(el, "qits.system.runner.process") && !strings.HasPrefix(el, "qits.system.runner="),
			"a helper carrying a label it removes by would remove itself mid-job")
	}
	check(t, !contains(noVolume, "--rm"), "the helper removes itself only once it succeeded")
	equal(t, []string{"docker", "volume", "rm", "qits-system-runner-state-r1"}, get(VolumeRm(a, "qits-system-runner-state-r1")))
	_, err := VolumeRm(a, "-f")
	check(t, err != nil)
	_, err = RunDecommissioner(a, "r1", "sha256:x", "--privileged", nil)
	check(t, err != nil)
}

func TestTheDecommissionHelperCarriesTheDomainsTeardownItemsOnlyWhenThereAreAny(t *testing.T) {
	items := []runner.TeardownItem{
		{Kind: runner.TeardownContainer, Name: "qits-system-runner-builder-r1"},
		{Kind: runner.TeardownNetwork, Name: "qits-system-runner-net-r1"},
	}
	argv := get(RunDecommissioner(a, "r1", "sha256:x", "", items))
	check(t, contains(argv, "QITS_SYSTEM_RUNNER_DECOMMISSION_TEARDOWN=container:qits-system-runner-builder-r1,network:qits-system-runner-net-r1"), argv)
	equal(t, items, get(DecodeTeardown("container:qits-system-runner-builder-r1,network:qits-system-runner-net-r1")))
	for _, el := range get(RunDecommissioner(a, "r1", "sha256:x", "", nil)) {
		check(t, !strings.Contains(el, "TEARDOWN"))
	}
	_, err := DecodeTeardown("image:x")
	check(t, err != nil)
	_, err = DecodeTeardown("x")
	check(t, err != nil)
	equal(t, 0, len(get(DecodeTeardown("  "))))
}

func TestANamedRemovalOutsideTheRunnersPrefixIsRefusedAtTheArgv(t *testing.T) {
	equal(t, []string{"docker", "rm", "-f", "qits-system-runner-builder-r1"},
		get(Teardown(a, runner.TeardownItem{Kind: runner.TeardownContainer, Name: "qits-system-runner-builder-r1"})))
	equal(t, []string{"docker", "network", "rm", "qits-system-runner-net-r1"},
		get(Teardown(a, runner.TeardownItem{Kind: runner.TeardownNetwork, Name: "qits-system-runner-net-r1"})))
	for _, kind := range []runner.TeardownKind{runner.TeardownContainer, runner.TeardownVolume, runner.TeardownNetwork} {
		_, err := Teardown(a, runner.TeardownItem{Kind: kind, Name: "qits-ci-runner-buildkitd"})
		check(t, err != nil && strings.Contains(err.Error(), "qits-system-runner-"), err)
	}
	_, err := VolumeRm(a, "qits-buildkitd-state")
	check(t, err != nil)
	_, err = VolumeRm(a, "qits-system-runnerx-state")
	check(t, err != nil, "the prefix is a whole segment, not a substring")
}

// Every argv built here: none prunes, none touches system, none filters by
// name, only the two probes self-remove.
func TestNoArgvBuiltHereContainsPruneMinusAOrSystemPrune(t *testing.T) {
	s := self(map[string]string{"k": "v"})
	every := map[string][]string{
		"inspectSelf":     get(InspectSelf(a, "c1")),
		"imageConfig":     get(ImageConfig(a, "sha256:old")),
		"repoDigests":     get(RepoDigests(a, "r/i:2")),
		"state":           get(State(a, "c1")),
		"pull":            get(Pull(a, "/tmp/x", "r/i:2")),
		"noRestart":       get(NoRestart(a, "c1")),
		"rm":              get(Rm(a, "c1")),
		"psProcess":       get(PsProcess(a, "r1")),
		"runSuccessor":    get(RunSuccessor(a, succ("2", "r/i:2"), s)),
		"createSuccessor": get(CreateSuccessor(a, succ("2", "r/i:2"), s)),
		"joinSuccessor":   get(JoinSuccessor(a, "qits-private", "c1")),
		"startSuccessor":  get(StartSuccessor(a, "c1")),
		"kernelLogProbe":  get(KernelLogProbe(a, "r/i:2")),
		"kvmProbe":        get(KVMProbe(a, "r/i:2")),
		"runDecommissioner": get(RunDecommissioner(a, "r1", "sha256:old", "qits-system-runner-state-r1",
			[]runner.TeardownItem{{Kind: runner.TeardownVolume, Name: "qits-system-runner-x-r1"}})),
		"volumeRm": get(VolumeRm(a, "qits-system-runner-state-r1")),
		"teardown": get(Teardown(a, runner.TeardownItem{Kind: runner.TeardownNetwork, Name: "qits-system-runner-n-r1"})),
	}
	for verb, argv := range every {
		check(t, !contains(argv, "prune") && !contains(argv, "system"), verb, argv)
		equal(t, verb == "kernelLogProbe" || verb == "kvmProbe", contains(argv, "--rm"), verb, argv)
		for _, el := range argv {
			check(t, !strings.HasPrefix(el, "name="), verb, argv)
		}
	}
}

func cat(parts ...[]string) []string {
	var out []string
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

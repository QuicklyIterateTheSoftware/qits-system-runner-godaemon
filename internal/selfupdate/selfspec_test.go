package selfupdate

import (
	"testing"
)

// What a successor inherits from docker inspect of the running container: the
// whole document, one element per id. Ported from the toolkit's SelfSpecTest
// (spelled for the system identity) and SelfContainerTest's Same.

const specImage = `[{"Id":"sha256:old","Config":{"Env":["PATH=/usr/bin","DOCKER_VERSION=29.8.1"],
 "Labels":{"org.opencontainers.image.version":"29.8.1"}}}]`

func parse(t *testing.T, container string) SelfSpec {
	t.Helper()
	return get(ParseSelfSpec(container, specImage))
}

// A container started with -v binds only has no HostConfig.Mounts key at all.
func TestAContainerWithBindsOnlyAndNoMountsKeyAtAllParsesToNoMounts(t *testing.T) {
	spec := parse(t, `[{"Id":"abc123","Image":"sha256:old","Name":"/qits-system-runner-r1-2026.928.133438",
	 "Config":{"Env":["PATH=/usr/bin","DOCKER_VERSION=29.8.1","QITS_SYSTEM_RUNNER_ID=r1"],
	           "Labels":{"org.opencontainers.image.version":"29.8.1","qits.system.runner.process":"r1"}},
	 "HostConfig":{"Binds":["/var/run/docker.sock:/var/run/docker.sock","qits-system-runner-state-r1:/var/lib/qits-system-runner"],
	                "RestartPolicy":{"Name":"unless-stopped","MaximumRetryCount":0},"NetworkMode":"default"}}]`)
	equal(t, map[string]string{"QITS_SYSTEM_RUNNER_ID": "r1"}, spec.Env)
	equal(t, map[string]string{"qits.system.runner.process": "r1"}, spec.Labels)
	equal(t, []string{"/var/run/docker.sock:/var/run/docker.sock", "qits-system-runner-state-r1:/var/lib/qits-system-runner"}, spec.Binds)
	equal(t, []string{}, spec.Mounts, "an absent HostConfig.Mounts is no mounts, not a refusal")
	equal(t, "unless-stopped", spec.Restart)
	equal(t, "sha256:old", spec.Image)
	equal(t, "abc123", spec.ID)
}

func TestAContainerWithBothBindsAndMountsCarriesBothSpelledTheWayTheCliTakesThem(t *testing.T) {
	spec := parse(t, `[{"Id":"abc","Image":"sha256:old","Config":{"Env":[],"Labels":{}},
	 "HostConfig":{"Binds":["/var/run/docker.sock:/var/run/docker.sock"],
	   "Mounts":[{"Type":"volume","Source":"extra","Target":"/extra","ReadOnly":true},
	             {"Type":"bind","Source":"/srv/ca.pem","Target":"/ca.pem"}],
	   "RestartPolicy":{"Name":"on-failure","MaximumRetryCount":5},"NetworkMode":""}}]`)
	equal(t, []string{"/var/run/docker.sock:/var/run/docker.sock"}, spec.Binds)
	equal(t, []string{"type=volume,source=extra,target=/extra,readonly", "type=bind,source=/srv/ca.pem,target=/ca.pem"}, spec.Mounts)
	equal(t, "on-failure:5", spec.Restart)
}

func TestTheImagesOwnEnvironmentAndLabelsAreNotCarried(t *testing.T) {
	spec := parse(t, `[{"Id":"abc","Image":"sha256:old",
	 "Config":{"Env":["PATH=/usr/bin","DOCKER_VERSION=29.8.1","QITS_SYSTEM_RUNNER_ID=r1","HTTPS_PROXY=http://p:3128"],
	           "Labels":{"org.opencontainers.image.version":"29.8.1","qits.system.runner.process":"r1"}},
	 "HostConfig":{"Binds":["/var/run/docker.sock:/var/run/docker.sock"],
	   "RestartPolicy":{"Name":"unless-stopped","MaximumRetryCount":0},"NetworkMode":"default"}}]`)
	equal(t, map[string]string{"QITS_SYSTEM_RUNNER_ID": "r1", "HTTPS_PROXY": "http://p:3128"}, spec.Env)
	equal(t, map[string]string{"qits.system.runner.process": "r1"}, spec.Labels)
}

func TestAMissingConfigOrHostConfigOrLabelsOrEnvIsHandled(t *testing.T) {
	spec := parse(t, `[{"Id":"abc","Image":"sha256:old"}]`)
	equal(t, map[string]string{}, spec.Env)
	equal(t, map[string]string{}, spec.Labels)
	equal(t, []string{}, spec.Binds)
	equal(t, []string{}, spec.Mounts)
	equal(t, "no", spec.Restart, "docker reports no policy as an empty name")
	equal(t, "", spec.Network)
}

func TestAVariableTheOperatorOverrodeIsCarriedEvenWhenTheImageSetsItToo(t *testing.T) {
	spec := parse(t, `[{"Id":"abc","Image":"sha256:old","Config":{"Env":["PATH=/opt/tools:/usr/bin"]},
	 "HostConfig":{"NetworkMode":"qits-net"}}]`)
	equal(t, map[string]string{"PATH": "/opt/tools:/usr/bin"}, spec.Env)
	equal(t, "no", spec.Restart)
	equal(t, "qits-net", spec.Network)
}

func withDevices(t *testing.T, devices string) SelfSpec {
	return parse(t, `[{"Id":"abc","Image":"sha256:old","Config":{"Env":[],"Labels":{}},`+
		`"HostConfig":{"Binds":[],"NetworkMode":"default"`+devices+`}}]`)
}

// qits-3206: the kernel log read off HostConfig.Devices by its host path, defensively.
func TestTheKernelLogIsReadOffHostConfigDevicesByItsHostPath(t *testing.T) {
	other := `,"Devices":[{"PathOnHost":"/dev/fuse","PathInContainer":"/dev/fuse","CgroupPermissions":"rwm"},"junk",null,{"PathInContainer":"/dev/kmsg"}]`
	kmsg := `,"Devices":[{"PathOnHost":"/dev/fuse","PathInContainer":"/dev/fuse","CgroupPermissions":"rwm"},{"PathOnHost":"/dev/kmsg","PathInContainer":"/dev/kmsg","CgroupPermissions":"r"}]`
	for _, d := range []string{"", `,"Devices":null`, `,"Devices":"/dev/kmsg"`, other} {
		check(t, !withDevices(t, d).KernelLog, d)
	}
	check(t, withDevices(t, kmsg).KernelLog)
	check(t, !get(ParseSelfSpec(`[{"Id":"x"}]`, specImage)).KernelLog, "no HostConfig at all")
}

// qits-2397: kvm by its host path, as the kernel log.
func TestKvmIsReadOffHostConfigDevicesByItsHostPath(t *testing.T) {
	kmsgOnly := `,"Devices":[{"PathOnHost":"/dev/kmsg","PathInContainer":"/dev/kmsg","CgroupPermissions":"r"},{"PathInContainer":"/dev/kvm"}]`
	kvm := `,"Devices":[{"PathOnHost":"/dev/kvm","PathInContainer":"/dev/kvm","CgroupPermissions":"rwm"}]`
	both := `,"Devices":[{"PathOnHost":"/dev/kmsg","PathInContainer":"/dev/kmsg","CgroupPermissions":"r"},{"PathOnHost":"/dev/kvm","PathInContainer":"/dev/kvm","CgroupPermissions":"rwm"}]`
	for _, d := range []string{"", `,"Devices":null`, `,"Devices":"/dev/kvm"`, kmsgOnly} {
		check(t, !withDevices(t, d).KVM, d)
	}
	check(t, withDevices(t, kmsgOnly).KernelLog)
	check(t, withDevices(t, kvm).KVM && !withDevices(t, kvm).KernelLog)
	check(t, withDevices(t, both).KVM && withDevices(t, both).KernelLog)
}

func TestAnAnswerThatIsNotJsonOrAnEmptyArrayIsRefused(t *testing.T) {
	_, err := ParseSelfSpec("Error: No such object", specImage)
	check(t, err != nil)
	_, err = ParseSelfSpec("[]", specImage)
	check(t, err != nil)
	_, err = ParseSelfSpec(`[{"Id":"x"}]`, "[]")
	check(t, err != nil)
}

func TestTheImageIdIsReadFromTheContainerAnswerAloneBeforeTheImageAnswerExists(t *testing.T) {
	equal(t, "sha256:old", get(ImageIDOf(`[{"Id":"abc","Image":"sha256:old"}]`)))
}

const fullID = "137a7ce88caaea8690032dd0fdf96f0905ae2ed8fb03a7914d62b79deb58faa8"

// SelfContainerTest.aShortAndAFullIdOfOneContainerAreTheSame (the detection
// itself is housekeeping's SelfFrom, tested there).
func TestAShortAndAFullIdOfOneContainerAreTheSame(t *testing.T) {
	check(t, Same(fullID, "137a7ce88caa"))
	check(t, Same("137a7ce88caa", fullID))
	check(t, !Same(fullID, "aaaaaaaaaaaa"))
	check(t, !Same("", fullID))
}

func TestTheStateVolumeIsReadFromTheMountAtTheStateDirectory(t *testing.T) {
	state := "/var/lib/qits-system-runner"
	equal(t, "my-state", get(StateVolume(`[{"Mounts":[{"Type":"bind","Source":"/var/run/docker.sock","Destination":"/var/run/docker.sock"},
	  {"Type":"volume","Name":"my-state","Destination":"`+state+`"}]}]`, state)))
	equal(t, "qits-system-runner-state-r1", get(StateVolume(`[{"HostConfig":{"Binds":["/var/run/docker.sock:/var/run/docker.sock","qits-system-runner-state-r1:`+state+`"]}}]`, state)))
	equal(t, "", get(StateVolume(`[{"HostConfig":{"Binds":["/srv/runner:`+state+`"]}}]`, state)),
		"a host directory is the operator's, never the runner's to delete")
	equal(t, "declared-state", get(StateVolume(`[{"HostConfig":{"Mounts":[{"Type":"volume","Source":"declared-state","Target":"`+state+`"}]}}]`, state)))
	equal(t, "", get(StateVolume(`[{}]`, state)))
}

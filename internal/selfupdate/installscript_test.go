package selfupdate

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The install script's docker run is the container contract a runner rolls
// itself over into. Ported from qits-system-runner-daemon's
// SystemInstallScriptTest and the toolkit's InstallScriptContractTest: the
// template qits-system-goservice serves (internal/runner/runner-install.sh.tmpl,
// rendered as its install.go renders it) runs against a stub docker, and the
// container it starts is compared element for element with RunSuccessor's for
// the same container read back through docker inspect. The runner itself
// renders no install script, so this is the only part of InstallScript it
// needs. The template is a copy, testdata/runner-install.sh.tmpl, so the
// release build (a lone clone of this repository) runs these tests too;
// TestTheInstallTemplateCopyIsQitsSystemsOwn compares the copy with
// qits-system-goservice's wherever that repository is checked out beside this one.

const (
	installID    = "3f2a9c1e-0000-4000-8000-000000000001"
	installID8   = "3f2a9c1e"
	installVer   = "2026.1222.130709"
	installImage = "registry.qits.example.eu/qits/qits-system-runner-go:" + installVer
)

// The blocks qits-system-goservice's install.go renders for {{KERNEL_LOG}} and
// {{KVM}}, byte for byte (InstallScript.KERNEL_LOG_BLOCK / KVM_BLOCK).
const (
	kernelLogBlock = "\n" +
		"  # This kind reads the node's kernel log, where the node has one: docker run --device fails\n" +
		"  # outright on a host without it, and a runner start must not.\n" +
		"  if [ -c /dev/kmsg ]; then\n" +
		"    set -- \"$@\" --device /dev/kmsg:/dev/kmsg:r --cap-add SYSLOG\n" +
		"  fi\n" +
		"  set -- \"$@\" \\\n"
	kvmBlock = "\n" +
		"  # This kind hands /dev/kvm on to its leases, where the node has one: docker run --device\n" +
		"  # fails outright on a host without it, and a runner start must not.\n" +
		"  if [ -c /dev/kvm ]; then\n" +
		"    set -- \"$@\" --device /dev/kvm\n" +
		"  fi\n" +
		"  set -- \"$@\" \\\n"
)

// stub is a docker that records every argv, one line each, and answers ps
// with a container per label: the runner's own for the process label, a LEASE
// container for the owner label, so a script that selected by the latter
// would be seen removing it.
const stub = `printf 'docker %s\n' "$*" >> "$W/calls.log"
if [ "$1" = "--config" ]; then shift 2; fi
case "$1" in
  login) cat > /dev/null ;;
  ps)
    for a in "$@"; do
      case "$a" in
        "label=qits.system.runner.process=$ID") echo runnercontainer1 ;;
        "label=qits.system.runner=$ID") echo leasecontainer1 ;;
      esac
    done
    ;;
  run)
    if [ "$2" = "-d" ]; then
      : > "$W/run-argv"
      for a in "$@"; do printf '%s\n' "$a" >> "$W/run-argv"; done
      echo 4f6c1e0b2a9d
    fi
    ;;
esac
exit 0
`

// templateCopy is this repository's copy of qits-system-goservice's
// internal/runner/runner-install.sh.tmpl.
const templateCopy = "testdata/runner-install.sh.tmpl"

// templateOrigin is qits-system-goservice's template, where that repository is
// checked out beside this one (a workspace; not the release build).
var templateOrigin = filepath.Join("..", "..", "..", "qits-system-goservice", "internal", "runner", "runner-install.sh.tmpl")

func template(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(templateCopy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Fatal("the install script runs under sh, which is not here")
	}
	return string(b)
}

// TestTheInstallTemplateCopyIsQitsSystemsOwn keeps the copy honest: where
// qits-system-goservice is checked out beside this repository, its template
// must be byte for byte the copy. Refresh it with
// cp ../qits-system-goservice/internal/runner/runner-install.sh.tmpl internal/selfupdate/testdata/
func TestTheInstallTemplateCopyIsQitsSystemsOwn(t *testing.T) {
	origin, err := os.ReadFile(templateOrigin)
	if errors.Is(err, fs.ErrNotExist) {
		t.Log("qits-system-goservice is not beside this repository; the copy is compared where it is")
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	copied, err := os.ReadFile(templateCopy)
	if err != nil {
		t.Fatal(err)
	}
	if string(origin) != string(copied) {
		t.Fatalf("%s differs from qits-system-goservice's %s: refresh the copy", templateCopy, templateOrigin)
	}
}

// render is install.go's rendering for the system identity, with the host's
// device tests answered by the suite, never by this machine.
func render(t *testing.T, kmsg, kvm bool) string {
	out := template(t)
	answer := func(b bool) string {
		if b {
			return "true"
		}
		return "false"
	}
	for k, v := range map[string]string{
		"IMAGE": installImage, "ENV_PREFIX": "QITS_SYSTEM_RUNNER_", "NAME_PREFIX": "qits-system-runner",
		"LABEL_ROOT": "qits.system.runner", "STATE_DIR": "/var/lib/qits-system-runner",
		"PAGE": "the System UI's Targets page", "NETWORK_ACCESS_URL": "",
		"TUNING":      "QITS_SYSTEM_RUNNER_DOCKER_TIMEOUT QITS_SYSTEM_RUNNER_CREDENTIAL_VOLUME",
		"HOST_CGROUP": "    -v " + HostCgroupBind + " \\\n",
		"KERNEL_LOG":  strings.ReplaceAll(kernelLogBlock, "[ -c /dev/kmsg ]", answer(kmsg)),
		"KVM":         strings.ReplaceAll(kvmBlock, "[ -c /dev/kvm ]", answer(kvm)),
	} {
		marker := "{{" + k + "}}"
		check(t, strings.Contains(out, marker), "the template has no "+marker)
		out = strings.ReplaceAll(out, marker, v)
	}
	check(t, !strings.Contains(out, "{{"), "a placeholder nothing fills")
	return out
}

// install runs the rendered script against the stub; the run's argv and every call.
func install(t *testing.T, script string, extra map[string]string) ([]string, []string) {
	t.Helper()
	work := t.TempDir()
	stubs := filepath.Join(work, "stubs")
	check(t, os.MkdirAll(stubs, 0o755) == nil)
	check(t, os.WriteFile(filepath.Join(stubs, "docker"),
		[]byte("#!/bin/sh\nW='"+work+"'\nID='"+installID+"'\n"+stub), 0o755) == nil)
	cmd := exec.Command("sh")
	cmd.Stdin = strings.NewReader(script)
	cmd.Env = []string{"PATH=" + stubs + ":/usr/bin:/bin", "HOME=" + work,
		"QITS_SYSTEM_RUNNER_URL=https://system.qits.example.eu", "QITS_SYSTEM_RUNNER_ID=" + installID,
		"QITS_SYSTEM_RUNNER_REGISTRATION_TOKEN=qits_tok_FIXTURE", "QITS_SYSTEM_RUNNER_SLOTS=2"}
	for k, v := range extra {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	calls, _ := os.ReadFile(filepath.Join(work, "calls.log"))
	check(t, err == nil, string(out), string(calls))
	run, _ := os.ReadFile(filepath.Join(work, "run-argv"))
	return strings.Split(strings.TrimRight(string(run), "\n"), "\n"), strings.Split(strings.TrimRight(string(calls), "\n"), "\n")
}

// inspected is the container the install started, as docker inspect answers for it.
func inspected(devices string) string {
	name := "qits-system-runner-" + installID8 + "-" + installVer
	volume := "qits-system-runner-state-" + installID8
	return `[{"Id": "4f6c1e0b2a9d0000000000000000000000000000000000000000000000000000",
	  "Name": "/` + name + `", "Image": "sha256:fixture",
	  "Config": {"Image": "` + installImage + `",
	    "Env": ["QITS_SYSTEM_RUNNER_URL=https://system.qits.example.eu",
	            "QITS_SYSTEM_RUNNER_ID=` + installID + `",
	            "QITS_SYSTEM_RUNNER_SLOTS=2",
	            "QITS_SYSTEM_RUNNER_REGISTRATION_TOKEN=qits_tok_SPENT",
	            "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"],
	    "Labels": {"qits.system.runner.process": "` + installID + `",
	               "qits.system.runner.version": "` + installVer + `"}},
	  "HostConfig": {"Binds": ["/var/run/docker.sock:/var/run/docker.sock",
	                           "` + volume + `:/var/lib/qits-system-runner",
	                           "/sys/fs/cgroup:/qits/host-cgroup:ro"],
	                 ` + devices + `
	                 "NetworkMode": "bridge",
	                 "RestartPolicy": {"Name": "unless-stopped", "MaximumRetryCount": 0}}}]`
}

const fixtureImage = `[{"Id": "sha256:fixture", "Config": {"Env":
  ["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"]}}]`

// expected is the successor's run without the binary, plus the token by name
// before the image: the one element a successor never carries.
func expected(t *testing.T, spec SelfSpec) []string {
	successor := get(RunSuccessor(a, Successor{RunnerID: installID, Version: installVer, Image: installImage}, spec))
	out := append([]string(nil), successor[1:len(successor)-1]...)
	return append(out, "-e", "QITS_SYSTEM_RUNNER_REGISTRATION_TOKEN", successor[len(successor)-1])
}

func TestAFirstInstallStartsExactlyTheContainerASuccessorWouldBe(t *testing.T) {
	run, _ := install(t, render(t, false, false), nil)
	spec := get(ParseSelfSpec(inspected(""), fixtureImage))
	equal(t, expected(t, spec), run, "the install and a successor differ")
	equal(t, []string{"run", "-d", "--name", "qits-system-runner-" + installID8 + "-" + installVer, "--restart", "unless-stopped"}, run[:6])
}

// qits-3206/qits-2397: on a host with /dev/kmsg and /dev/kvm the install hands
// both over, exactly as a successor of a container that has them carries on.
func TestOnAHostWithTheKernelLogAndKvmTheInstallHandsThemOverAsASuccessorWould(t *testing.T) {
	run, _ := install(t, render(t, true, true), nil)
	device := -1
	for i, el := range run {
		if el == "--device" {
			device = i
			break
		}
	}
	check(t, device > 0, run)
	equal(t, []string{"--device", "/dev/kmsg:/dev/kmsg:r", "--cap-add", "SYSLOG", "--device", "/dev/kvm"}, run[device:device+6])
	equal(t, HostCgroupBind, run[device-1], "right after the cgroup bind")
	spec := get(ParseSelfSpec(inspected(`"Devices": [{"PathOnHost": "/dev/kmsg", "PathInContainer": "/dev/kmsg", "CgroupPermissions": "r"},
	  {"PathOnHost": "/dev/kvm", "PathInContainer": "/dev/kvm", "CgroupPermissions": "rwm"}],`), fixtureImage))
	check(t, spec.KernelLog && spec.KVM, "the running container has the devices")
	equal(t, expected(t, spec), run, "the install and a successor differ")
}

// A re-run never removes a lease container or volume: the only thing the
// script selects is the runner's own process label.
func TestAReRunRemovesOnlyTheRunnersOwnContainerNeverALeaseOrAVolume(t *testing.T) {
	_, calls := install(t, render(t, false, false), nil)
	var listings, removals []string
	for _, c := range calls {
		if strings.HasPrefix(c, "docker ps") {
			listings = append(listings, c)
		}
		if strings.HasPrefix(c, "docker rm") || strings.HasPrefix(c, "docker volume") {
			removals = append(removals, c)
		}
	}
	equal(t, []string{"docker ps -aq --filter label=qits.system.runner.process=" + installID}, listings)
	equal(t, []string{"docker rm -f runnercontainer1"}, removals)
	check(t, contains(calls, "docker run --rm --entrypoint rm -v qits-system-runner-state-"+installID8+
		":/var/lib/qits-system-runner "+installImage+" -f /var/lib/qits-system-runner/client.json"), calls)
}

// The operator's tuning reaches the container, whence a successor's SelfSpec carries it on.
func TestTheTuningReachesTheRunnersContainerAndASuccessorCarriesItOn(t *testing.T) {
	run, _ := install(t, render(t, false, false), map[string]string{"QITS_SYSTEM_RUNNER_CREDENTIAL_VOLUME": "qits_shared_dot_claude"})
	at := -1
	for i, el := range run {
		if el == "QITS_SYSTEM_RUNNER_CREDENTIAL_VOLUME=qits_shared_dot_claude" {
			at = i
		}
	}
	check(t, at > 0 && run[at-1] == "-e", run)
	spec := get(ParseSelfSpec(strings.Replace(inspected(""), `"QITS_SYSTEM_RUNNER_SLOTS=2",`,
		`"QITS_SYSTEM_RUNNER_SLOTS=2", "QITS_SYSTEM_RUNNER_CREDENTIAL_VOLUME=qits_shared_dot_claude",`, 1), fixtureImage))
	successor := get(RunSuccessor(a, Successor{RunnerID: installID, Version: "2026.1222.130710", Image: installImage}, spec))
	check(t, contains(successor, "QITS_SYSTEM_RUNNER_CREDENTIAL_VOLUME=qits_shared_dot_claude"), successor)
}

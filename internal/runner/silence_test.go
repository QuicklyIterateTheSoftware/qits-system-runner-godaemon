package runner

import (
	"context"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// What of docker's words is no answer (qits-4383). Java: DockerSilenceTest.
func TestNoAnswerIsToldFromOne(t *testing.T) {
	for _, silent := range []string{
		"docker run --rm did not answer within 120s",
		"could not run docker: interrupted",
		"docker: Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the" +
			" docker daemon running?.\nSee 'docker run --help'.",
		"failed to connect to the docker API at unix:///var/run/docker.sock; check if the path" +
			" is correct and if the daemon is running",
		"error during connect: Post \"http://%2Fvar%2Frun%2Fdocker.sock/v1.47/x\": EOF",
	} {
		if !DockerSilent("the build plane is not up: " + silent) {
			t.Error("silent:", silent)
		}
		if !DockerUnsettled(silent) {
			t.Error("unsettled:", silent)
		}
	}
	for _, busy := range []string{
		"Error response from daemon: removal of container c1 is already in progress",
		"Conflict. The container name \"/x\" is already in use by container \"c1\".",
		"Error response from daemon: failed to create task for container: failed to create shim" +
			" task: context deadline exceeded: unknown",
		"Error response from daemon: rpc error: code = DeadlineExceeded desc = context deadline" +
			" exceeded",
		"Error response from daemon: context deadline exceeded",
		"connection error: desc = \"transport: Error while dialing: dial unix" +
			" /run/containerd/containerd.sock: connect: connection refused\"",
		"Error response from daemon: container is marked for removal and cannot be started",
		"Error response from daemon: No such container: x",
		"cannot remove container \"x\": could not kill container: tried to kill container, but" +
			" did not receive an exit event",
	} {
		if DockerSilent(busy) {
			t.Error("not silent:", busy)
		}
		if !DockerUnsettled(busy) {
			t.Error("unsettled:", busy)
		}
	}
	for _, answer := range []string{
		"",
		"Error response from daemon: manifest unknown",
		"Error response from daemon: all pools are in use",
		"Error response from daemon: Get \"https://r/v2/\": context deadline exceeded",
		"failed to create task for container: failed to create shim task: OCI runtime create" +
			" failed: exec: \"x\": executable file not found in $PATH: unknown",
		"Bind for 0.0.0.0:80 failed: port is already allocated",
		"docker could not run x: invalid mount config",
	} {
		if DockerUnsettled(answer) {
			t.Error("an answer:", answer)
		}
	}
}

func TestADockerThatDoesNotStartIsNoAnswer(t *testing.T) {
	d := NewDocker(settings.Settings{DockerBinary: "/nowhere/docker", DockerTimeout: 5 * time.Second})
	r := d.Run(context.Background(), []string{"/nowhere/docker", "ps"})
	if r.OK() || !DockerSilent(r.Detail()) {
		t.Fatalf("%+v", r)
	}
}

func TestADeadlineThatPassedIsNoAnswer(t *testing.T) {
	d := NewFakeDocker("docker", 7*time.Second, func(context.Context, []string, time.Duration) docker.Separated {
		return docker.Separated{TimedOut: true, ExitCode: -1}
	})
	r := d.Run(context.Background(), []string{"docker", "volume", "create", "x"})
	if r.Detail() != "docker volume create did not answer within 7s" || !DockerSilent(r.Detail()) {
		t.Fatal(r.Detail())
	}
}

func TestADriversFailureWithoutWordsIsADeadline(t *testing.T) {
	deadline := 7 * time.Second
	timedOut := Worded(docker.OpResult{OK: false, Detail: ""}, "rm", deadline)
	if timedOut.OK || timedOut.Detail != "docker rm did not answer within 7s" || !DockerSilent(timedOut.Detail) {
		t.Fatalf("%+v", timedOut)
	}
	refused := docker.OpResult{OK: false, Detail: "No such container: x"}
	if Worded(refused, "rm", deadline) != refused {
		t.Fatal("an answer was reworded")
	}
	ok := docker.OpResult{OK: true}
	if Worded(ok, "rm", deadline) != ok {
		t.Fatal("a success was reworded")
	}
}

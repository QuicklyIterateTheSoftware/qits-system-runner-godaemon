package runner

import "testing"

// Review finding 12: only the join's deadline is docker's silence; its other refusals are answers.
func TestAJoinOfTheOverlayThatFailsOtherwiseIsAnAnswer(t *testing.T) {
	if DockerUnsettled("Error response from daemon: attaching to network failed, make sure your network options are correct and check manager logs: network qits-private not found") {
		t.Fatal("a missing network is docker's answer")
	}
	if !DockerUnsettled("docker could not run qits-system-runner-lease-x-r1 and join it to qits-private: Error response from daemon: attaching to network failed, make sure your network options are correct and check manager logs: context deadline exceeded") {
		t.Fatal("as the launcher words it")
	}
}

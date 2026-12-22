package runner

import "testing"

func TestRvASlowOverlayJoinIsUnsettled(t *testing.T) {
	if !DockerUnsettled("Error response from daemon: attaching to network failed, make sure your network options are correct and check manager logs: context deadline exceeded") {
		t.Fatal("a slow join of qits-private fails the lease at once")
	}
}

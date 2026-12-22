package leases

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// LeaseNetworkTest's port: its derived name, made only when a read-only look
// says it is absent, "already exists" as made, and a failed create or a docker
// that cannot say failing with docker's words.

func network(t *testing.T) (*fakedocker.Fake, *Network) {
	f := fakedocker.New()
	n, err := NewNetwork(target, f.Docker(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return f, n
}

func TestItsNameIsTheTargetsOwnAndItsTeardownANetwork(t *testing.T) {
	_, n := network(t)
	eq(t, leaseNet, n.Name())
	name, _ := NetworkName("1a2b3c4d-5e6f-4a1b-8c2d-3e4f5a6b7c8d")
	eq(t, "qits-system-runner-leases-1a2b3c4d", name)
	eq(t, runner.TeardownItem{Kind: runner.TeardownNetwork, Name: leaseNet}, n.Teardown())
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("%08x-%04x-4%03x-8%03x-%012x", rand.Uint32(), rand.Uint32()&0xffff, rand.Uint32()&0xfff,
			rand.Uint32()&0xfff, rand.Uint64()&0xffffffffffff)
		name, err := NetworkName(id)
		if err != nil || !strings.HasPrefix(name, identity.NamePrefix+"-") || platformNames[name] {
			t.Fatalf("%s %v", name, err)
		}
	}
}

func TestAnAbsentNetworkIsCreatedAsAnOwnerLabelledBridgeWithoutInterContainerTraffic(t *testing.T) {
	f, n := network(t)
	f.AnswerFor("network-inspect", leaseNet, 1, "", "Error: No such network: "+leaseNet)
	eq(t, "", n.Ensure(context.Background()))
	eq(t, [][]string{{"network", "inspect", "--format", "{{.Driver}}", leaseNet},
		{"network", "create", "--driver", "bridge", "--label", "qits.system.runner=r1",
			"--opt", "com.docker.network.bridge.enable_icc=false", leaseNet}}, f.Calls())
}

func TestAPresentNetworkIsLeftAlone(t *testing.T) {
	f, n := network(t)
	f.AnswerFor("network-inspect", leaseNet, 0, "bridge\n", "")
	eq(t, "", n.Ensure(context.Background()))
	eq(t, [][]string{{"network", "inspect", "--format", "{{.Driver}}", leaseNet}}, f.Calls())
}

func TestAlreadyExistsCountsAsCreated(t *testing.T) {
	f, n := network(t)
	f.AnswerFor("network-inspect", leaseNet, 1, "", "Error: No such network: "+leaseNet)
	f.AnswerFor("network-create", leaseNet, 1, "", "Error response from daemon: network with name "+leaseNet+" already exists")
	eq(t, "", n.Ensure(context.Background()))
}

func TestAFailedCreateFailsWithDockersWords(t *testing.T) {
	f, n := network(t)
	f.AnswerFor("network-inspect", leaseNet, 1, "", "Error: No such network: "+leaseNet)
	f.AnswerFor("network-create", leaseNet, 1, "", "Error response from daemon: all pools are in use")
	why := n.Ensure(context.Background())
	if !strings.Contains(why, "could not create the lease network "+leaseNet) || !strings.Contains(why, "all pools are in use") {
		t.Fatal(why)
	}
}

func TestADockerThatCannotSayFailsWithItsWordsAndCreatesNothing(t *testing.T) {
	f, n := network(t)
	f.AnswerFor("network-inspect", leaseNet, 1, "", "Cannot connect to the Docker daemon at unix:///x")
	why := n.Ensure(context.Background())
	if !strings.Contains(why, "docker could not say whether "+leaseNet+" exists") || !strings.Contains(why, "Cannot connect to the Docker daemon") {
		t.Fatal(why)
	}
	if len(f.Calls()) != 1 {
		t.Fatal(f.Calls())
	}
}

func TestATimedOutInspectIsNoAbsentNetwork(t *testing.T) {
	f, n := network(t)
	f.Hang("network-inspect", time.Minute)
	n.docker.Deadline = 50 * time.Millisecond
	if why := n.Ensure(context.Background()); !strings.Contains(why, "docker could not say whether") {
		t.Fatal(why)
	}
	if len(f.Calls()) != 1 {
		t.Fatal(f.Calls())
	}
}

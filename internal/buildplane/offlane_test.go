package buildplane_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/buildplane"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// offlaneWithin fails when fn does not return within d.
func offlaneWithin(t *testing.T, what string, d time.Duration, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s waited for the builder's start", what)
	}
}

// A builder whose start hangs holds up nothing but the image build lease that
// needs it: the Ack's replan, the leases' port, the check and the teardown answer at once.
func TestASlowBuilderStartBlocksNoOtherCallOfThePlane(t *testing.T) {
	fake := fakedocker.New()
	fake.AnswerFor("network-inspect", "qits-system-runner-build-r1", 0, "bridge\n", "")
	fake.AnswerFor("inspect", "qits-system-runner-buildkitd-r1", 1, "", "Error: No such object")
	fake.Hang("run", 20*time.Second)
	env := runner.Env{Settings: settings.Settings{RunnerID: "r1", Slots: 1}, Runner: settings.Runner{
		Buildkit: settings.Buildkit{Image: settings.DefaultBuildkitImage}}, Docker: fake.Docker(30 * time.Second),
		Log: slog.New(slog.DiscardHandler)}
	a, err := buildplane.New(env, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ensured := make(chan string, 1)
	go func() { ensured <- a.EnsureBuilder(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for len(fake.CallsOf("run")) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(fake.CallsOf("run")) == 0 {
		t.Fatal("the builder's run never started")
	}
	offlaneWithin(t, "OnAck", time.Second, func() { a.OnAck(ctx, protocol.Ack{Slots: 4}) })
	offlaneWithin(t, "RegistryToml", time.Second, func() { _ = a.RegistryToml() })
	offlaneWithin(t, "LeaseNetwork", time.Second, func() { _, _ = a.LeaseNetwork() })
	offlaneWithin(t, "ConnectBuilder", time.Second, func() { _ = a.ConnectBuilder(ctx, "qits-system-runner-lease-l1-r1") })
	offlaneWithin(t, "the buildkit check", time.Second, func() { _ = a.Checks()[0].Run(ctx) })
	offlaneWithin(t, "Teardown", time.Second, func() { _ = a.Teardown() })
	short, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	offlaneWithin(t, "a second EnsureBuilder whose ctx ends", time.Second, func() {
		if why := a.EnsureBuilder(short); why == "" {
			t.Error("a second ensure that gave up reported the builder up")
		}
	})
	cancel()
	select {
	case <-ensured:
	case <-time.After(5 * time.Second):
		t.Fatal("the hanging ensure did not end with its ctx")
	}
}

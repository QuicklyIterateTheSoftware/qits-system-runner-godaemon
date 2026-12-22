package nodemirror_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

func offlaneWithin(t *testing.T, what string, d time.Duration, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s waited for the mirror's convergence", what)
	}
}

func offlaneP(s string) *string { return &s }

// A convergence that hangs on a cold pull of the mirror's image holds up no
// lease: what a lease's create, exec or teardown reads of the mirror answers
// at once, and the newest Ack's configuration is what they read.
func TestASlowMirrorConvergenceBlocksNoLease(t *testing.T) {
	const image = "registry.example/qits/qits-mirror-node:1"
	fake := fakedocker.New()
	fake.Answer("network-inspect", 0, "172.18.0.1 \n", "")
	fake.AnswerFor("inspect", "qits-system-runner-mirror-r1", 1, "", "Error: No such object")
	fake.AnswerFor("image-inspect", image, 1, "", "Error: No such image")
	fake.Hang("pull", 20*time.Second)
	env := runner.Env{Settings: settings.Settings{RunnerID: "r1", StateDir: t.TempDir()},
		Docker: fake.Docker(30 * time.Second), Log: slog.New(slog.DiscardHandler)}
	a, err := nodemirror.New(env, nodemirror.Options{LookEvery: -1,
		HelperImage: func(context.Context) string { return "qits/qits-system-runner:test" },
		Probe:       func(context.Context, string) nodemirror.ProbeAnswer { return nodemirror.ProbeAnswer{OK: true} }})
	if err != nil {
		t.Fatal(err)
	}
	on := protocol.NodeMirror{Git: true, Image: offlaneP(image), ClientID: offlaneP("c"), ClientSecret: offlaneP("s"),
		TokenURL: offlaneP("https://idp.example/token"), GithostURL: offlaneP("https://git.example"),
		EventsURL: offlaneP("https://events.example"), ProjectsURL: offlaneP("https://projects.example")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	converged := make(chan struct{})
	go func() { a.Converge(ctx, protocol.Ack{NodeMirror: &on}); close(converged) }()
	deadline := time.Now().Add(5 * time.Second)
	for len(fake.CallsOf("pull")) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(fake.CallsOf("pull")) == 0 {
		t.Fatal("the mirror's image was never pulled")
	}
	entry := protocol.LeaseEntry{LeaseID: "l1", Repository: &protocol.LeaseRepository{ProjectID: "p", Name: "r"}}
	offlaneWithin(t, "Artifacts", time.Second, func() { _ = a.Artifacts(names.ArtifactsLeaseNetwork) })
	offlaneWithin(t, "ReleaseWaits", time.Second, func() {
		if a.ReleaseWaits() == "" {
			t.Error("a release command did not wait for a mirror that serves nothing yet")
		}
	})
	offlaneWithin(t, "GitWaits", time.Second, func() { _ = a.GitWaits(slots.Release, entry) })
	offlaneWithin(t, "GitObjects", time.Second, func() { _, _ = a.GitObjects(slots.Preparer, entry) })
	offlaneWithin(t, "the nodeMirror check", time.Second, func() { _ = a.Checks()[0].Run(ctx) })
	offlaneWithin(t, "Teardown", time.Second, func() { _ = a.Teardown() })
	// the newest Ack is read at once, though its convergence waits its turn
	go a.Converge(ctx, protocol.Ack{})
	time.Sleep(50 * time.Millisecond)
	offlaneWithin(t, "ReleaseWaits after an Ack that turns the mirror off", time.Second, func() {
		if why := a.ReleaseWaits(); why != "" {
			t.Errorf("a mirror the newest Ack turned off still holds release commands: %s", why)
		}
	})
	cancel()
	select {
	case <-converged:
	case <-time.After(5 * time.Second):
		t.Fatal("the hanging convergence did not end with its ctx")
	}
}

// qits-4386 part 3: the nodeMirror check starts no container: one inspect, nothing else.
func TestTheNodeMirrorCheckStartsNoContainer(t *testing.T) {
	fake := fakedocker.New()
	fake.AnswerFor("inspect", "qits-system-runner-mirror-r1", 0, "0123456789abcdef|running|healthy\n", "")
	env := runner.Env{Settings: settings.Settings{RunnerID: "r1", StateDir: t.TempDir()},
		Docker: fake.Docker(time.Second), Log: slog.New(slog.DiscardHandler)}
	a, err := nodemirror.New(env, nodemirror.Options{LookEvery: -1})
	if err != nil {
		t.Fatal(err)
	}
	on := protocol.NodeMirror{Git: true}
	r := a.Check(context.Background(), &on)
	if !r.OK {
		t.Fatalf("the check is always ok: %+v", r)
	}
	calls := fake.Calls()
	if len(calls) != 1 || calls[0][0] != "inspect" {
		t.Fatalf("the check made other docker calls than one inspect: %v", calls)
	}
}

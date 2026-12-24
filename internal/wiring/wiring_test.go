package wiring

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/buildplane"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// the real leases area offers what housekeeping protects
var _ interface{ ProtectedImages() []string } = (*leases.Domain)(nil)

type protectingLeases struct {
	*leases.Stub
}

func (protectingLeases) ProtectedImages() []string { return []string{"mirror:1", "probe:1"} }

// Housekeeping's host image cleanup keeps what the leases area's old lease
// images' pass keeps: the node mirror's and the sign-in probe's image among
// them. Java: SystemRunnerDomain.protectedImages.
func TestHousekeepingProtectsTheLeasesAreasKeptImages(t *testing.T) {
	opts := housekeepingOptions(protectingLeases{})
	if opts.ProtectedImages == nil {
		t.Fatal("ProtectedImages is not wired")
	}
	if got := opts.ProtectedImages(); !slices.Equal(got, []string{"mirror:1", "probe:1"}) {
		t.Fatalf("protected %v", got)
	}
}

// qits-5199: the mirror and the leases as wired: a new mirror waits for the
// command that runs in a release container, and a new command waits for it.
func TestTheMirrorsReplacementWaitsForTheReleaseCommands(t *testing.T) {
	const lease = "8273c743-e0bb-4d93-90d4-391aa10d9151"
	fake := fakedocker.New()
	fake.Func(func(args []string) (fakedocker.Answer, bool) {
		out := ""
		switch last := args[len(args)-1]; {
		case args[0] == "ps":
			out = "c1|running|" + lease + "\n"
		case args[0] == "inspect" && strings.Contains(last, "mirror"):
			out = "0123456789abcdef|running|healthy\n"
		case args[0] == "inspect":
			out = "c1|running|0|" + lease + "|RELEASE|h|m|false|null|0|net |1073741824\n"
		case args[0] == "exec":
			out = "runs e1\ndone\n"
		case fakedocker.Key(args) == "network-inspect":
			out = "127.0.0.1\n"
		default:
			return fakedocker.Answer{}, false
		}
		return fakedocker.Answer{Out: out}, true
	})
	env := runner.Env{Settings: settings.Settings{RunnerID: "r1", StateDir: t.TempDir(), Slots: 1},
		Docker: fake.Docker(time.Second), Log: slog.New(slog.DiscardHandler)}
	nm := newNodeMirror(env, buildplane.NewStub(env), nil)
	defer nm.Stop()
	l := newLeases(env, nm)
	defer l.Close()
	useCommands(nm, l)

	word := func(s string) *string { return &s }
	nm.Converge(t.Context(), protocol.Ack{NodeMirror: &protocol.NodeMirror{Git: true, Image: word("r.example/mirror:2"),
		ClientID: word("c"), ClientSecret: word("s"), TokenURL: word("https://idp.example"), GithostURL: word("https://githost.example/git"),
		EventsURL: word("https://events.example"), ProjectsURL: word("https://projects.example")}})
	if n := len(fake.CallsOf("stop")); n != 0 {
		t.Fatalf("the mirror was stopped under a command: %v", fake.Calls())
	}
	entry := protocol.LeaseEntry{LeaseID: lease, SlotType: protocol.SlotRelease, Desired: protocol.DesiredRunning}
	if err := l.Estate(context.Background(), protocol.Estate{Leases: []protocol.LeaseEntry{entry}}); err != nil {
		t.Fatal(err)
	}
	r := l.Exec(t.Context(), protocol.Exec{RequestID: "r", Op: protocol.ExecStart, LeaseID: lease, ExecID: word("e2"), Argv: []string{"true"}})
	if r.Status != protocol.StatusRefused || r.Detail == nil || *r.Detail != nodemirror.HoldWaits {
		t.Fatalf("%+v", r)
	}
}

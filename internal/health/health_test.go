package health

import (
	"context"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

func TestTheAnswerNamesEveryFailedCheck(t *testing.T) {
	c := New(50 * time.Millisecond)
	ok := runner.HealthCheckFunc{CheckName: "a", Fn: func(context.Context) runner.CheckResult { return runner.CheckResult{OK: true, Detail: "fine"} }}
	bad := runner.HealthCheckFunc{CheckName: "b", Fn: func(context.Context) runner.CheckResult { return runner.CheckResult{Detail: "broken"} }}
	slow := runner.HealthCheckFunc{CheckName: "c", Fn: func(ctx context.Context) runner.CheckResult {
		<-ctx.Done()
		time.Sleep(10 * time.Millisecond)
		return runner.CheckResult{OK: true}
	}}
	boom := runner.HealthCheckFunc{CheckName: "d", Fn: func(context.Context) runner.CheckResult { panic("x") }}
	if err := c.Register(ok, bad, slow, boom); err != nil {
		t.Fatal(err)
	}
	if c.Register(ok) == nil {
		t.Fatal("a duplicate name")
	}
	a := Answer(protocol.Ptr("r"), c.Run(context.Background()))
	if a.OK || !strings.HasPrefix(*a.Detail, "b: broken; c: timed out after 50 ms; d: failed") || len(a.Checks) != 4 {
		t.Fatal(*a.Detail)
	}
	if _, err := protocol.Encode(a); err != nil {
		t.Fatal(err)
	}
	all := Answer(nil, c.Run(context.Background())[:1])
	if !all.OK || *all.Detail != "all 1 checks passed" {
		t.Fatal(*all.Detail)
	}
}

func TestTheDockerAndSessionChecks(t *testing.T) {
	d := runner.NewFakeDocker("docker", time.Second, func(context.Context, []string, time.Duration) docker.Separated {
		return docker.Separated{Stdout: "29.8.1\n"}
	})
	r := Docker(d).Run(context.Background())
	if !r.OK || r.Detail != "docker 29.8.1" || r.Data["serverVersion"] != "29.8.1" {
		t.Fatal(r)
	}
	since := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	s := Session(func() SessionFacts {
		return SessionFacts{Connected: true, ConnectedSince: &since, Slots: 2, Held: []string{"a"}}
	}).Run(context.Background())
	if !s.OK || s.Detail != "connected since 2026-12-22T10:00:00Z, 1 of 2 slot(s) held" {
		t.Fatal(s.Detail)
	}
}

func TestTheNodeInventoryReadsOnlyWhatDockerSaid(t *testing.T) {
	d := runner.NewFakeDocker("docker", time.Second, func(_ context.Context, argv []string, _ time.Duration) docker.Separated {
		joined := strings.Join(argv, " ")
		switch {
		case strings.Contains(joined, "ps -aq --filter label=qits.system.runner=abc12345"):
			return docker.Separated{Stdout: "c1\n"}
		case strings.Contains(joined, "ps -aq --filter label=qits.system.runner.process=abc12345"):
			return docker.Separated{Stdout: "r1\n"}
		case strings.Contains(joined, "volume ls"):
			return docker.Separated{Stdout: "v1\n"}
		case strings.HasSuffix(joined, " c1"):
			return docker.Separated{Stdout: "c1|/lease-x|running|2026-12-22T10:00:00Z|0001-01-01T00:00:00Z|0|img|42|<no value>"}
		case strings.HasSuffix(joined, " r1"):
			return docker.Separated{Stdout: "r1|/qits-system-runner-abc12345-dev|running|2026-12-22T09:00:00Z|0001-01-01T00:00:00Z|0|r|<no value>|dev"}
		case strings.HasSuffix(joined, " v1"):
			return docker.Separated{Stdout: "v1|2026-12-22T08:00:00Z|x"}
		}
		return docker.Separated{ExitCode: 1, StderrTail: "unexpected " + joined}
	})
	r := NodeInventory(d, "abc12345", "dev").Run(context.Background())
	if !r.OK || r.Detail != "1 container(s), 1 volume(s), runner container qits-system-runner-abc12345-dev" {
		t.Fatal(r.Detail)
	}
	c := r.Data["containers"].([]any)[0].(map[string]any)
	if c["name"] != "lease-x" || c["rowId"] != int64(42) || c["finishedAt"] != nil || c["exitCode"] != 0 {
		t.Fatal(c)
	}
	if _, err := protocol.Encode(Answer(nil, []Outcome{{Name: "nodeInventory", CheckResult: r}})); err != nil {
		t.Fatal(err)
	}
}

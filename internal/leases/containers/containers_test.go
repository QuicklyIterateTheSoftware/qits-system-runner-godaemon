package containers

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
)

// Java: LeaseContainersTest.

const head = "c1|running|0|l1|WORKSPACE|h|m|false"

func parse(t *testing.T, line string) Seen {
	t.Helper()
	s, ok := Parse(line)
	if !ok {
		t.Fatalf("unreadable: %s", line)
	}
	return s
}

func eq(t *testing.T, want, got any) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("want %#v, got %#v", want, got)
	}
}

func TestTheDNSIsReadFromDockersJSONNullEmptyOrAList(t *testing.T) {
	eq(t, []string(nil), parse(t, head+"|null|<no value>").DNS)
	eq(t, []string(nil), parse(t, head+"|[]|<no value>").DNS)
	eq(t, []string{"100.96.0.1", "192.168.188.1"}, parse(t, head+`|["100.96.0.1","192.168.188.1"]|<no value>`).DNS)
	eq(t, []string{"10.231.0.2"}, parse(t, head+`| [ "10.231.0.2" ] |`).DNS)
}

func TestAnUnreadableDNSIsNoneNeverAGuess(t *testing.T) {
	for _, d := range []string{`<no value>`, `["100.96.0.1",]`, `[100.96.0.1]`, `"100.96.0.1"`, `["a\"b"]`} {
		eq(t, []string(nil), parse(t, head+"|"+d+"|").DNS)
	}
}

func TestTheGenerationLabelIsANonNegativeNumberElseZero(t *testing.T) {
	eq(t, int64(3), parse(t, head+"|null|3").Generation)
	for _, g := range []string{"<no value>", "", "three", "-2"} {
		eq(t, int64(0), parse(t, head+"|null|"+g).Generation)
	}
}

func TestALineOfTheOlderFormatReadsAsNoDNSAndGenerationZero(t *testing.T) {
	old := parse(t, "c1|running|0|l1|WORKSPACE|h|m")
	eq(t, []string(nil), old.DNS)
	eq(t, int64(0), old.Generation)
	before := parse(t, head)
	eq(t, []string(nil), before.Networks)
	eq(t, []string(nil), parse(t, head+"|null|3").Networks)
}

func TestTheNetworksAreTheSpaceSeparatedNamesDockerPrinted(t *testing.T) {
	eq(t, []string{"bridge"}, parse(t, head+"|null|0|bridge ").Networks)
	eq(t, []string{"qits-private", "qits-system-runner-leases-r1"}, parse(t, head+"|null|0|qits-private qits-system-runner-leases-r1 ").Networks)
	eq(t, []string(nil), parse(t, head+"|null|0|").Networks)
	eq(t, []string(nil), parse(t, head+"|null|0|<no value>").Networks)
}

func TestTheMemoryLimitIsTheLastFieldAndNoneReadsAsNil(t *testing.T) {
	if m := parse(t, head+"|null|0|bridge |1073741824").MemoryBytes; m == nil || *m != 1073741824 {
		t.Fatal(m)
	}
	for _, l := range []string{"|null|0|bridge |0", "|null|0|bridge |x", "|null|0|bridge "} {
		if m := parse(t, head+l).MemoryBytes; m != nil {
			t.Fatal(l)
		}
	}
}

func TestTheInspectAsksForTheDNSAndTheGenerationLabelInTheSameFormat(t *testing.T) {
	c := New("r1", fakedocker.New().Docker(time.Second), nil)
	want := `|{{.State.OOMKilled}}|{{json .HostConfig.Dns}}|{{index .Config.Labels "qits.system.runner.generation"}}|{{range $net, $endpoint := .NetworkSettings.Networks}}{{$net}} {{end}}|{{.HostConfig.Memory}}`
	if !strings.HasSuffix(c.Format(), want) {
		t.Fatal(c.Format())
	}
	if !strings.HasPrefix(c.Format(), `{{.Id}}|{{.State.Status}}|{{.State.ExitCode}}|{{index .Config.Labels "qits.system.runner.lease"}}|`) {
		t.Fatal(c.Format())
	}
	argv, _ := c.InspectArgv("x")
	eq(t, []string{"docker", "inspect", "--type", "container", "--format", c.Format(), "x"}, argv)
}

// ---- a docker that does not answer (qits-4383) ----

func container(f *fakedocker.Fake, id, status string) {
	f.Container(id, map[string]string{"qits.system.runner": "r1", "qits.system.runner.lease": "l-" + id})
	f.AnswerFor("inspect", id, 0, id+"|"+status+"|0|l-"+id+"|WORKSPACE|h|m|false|null|0|bridge |1073741824\n", "")
}

func of(t *testing.T, seen []Seen, id string) Seen {
	t.Helper()
	for _, s := range seen {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no %s in %v", id, seen)
	return Seen{}
}

func list(t *testing.T, c *Containers) []Seen {
	t.Helper()
	s, err := c.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestContainersThatDoNotAnswerAreRepeatedAndKeepNoOtherFromBeingRead(t *testing.T) {
	f := fakedocker.New()
	c := New("r1", f.Docker(50*time.Millisecond), nil)
	for _, id := range []string{"c1", "c2", "c3", "c4", "c5"} {
		container(f, id, "running")
	}
	if m := of(t, list(t, c), "c1").MemoryBytes; m == nil || *m != 1073741824 {
		t.Fatal(m)
	}
	for _, id := range []string{"c1", "c2", "c3", "c4"} {
		f.Hang("inspect+"+id, time.Second)
	}
	container(f, "c5", "exited")
	before := len(f.CallsOf("inspect"))
	first := list(t, c)
	eq(t, before+3, len(f.CallsOf("inspect")))
	eq(t, 5, len(first))
	for _, s := range first {
		if !s.Running() || s.Answered() {
			t.Fatalf("%+v", s)
		}
	}
	if of(t, first, "c1").MemoryBytes != nil {
		t.Fatal("a limit that may have changed is not repeated")
	}
	c5 := of(t, list(t, c), "c5")
	if c5.Status != "exited" || !c5.Answered() {
		t.Fatalf("asked before those that did not answer: %+v", c5)
	}
	if !c.LastSeenRunning("l-c1") || c.LastSeenRunning("l-c5") {
		t.Fatal("last seen")
	}
	f.AnswerFor("inspect", "c5", 1, "", "Cannot connect to the Docker daemon")
	f.AnswerFor("inspect", "c4", 1, "", "Cannot connect to the Docker daemon")
	f.Hang("inspect+c4", 0)
	if _, err := c.List(context.Background()); err == nil {
		t.Fatal("no answer is no empty node")
	}
	if !c.LastSeenRunning("l-c4") {
		t.Fatal("and forgets nothing")
	}
}

func TestAContainerListedAsRunningIsRunningThoughItWasLastReadAsCreated(t *testing.T) {
	f := fakedocker.New()
	c := New("r1", f.Docker(50*time.Millisecond), nil)
	container(f, "c1", "created")
	list(t, c)
	if c.LastSeenRunning("l-c1") {
		t.Fatal("created")
	}
	f.Hang("inspect+c1", time.Second)
	f.Answer("ps", 0, "c1|running|l-c1\n", "")
	for i := 0; i < 2; i++ {
		s := list(t, c)[0]
		if !s.Running() || s.Answered() || s.SpecHash != "h" {
			t.Fatalf("%+v", s)
		}
		if !c.LastSeenRunning("l-c1") {
			t.Fatal("running")
		}
	}
}

func TestNeverReadIsAsDockerPsListsIt(t *testing.T) {
	f := fakedocker.New()
	c := New("r1", f.Docker(50*time.Millisecond), nil)
	f.Answer("ps", 0, "c9|exited|l-9\n", "")
	f.Hang("inspect+c9", time.Second)
	s := list(t, c)[0]
	if s.Status != "created" || s.LeaseID != "l-9" || s.Reading != Never || s.ExitCode != -1 {
		t.Fatalf("%+v", s)
	}
	f.Answer("ps", 0, "c8|running|\n", "")
	f.Hang("inspect+c8", time.Second)
	if _, err := c.List(context.Background()); err == nil {
		t.Fatal("whose container")
	}
}

func TestInspectAbsentAndSilentAndExists(t *testing.T) {
	f := fakedocker.New()
	c := New("r1", f.Docker(50*time.Millisecond), nil)
	f.AnswerFor("inspect", "gone", 1, "", "Error: No such container: gone")
	if _, ok, err := c.Inspect(context.Background(), "gone"); ok || err != nil {
		t.Fatal(ok, err)
	}
	f.Hang("inspect+slow", time.Second)
	if _, _, err := c.Inspect(context.Background(), "slow"); err == nil {
		t.Fatal("a silent docker is no absence")
	}
	f.AnswerFor("inspect", "odd", 0, "garbage", "")
	if _, _, err := c.Inspect(context.Background(), "odd"); err == nil {
		t.Fatal("unreadable")
	}
	f.AnswerFor("inspect", "old", 0, "abc\n", "")
	if ok, err := c.Exists(context.Background(), "old"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := c.Exists(context.Background(), "gone"); ok || err != nil {
		t.Fatal(ok, err)
	}
}

func TestOutsideLeasesAndOf(t *testing.T) {
	f := fakedocker.New()
	c := New("r1", f.Docker(time.Second), nil)
	f.Container("helper", map[string]string{"qits.system.runner": "r1"})
	f.Container("lease", map[string]string{"qits.system.runner": "r1", "qits.system.runner.lease": "l1"})
	f.Container("other", map[string]string{"qits.system.runner": "r2"})
	out, err := c.OutsideLeases(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	eq(t, map[string]bool{"helper": true}, out)
	ids, _ := c.Of(context.Background(), "l1")
	eq(t, []string{"lease"}, ids)
	eq(t, []string{"ps", "-a", "--filter", "label=qits.system.runner=r1", "--filter", "label=qits.system.runner.lease=l1", "--format", "{{.ID}}"}, f.Calls()[len(f.Calls())-1])
}

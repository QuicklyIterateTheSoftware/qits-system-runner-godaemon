package volumes

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// ---- qits-5028: the release work keeper ----

// node answers volume inspect as docker does, from the fake's volumes: the
// release work volume's mountpoint, a bound one's device, any other no such volume.
func (fx *fixture) node() {
	fx.f.Func(func(argv []string) (fakedocker.Answer, bool) {
		if len(argv) < 5 || argv[0] != "volume" || argv[1] != "inspect" {
			return fakedocker.Answer{}, false
		}
		name, format := argv[len(argv)-1], argv[len(argv)-2]
		if _, ok := fx.f.Volumes()[name]; !ok {
			return fakedocker.Answer{Code: 1, Err: "Error response from daemon: get " + name + ": no such volume"}, true
		}
		switch {
		case format == "{{.Mountpoint}}":
			return fakedocker.Answer{Out: "/var/lib/docker/volumes/" + name + "/_data\n"}, true
		case strings.Contains(format, `.Options "device"`):
			return fakedocker.Answer{Out: name + "|" + fx.f.VolumeOptions(name)["device"] + "\n"}, true
		}
		return fakedocker.Answer{Out: name + "\n"}, true
	})
}

func keyOf(i int) string { return fmt.Sprintf("rel-qrels-rr-%d", i) }

func TestTheKeeperIsMadeOnceForConcurrentEnsures(t *testing.T) {
	fx := newFixture(t)
	fx.node()
	fx.w.SetActive(true)
	fx.f.Hang("inspect", 20*time.Millisecond) // every Ensure is at the keeper before the first made it
	var wg sync.WaitGroup
	whys := make([]string, 8)
	for i := range whys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			whys[i] = fx.w.Ensure(context.Background(), fx.d.Driver, keyOf(i), deadline)
		}()
	}
	wg.Wait()
	for i, why := range whys {
		if why != "" || !fx.w.Made(keyOf(i)) {
			t.Fatal(i, why)
		}
	}
	eq(t, 1, len(fx.keepers()))
	eq(t, 1, len(fx.f.CallsOf("inspect")))
	eq(t, 8, len(fx.execs()))
	fx.noHelper(t)
	eq(t, "running", fx.f.State(keeper))
	eq(t, selfImage, fx.f.Image(keeper))
}

func TestAKeeperThatStoppedIsMadeAgain(t *testing.T) {
	fx := newFixture(t)
	fx.node()
	ctx := context.Background()
	fx.w.SetActive(true)
	if why := fx.w.Ensure(ctx, fx.d.Driver, keyOf(1), deadline); why != "" {
		t.Fatal(why)
	}
	// stopped while it is believed: the exec finds it so, and it is made again at once
	fx.f.SetState(keeper, "exited")
	if why := fx.w.Ensure(ctx, fx.d.Driver, keyOf(2), deadline); why != "" {
		t.Fatal(why)
	}
	eq(t, 2, len(fx.keepers()))
	eq(t, []string{"rm", "-f", keeper}, fx.f.CallsOf("rm")[0])
	eq(t, "running", fx.f.State(keeper))
	// stopped and asked after again: made again before the exec
	fx.f.SetState(keeper, "exited")
	fx.advance(KeeperFresh + time.Second)
	n := len(fx.execs())
	if why := fx.w.Ensure(ctx, fx.d.Driver, keyOf(3), deadline); why != "" {
		t.Fatal(why)
	}
	eq(t, 3, len(fx.keepers()))
	eq(t, n+1, len(fx.execs()))
	// gone altogether
	argv, _ := fx.d.Argv.Rm(keeper)
	fx.d.Run(ctx, argv)
	fx.f.Reset()
	if why := fx.w.Ensure(ctx, fx.d.Driver, keyOf(4), deadline); why != "" {
		t.Fatal(why)
	}
	eq(t, 1, len(fx.keepers()))
	fx.noHelper(t)
}

func TestAKeeperOfAnotherImageIsReplacedButNeverWhileItPurges(t *testing.T) {
	fx := newFixture(t)
	fx.node()
	ctx := context.Background()
	fx.w.SetActive(true)
	if why := fx.w.Ensure(ctx, fx.d.Driver, keyOf(1), deadline); why != "" {
		t.Fatal(why)
	}
	next := "registry.example/qits/qits-system-runner:2026.1223.1"
	fx.setImage(next)
	fx.f.Processes(keeper, "/bin/sh -c "+Keep, `/bin/sh -c rm -rf -- "/work/$1"? sh `+keyOf(9))
	why := fx.w.Ensure(ctx, fx.d.Driver, keyOf(2), deadline)
	if !strings.Contains(why, "still purges the release work directory "+keyOf(9)) || !runner.DockerUnsettled(why) {
		t.Fatal(why)
	}
	if len(fx.f.CallsOf("rm")) != 0 || len(fx.keepers()) != 1 {
		t.Fatal("not replaced while an rm runs in it", fx.f.Calls())
	}
	fx.f.Processes(keeper, "/bin/sh -c "+Keep, "sleep 3600")
	if why := fx.w.Ensure(ctx, fx.d.Driver, keyOf(2), deadline); why != "" {
		t.Fatal(why)
	}
	eq(t, []string{"rm", "-f", keeper}, fx.f.CallsOf("rm")[0])
	k := fx.keepers()
	eq(t, 2, len(k))
	if !slices.Contains(k[1], next) || fx.f.Image(keeper) != next {
		t.Fatal(k[1])
	}
	fx.noHelper(t)
}

func TestAContainerUnderTheKeepersNameThatIsNotItIsLeftAlone(t *testing.T) {
	fx := newFixture(t)
	fx.node()
	fx.w.SetActive(true)
	fx.f.Running(keeper, selfImage, map[string]string{"app": "other"})
	why := fx.w.Ensure(context.Background(), fx.d.Driver, keyOf(1), deadline)
	if !strings.Contains(why, "is not this runner's release work keeper") {
		t.Fatal(why)
	}
	if len(fx.f.CallsOf("rm")) != 0 || len(fx.execs()) != 0 {
		t.Fatal(fx.f.Calls())
	}
}

func TestAMkdirThatTimesOutIsKilledInTheKeeper(t *testing.T) {
	fx := newFixture(t)
	fx.node()
	fx.w.SetActive(true)
	killed := make(chan string, 2)
	fx.w.killed = func(pattern string, _ runner.DockerResult) { killed <- pattern }
	fx.f.Hang("exec+"+keyOf(1), time.Second)
	why := fx.w.Ensure(context.Background(), fx.d.Driver, keyOf(1), 30*time.Millisecond)
	if !strings.Contains(why, "could not make the release work directory") || !runner.DockerSilent(why) {
		t.Fatal(why)
	}
	fx.f.Hang("exec+"+keyOf(1), 0)
	select {
	case p := <-killed:
		eq(t, KillPattern(Mkdir, keyOf(1)), p)
	case <-time.After(2 * time.Second):
		t.Fatal("never killed")
	}
	execs := fx.execs()
	eq(t, []string{"exec", keeper, "pkill", "-KILL", "-f", "--", KillPattern(Mkdir, keyOf(1))}, execs[len(execs)-1])
	if fx.w.Made(keyOf(1)) || len(fx.f.CallsOf("rm")) != 0 {
		t.Fatal("not made, and the keeper stays")
	}
	fx.noHelper(t)
}

// pkill -f reads a command line with its NULs and newlines as spaces.
func TestAKillMatchesItsOwnExecAndNoOther(t *testing.T) {
	cmdline := func(argv ...string) string {
		return strings.NewReplacer("\x00", " ", "\n", " ").Replace(strings.Join(argv, "\x00"))
	}
	k := "rel-qrels-rr-1"
	rm := regexp.MustCompile(KillPattern(Remove, k))
	for _, own := range []string{
		cmdline("/bin/sh", "-c", Remove, "sh", k),
		cmdline("/bin/sh", "-c", Remove, "sh", k) + " ",
		cmdline("rm", "-rf", "--", "/work/"+k),
	} {
		if !rm.MatchString(own) {
			t.Fatalf("%q", own)
		}
	}
	for _, other := range []string{
		cmdline("/bin/sh", "-c", Remove, "sh", k+"0"),
		cmdline("/bin/sh", "-c", Remove, "sh", "x"+k),
		cmdline("rm", "-rf", "--", "/work/"+k+"/git"),
		cmdline("/bin/sh", "-c", Keep),
		cmdline("pkill", "-KILL", "-f", "--", KillPattern(Remove, k)),
	} {
		if rm.MatchString(other) {
			t.Fatalf("%q", other)
		}
	}
	git := regexp.MustCompile(KillPattern(Mkdir, k, "git"))
	if !git.MatchString(cmdline("/bin/sh", "-c", Mkdir, "sh", k, "git")) || git.MatchString(cmdline("/bin/sh", "-c", Mkdir, "sh", k)) {
		t.Fatal(KillPattern(Mkdir, k, "git"))
	}
	// the script's newlines printed as '?': the pattern anchors at the end
	questioned := func(argv ...string) string {
		return strings.NewReplacer("\x00", " ", "\n", "?").Replace(strings.Join(argv, "\x00"))
	}
	mkdir := regexp.MustCompile(KillPattern(Mkdir, k))
	if !mkdir.MatchString(questioned("/bin/sh", "-c", Mkdir, "sh", k)) || !git.MatchString(questioned("/bin/sh", "-c", Mkdir, "sh", k, "git")) ||
		!rm.MatchString(questioned("/bin/sh", "-c", Remove, "sh", k)) {
		t.Fatal("a '?' for the newline")
	}
	// the git mkdir is another exec; any shell of the key is the one at work, its lock serialises them
	if mkdir.MatchString(questioned("/bin/sh", "-c", Mkdir, "sh", k, "git")) {
		t.Fatal("another exec of the key")
	}
}

func TestAPurgeIsReadOffTheKeepersProcesses(t *testing.T) {
	for line, want := range map[string]string{
		`/bin/sh -c rm -rf -- "/work/$1"? sh rel-a-rr-1`: "rel-a-rr-1",
		`/bin/sh -c rm -rf -- "/work/$1"  sh rel-e-rr-5`: "rel-e-rr-5",
		"ps -o pid,args":             "",
		"rm -rf -- /work/rel-b-rr-2": "rel-b-rr-2",
		"/bin/sh -c " + Keep:         "",
		"sleep 3600":                 "",
		"/bin/sh -c set -e?chown 0:0 /work?... sh rel-c-rr-3": "",
		"rm -rf -- /elsewhere/rel-d":                          "",
	} {
		eq(t, want, PurgeKey(strings.Fields(line)))
	}
}

func TestTheBoundVolumeCreateIsBelted(t *testing.T) {
	f := fakedocker.New()
	a := f.Docker(time.Second).Argv
	for _, device := range []string{"relative/dir", "/a/../etc", "/a,o=x", "/a\nb"} {
		if _, err := BoundVolumeCreate(a, work, device, nil); err == nil {
			t.Fatal(device)
		}
	}
	if _, err := BoundVolumeCreate(a, "-v", "/a", nil); err == nil {
		t.Fatal("an option-shaped name")
	}
}

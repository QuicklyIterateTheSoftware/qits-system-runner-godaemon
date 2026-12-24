package leases

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/pulls"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// F1: a look that read the old container stopped, and is still inspecting others when the replacement ends.
func TestRvALookOverAReplacementNeverSaysExited(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.seen(l2, "running", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	b := workspace(l1, h1)
	b.WorkVolume = str("ws-43")
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, mounts(work("ws-43")))
	old := workspace(l2, h1)
	fx.apply(protocol.Estate{Leases: []protocol.LeaseEntry{old, b}})
	eq(t, protocol.LeaseRunning, fx.look()[l2].State)

	readL1, replaced, removing := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var o1, o2 sync.Once
	fx.fake.OnStart(func(argv []string) {
		last := argv[len(argv)-1]
		if argv[0] == "rm" && last == lease(l2) {
			o1.Do(func() { close(removing); <-readL1 }) // rm takes a while; the container is stopped
		}
		if argv[0] == "inspect" && last == "c-"+l1 {
			o2.Do(func() { close(readL1); <-replaced }) // this one's inspect is slow
		}
	})
	go func() {
		o := fx.converge(workspace(l2, h2)) // the owner's refresh
		if !o.Running {
			t.Errorf("%+v", o)
		}
		close(replaced)
	}()
	<-removing
	r := fx.look()[l2]
	if r.State == protocol.LeaseExited {
		t.Fatalf("a workspace being refreshed is reported %s, code %d", r.State, *r.ExitCode)
	}
}

// F2: the process ends in the middle of a replacement; the next runner's first look.
func TestRvACutReplacementIsNotTheLeasesExit(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, mounts(work("ws-42")))
	fx.look()
	ctx, cancel := context.WithCancel(context.Background())
	fx.fake.Hang("rm", 5*time.Second)
	fx.fake.OnStart(func(argv []string) {
		if argv[0] == "rm" {
			cancel() // Dispatcher.Close -> lanes.Close
		}
	})
	fx.d.Converge(ctx, workspace(l1, h2), fx.images)
	fx.fake.Hang("rm", 0)
	fx.fake.OnStart(nil)
	next, err := NewWith(runner.Env{Settings: fx.d.env.Settings, Docker: fx.d.env.Docker, Log: fx.d.env.Log, Now: fx.clock.Now,
		Kick: func(...runner.LeaseID) {}}, Deps{OwnImage: fx.d.deps.OwnImage},
		Seams{Room: pulls.NewRoom(nil, nil, settings.Reserve{}, nil), NoTicker: true})
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	l, err := next.Look(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if l.Leases[0].State == protocol.LeaseExited {
		t.Fatalf("the successor's first report: %s, code %d", l.Leases[0].State, *l.Leases[0].ExitCode)
	}
}

// F3: how many creates at once.
func TestRvMakingsAtOnce(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	var now, most atomic.Int64
	fx.fake.OnStart(func(argv []string) {
		if argv[0] == "create" {
			n := now.Add(1)
			for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
			}
			time.Sleep(300 * time.Millisecond)
			now.Add(-1)
		}
	})
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e := workspace("00000000-0000-4000-8000-0000000000"+string(rune('0'+i/10))+string(rune('0'+i%10)), h1)
			e.WorkVolume = str("ws-" + string(rune('a'+i)))
			fx.converge(e)
		}()
	}
	wg.Wait()
	if most.Load() > 3 {
		t.Fatalf("%d docker creates at once", most.Load())
	}
}

func (fx *fixture) index(parts ...string) int {
	for i, c := range fx.fake.Joined() {
		ok := true
		for _, p := range parts {
			ok = ok && strings.Contains(c, p)
		}
		if ok {
			return i
		}
	}
	return -1
}

func held(keys ...string) protocol.Estate {
	return protocol.Estate{WorkVolumes: keys, Leases: []protocol.LeaseEntry{preparer(l1, h1)}}
}

// F4: qits-system sees the volume gone, the request is held again while the purge is at the git volume.
func TestRvAPurgeNeverRemovesTheDirectoryOfANewHold(t *testing.T) {
	fx := newFixture(t)
	fx.fake.Volume(releaseWork, nil)
	ctx := context.Background()
	_ = fx.d.Estate(ctx, held(rr))
	at := make(chan struct{})
	heldAgain := make(chan struct{})
	var once sync.Once
	fx.fake.OnStart(func(argv []string) {
		if argv[0] == "volume" && argv[1] == "rm" {
			once.Do(func() { close(at); <-heldAgain }) // a slow volume rm of the request's git volume
		}
	})
	done := make(chan struct{})
	go func() { fx.d.ReleaseWorkPurged(ctx, rr); close(done) }() // its volume rm was answered already
	<-at
	if err := fx.d.HoldWorkVolumes(ctx, held(rr)); err != nil {
		t.Fatal(err)
	}
	if !fx.d.releaseWork.Made(rr) {
		t.Fatal("not made")
	}
	close(heldAgain)
	<-done
	made, gone := fx.index("exec", "mkdir -p"), fx.index("exec", "rm -rf")
	if gone > made && made >= 0 {
		t.Fatalf("call %d made the new hold's directory, call %d removed it", made, gone)
	}
}

// F5: a key made before, purged by a volume rm that timed out and was done later, held again.
func TestRvAVolumeDockerRemovedLateIsMadeAgain(t *testing.T) {
	fx := newFixture(t)
	fx.fake.Volume(releaseWork, nil)
	ctx := context.Background()
	_ = fx.d.Estate(ctx, held(rr))
	_ = fx.d.HoldWorkVolumes(ctx, held(rr))
	eq(t, true, fx.d.releaseWork.Made(rr))
	// Purger.Purge: the rm timed out (neither OK nor Absent -> continue), so the release work is told nothing; docker did it later
	fx.fake.DropVolume(work(rr))
	fx.fake.Reset()
	_ = fx.d.HoldWorkVolumes(ctx, held(rr))
	fx.node.image(releaseImage)
	fx.converge(release(l2, h1))
	if len(fx.runsOf(lease(l2))) == 1 && fx.index("volume create", "device=") < 0 {
		t.Fatal("the step's container was created although its bound volume is gone: docker makes a plain one")
	}
}

// F6: a workspace reads what another lane's Binds left.
func TestRvAWorkspaceDoesNotWaitForAReleaseVolume(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.node.script("volume-inspect+"+releaseWork, 1, "", noDocker)
	fx.d.releaseWork.Binds(context.Background()) // another lease's lane
	fx.node.unscript("volume-inspect+" + releaseWork)
	if o := fx.converge(workspace(l1, h1)); !o.Running {
		t.Fatalf("%s %s", o.State, detail(o))
	}
}

// F7: no preparer yet; the lease's lane is quicker than node/work-volumes.
func TestRvAHeldRequestVolumeIsBoundWhenItsLeaseIsQuicker(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	ctx := context.Background()
	e := protocol.Estate{WorkVolumes: []string{rr}, Leases: []protocol.LeaseEntry{release(l2, h1)}}
	_ = fx.d.Estate(ctx, e)
	fx.converge(e.Leases[0])
	_ = fx.d.HoldWorkVolumes(ctx, e)
	for _, c := range fx.fake.Calls() {
		if len(c) > 2 && c[0] == "volume" && c[1] == "create" && slices.Contains(c, work(rr)) && !slices.Contains(c, "o=bind") {
			t.Fatalf("made plain: %v", c)
		}
	}
}

var _ = docker.Separated{}

package facts

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/otlp"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// The kernel log as node records (Java: KernelLogTest), read from regular
// files as the same parser reads /dev/kmsg.

const (
	outOfMemory = "Out of memory: Killed process 1234 (java) total-vm:8123456kB, anon-rss:4012345kB," +
		" file-rss:0kB, shmem-rss:0kB, UID:1000 pgtables:9000kB oom_score_adj:800"
	oomKill = "oom-kill:constraint=CONSTRAINT_MEMCG,nodemask=(null),cpuset=docker-" + cid +
		".scope,mems_allowed=0,oom_memcg=/system.slice/docker-" + cid + ".scope,task_memcg=/system.slice/docker-" + cid +
		".scope,task=java,pid=1234,uid=1000"
	segfault = "python3[4321]: segfault at 0 ip 00007f3a1c2b4d5e sp 00007ffd9e8f7a60 error 4 in" +
		" libc.so.6[7f3a1c200000+195000]"
	execID          = "k3x0m2q9v8b7n6c5z4l1p0o9i"
	buildkitOOMKill = "oom-kill:constraint=CONSTRAINT_MEMCG,nodemask=(null),cpuset=" + execID +
		",mems_allowed=0,oom_memcg=/system.slice/docker-" + builderID + ".scope,task_memcg=/system.slice/docker-" + builderID +
		".scope/buildkit/" + execID + ",task=native-image,pid=48213,uid=0"
)

type kernelRig struct {
	t       *testing.T
	dir     string
	recs    *shipped
	clock   *movingClock
	slept   []time.Duration
	atSleep []func()
	leaseOf func(string) []string
	log     *captured
	cancel  context.CancelFunc
}

func newKernelRig(t *testing.T) *kernelRig {
	return &kernelRig{t: t, dir: t.TempDir(), recs: &shipped{}, clock: &movingClock{now: nowAt}, log: &captured{}}
}

func (k *kernelRig) path(name string) string { return filepath.Join(k.dir, name) }

func (k *kernelRig) kmsg(lines ...string) string {
	p := k.path("kmsg")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		k.t.Fatal(err)
	}
	return p
}

func (k *kernelRig) append(p string, lines ...string) {
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		k.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		k.t.Fatal(err)
	}
}

func (k *kernelRig) file(name, text string) {
	if err := os.WriteFile(k.path(name), []byte(text+"\n"), 0o644); err != nil {
		k.t.Fatal(err)
	}
}

func (k *kernelRig) reader(device string) *KernelLog {
	state := k.path("state")
	_ = os.MkdirAll(state, 0o755)
	return NewKernelLog(settings.KernelLog{Device: device, Uptime: k.path("uptime"), BootID: k.path("boot_id")}, state,
		k.recs, k.clock.Now, func(_ context.Context, d time.Duration) {
			k.slept = append(k.slept, d)
			k.clock.advance(d)
			if len(k.atSleep) == 0 {
				k.cancel()
				return
			}
			next := k.atSleep[0]
			k.atSleep = k.atSleep[1:]
			next()
		}, KernelRetry, KernelPoll, k.leaseOf, k.log.logger())
}

// run reads device until the sleeps atSleep scripts run out.
func (k *kernelRig) run(device string) {
	ctx, cancel := context.WithCancel(context.Background())
	k.cancel = cancel
	k.reader(device).Run(ctx)
}

func (k *kernelRig) seqs() []string {
	var out []string
	for _, r := range k.recs.all() {
		v, _ := r.Attribute("kernel.seq")
		out = append(out, v)
	}
	return out
}

func TestOnlyOomKillsAndFatalFaultsShipAsWarnsWithTheirSequencePriorityAndContainer(t *testing.T) {
	k := newKernelRig(t)
	kmsg := k.kmsg("6,100,900000000,-;eth0: link becomes ready", "3,101,950000000,-;"+outOfMemory, " SUBSYSTEM=memory",
		" DEVICE=+memory:x", "6,102,960000000,-;"+oomKill, "6,103,970000000,c;"+segfault,
		"4,104,980000000,-;general protection fault, probably for non-canonical address",
		"6,105,990000000,-;java invoked oom-killer: gfp_mask=0xcc0(GFP_KERNEL), order=0",
		`4,106,991000000,-;audit: type=1400 apparmor="DENIED"`)
	k.file("uptime", "1000.50 3000.00")
	k.file("boot_id", "boot-a")
	k.run(kmsg)
	recs := k.recs.all()
	eq(t, len(recs), 5)
	eq(t, []string{recs[0].Body, recs[1].Body, recs[2].Body}, []string{outOfMemory, oomKill, segfault})
	for _, r := range recs {
		if r.Level != otlp.Warn {
			t.Fatal("every kernel record is a WARN")
		}
	}
	eq(t, recs[0].Attributes, attrs("qits.node.record", "kernel", "kernel.seq", "101", "kernel.priority", "3"))
	eq(t, recs[1].Attributes, attrs("qits.node.record", "kernel", "kernel.seq", "102", "kernel.priority", "6", "container.id", cid))
	if _, ok := recs[2].Attribute("container.id"); ok {
		t.Fatal("a segfault names no container")
	}
}

func TestAContainerIsNamedByEitherCgroupDriversSpelling(t *testing.T) {
	id, _ := KernelContainerID(oomKill)
	eq(t, id, cid)
	id, _ = KernelContainerID("Memory cgroup out of memory: Killed process in /docker/" + cid)
	eq(t, id, cid)
	if _, ok := KernelContainerID(outOfMemory); ok {
		t.Fatal("none named")
	}
	if _, ok := KernelContainerID("docker-abc.scope"); ok {
		t.Fatal("not a full id")
	}
}

func TestARecordIsStampedAtBootPlusItsTimestampAndNeverInTheFuture(t *testing.T) {
	k := newKernelRig(t)
	kmsg := k.kmsg("3,1,999000000,-;"+outOfMemory, "3,2,1200000000,-;"+outOfMemory)
	k.file("uptime", "1000.50 3000.00")
	k.file("boot_id", "boot-a")
	k.run(kmsg)
	boot := nowNanos - 1_000_500_000_000
	eq(t, k.recs.times(), []int64{boot + 999_000_000_000, nowNanos}, "boot + 999 s; past now: now")
}

func TestARecordArrivingAfterAWaitIsLiveStampedNowAndTheOffsetFollowsIt(t *testing.T) {
	k := newKernelRig(t)
	kmsg := k.kmsg("3,1,999000000,-;" + outOfMemory)
	k.file("uptime", "1000.50 3000.00")
	k.file("boot_id", "boot-a")
	// a suspended host: the monotonic timestamps went on from where they were, 5 s later
	k.atSleep = []func(){func() {}, func() {
		k.append(kmsg, "3,2,1005000000,-;"+outOfMemory, "3,3,1004000000,-;"+outOfMemory)
	}}
	k.run(kmsg)
	times := k.recs.times()
	eq(t, len(times), 3)
	live := nowNanos + (2 * time.Second).Nanoseconds()
	eq(t, times[1], live, "live: stamped now")
	eq(t, times[2], live-1_000_000_000, "1 s before the live one")
}

func TestARestartSkipsWhatItShippedAndANewBootStartsAfresh(t *testing.T) {
	k := newKernelRig(t)
	kmsg := k.kmsg("3,10,1000,-;"+outOfMemory, "6,11,2000,-;"+segfault)
	k.file("uptime", "100.00 100.00")
	k.file("boot_id", "boot-a")
	k.run(kmsg)
	kept, _ := os.ReadFile(filepath.Join(k.path("state"), KernelCursor))
	eq(t, strings.TrimSpace(string(kept)), "boot-a 11")

	k.append(kmsg, "3,12,3000,-;"+outOfMemory)
	k.recs.clear()
	k.run(kmsg)
	eq(t, k.seqs(), []string{"12"})

	k.file("boot_id", "boot-b")
	k.recs.clear()
	k.run(kmsg)
	eq(t, k.seqs(), []string{"10", "11", "12"}, "another boot's sequence numbers")
}

func TestAnUnreadableDeviceIsOneInfoLineAndATryEveryTenMinutesUntilItIsThere(t *testing.T) {
	k := newKernelRig(t)
	kmsg := k.path("kmsg")
	k.file("uptime", "100.00 100.00")
	k.file("boot_id", "boot-a")
	k.atSleep = []func(){func() {}, func() {}, func() { k.append(kmsg, "3,1,1000,-;"+outOfMemory) }}
	k.run(kmsg)
	eq(t, k.log.lines(), []string{
		"INFO system-runner does not read the kernel log at " + kmsg + ": No such file or directory; it tries again every 10 minutes",
		"INFO system-runner reads the kernel log at " + kmsg,
	})
	eq(t, k.slept[:3], []time.Duration{KernelRetry, KernelRetry, KernelRetry})
	eq(t, len(k.recs.all()), 1)
}

type pipeOnce struct {
	reads  int
	record []byte
}

func (p *pipeOnce) Read(b []byte) (int, error) {
	p.reads++
	switch p.reads {
	case 1:
		return 0, errors.New("read /dev/kmsg: broken pipe")
	case 2:
		return copy(b, p.record), nil
	}
	return 0, io.EOF
}

func TestABrokenPipeIsAnOverrunAndTheReaderReadsOn(t *testing.T) {
	k := newKernelRig(t)
	r := k.reader(k.path("unused"))
	ctx, cancel := context.WithCancel(context.Background())
	k.cancel = cancel
	if err := r.ReadFrom(ctx, &pipeOnce{record: []byte("3,7,1000,-;" + outOfMemory + "\n")}); err != nil {
		t.Fatal(err)
	}
	eq(t, k.seqs(), []string{"7"})
}

func TestAnEmptySettingSwitchesTheReaderOffWithOneLine(t *testing.T) {
	k := newKernelRig(t)
	none := NewKernelLog(settings.KernelLog{}, k.dir, k.recs, k.clock.Now, nil, KernelRetry, KernelPoll, nil, k.log.logger())
	none.Start(context.Background())
	none.Close()
	eq(t, k.log.lines(), []string{"INFO system-runner does not read the kernel log: QITS_SYSTEM_RUNNER_KMSG is empty"})
}

func TestAKillInALeaseContainerNamesTheLeaseAndOtherContainersNone(t *testing.T) {
	other := cid[:60] + "ffff"
	lease := "01a2624f-9d47-7251-86b9-5b234882e4e3"
	leases := func(id string) []string {
		if id == cid {
			return []string{lease}
		}
		return nil
	}
	hit, _ := ParseKmsg("6,102,960000000,-;" + oomKill)
	named := KernelRecord(hit, nowNanos, leases)
	if v, _ := named.Attribute("qits.lease.id"); v != lease {
		t.Fatal(v)
	}
	neighbour, _ := ParseKmsg("6,103,960000000,-;" + strings.ReplaceAll(oomKill, cid, other))
	unnamed := KernelRecord(neighbour, nowNanos, leases)
	if v, _ := unnamed.Attribute("container.id"); v != other {
		t.Fatal(v)
	}
	if _, ok := unnamed.Attribute("qits.lease.id"); ok {
		t.Fatal("a neighbour is no lease")
	}
	noCgroup, _ := ParseKmsg("3,104,970000000,-;" + outOfMemory)
	if _, ok := KernelRecord(noCgroup, nowNanos, leases).Attribute("qits.lease.id"); ok {
		t.Fatal("no cgroup, no lease")
	}
}

func TestTheReaderShipsALeaseContainersKillWithItsLease(t *testing.T) {
	k := newKernelRig(t)
	kmsg := k.kmsg("6,102,960000000,-;" + oomKill)
	k.file("uptime", "1000.50 3000.00")
	k.file("boot_id", "boot-a")
	k.leaseOf = func(id string) []string {
		if id == cid {
			return []string{"lease-1"}
		}
		return nil
	}
	k.run(kmsg)
	recs := k.recs.all()
	eq(t, len(recs), 1)
	if v, _ := recs[0].Attribute("qits.lease.id"); v != "lease-1" {
		t.Fatal(v)
	}
}

func TestAKillInABuildKitStepNamesTheBuilderTheStepAndTheLeasesThatMayHaveSentIt(t *testing.T) {
	step, _ := ParseKmsg("3,210,970000000,-;" + buildkitOOMKill)
	lease, other := "01a2624f-9d47-7251-86b9-5b234882e4e3", "01a2624f-9d47-7251-86b9-5b234882e4e4"
	of := func(ls ...string) func(string) []string {
		return func(id string) []string {
			if id == builderID {
				return ls
			}
			return nil
		}
	}
	one := KernelRecord(step, nowNanos, of(lease))
	for k, want := range map[string]string{"container.id": builderID, "buildkit.exec.id": execID, "qits.lease.id": lease} {
		if v, _ := one.Attribute(k); v != want {
			t.Fatalf("%s %s", k, v)
		}
	}
	if _, ok := one.Attribute("qits.lease.ids"); ok {
		t.Fatal("one lease is qits.lease.id")
	}
	several := KernelRecord(step, nowNanos, of(lease, other))
	if _, ok := several.Attribute("qits.lease.id"); ok {
		t.Fatal("several are qits.lease.ids")
	}
	if v, _ := several.Attribute("qits.lease.ids"); v != lease+","+other {
		t.Fatal(v)
	}
	cgroupfs, _ := ParseKmsg("3,211,970000000,-;" +
		strings.ReplaceAll(buildkitOOMKill, "/system.slice/docker-"+builderID+".scope", "/docker/"+builderID))
	fs := KernelRecord(cgroupfs, nowNanos, of(lease))
	for k, want := range map[string]string{"container.id": builderID, "buildkit.exec.id": execID, "qits.lease.id": lease} {
		if v, _ := fs.Attribute(k); v != want {
			t.Fatalf("cgroupfs %s %s", k, v)
		}
	}
	plain, _ := ParseKmsg("6,212,960000000,-;" + oomKill)
	if _, ok := KernelRecord(plain, nowNanos, of()).Attribute("buildkit.exec.id"); ok {
		t.Fatal("no step")
	}
}

func TestTheParserIgnoresContinuationsAndJunk(t *testing.T) {
	for _, junk := range []string{" SUBSYSTEM=memory", "", "no header at all", "x,1,2,-;text"} {
		if _, ok := ParseKmsg(junk); ok {
			t.Fatalf("%q parsed", junk)
		}
	}
	got, _ := ParseKmsg("30,5,77,-,caller=T1;a;b")
	eq(t, got, Kmsg{Priority: 30, Seq: 5, TimestampMicros: 77, Message: "a;b"})
}

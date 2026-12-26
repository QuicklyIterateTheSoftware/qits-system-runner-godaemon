package execs

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

func eq(t *testing.T, want, got any, why ...string) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("%v: want %#v, got %#v", why, want, got)
	}
}

func status(t *testing.T, want protocol.DockerStatus, r protocol.ExecResult) {
	t.Helper()
	if r.Status != want {
		t.Fatalf("want %s, got %s (%s)", want, r.Status, deref(r.Detail))
	}
}

func report(id string, s protocol.ExecState, rc *int, oom *bool, detail *string) protocol.ExecReport {
	return protocol.ExecReport{ExecID: id, State: s, ExitCode: rc, OOMKilled: oom, Detail: detail}
}

func exited(id string, rc int) protocol.ExecReport {
	return report(id, protocol.ExecStateExited, ptr(rc), ptr(false), nil)
}

// qits-3969: an ended command answers its log after its exit code was read.
func TestAnEndedCommandAnswersItsLogAfterItsExitCodeInAPreparerAndARequestsLease(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		for _, inPreparer := range []bool{true, false} {
			id := "two-r"
			if inPreparer {
				h.preparer()
				id = "two-p"
			} else {
				h.put(release(l1, nil))
			}
			status(t, protocol.StatusOK, h.start(id, nil, "sh", "-c", "sleep 2; echo two seconds in; echo why >&2; exit 2"))
			eq(t, exited(id, 2), h.awaitEnd(id))
			p := h.page(id, 0, false)
			status(t, protocol.StatusOK, p)
			eq(t, "two seconds in\nwhy\n", p.Text)
			eq(t, protocol.ExecStateExited, h.state(id).State, "the read changes nothing")
		}
		unknown := h.page("never-ran", 0, false)
		status(t, protocol.StatusNotFound, unknown)
		if !strings.HasPrefix(*unknown.Detail, "no exec ") {
			t.Fatal(*unknown.Detail)
		}
	})
}

func TestACommandRunsInItsWorkdirWithItsOwnEnvironmentAndEndsWithItsExitCode(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.preparer()
		env := map[string]string{"QITS_STEP_TOKEN": "step-token-abcdef", "PLAIN": "plain value with spaces",
			"UNICODE": "grün", "NEWLINE": "ends in a newline\n"}
		started := h.start("e1", env, "sh", "-c", "pwd; echo $PLAIN; echo $UNICODE; echo \"$1\";"+
			" printf '%s|' \"$NEWLINE\"; echo; echo $QITS_STEP_TOKEN;"+
			" echo ${QITS_TOKEN-no runner token}; echo oops >&2; exit 3", "argv", "Straße ü")
		status(t, protocol.StatusOK, started)
		eq(t, []protocol.ExecReport{{ExecID: "e1", State: protocol.ExecStateRunning}}, started.Execs)
		eq(t, 1, h.execs.Held(), "the step token is held, to redact it")
		eq(t, exited("e1", 3), h.awaitEnd("e1"))
		p := h.page("e1", 0, true)
		status(t, protocol.StatusOK, p)
		plain := "\nplain value with spaces\ngrün\nStraße ü\nends in a newline\n|\n"
		eq(t, h.work+plain+"***\nno runner token\noops\n", p.Text)
		if p.More {
			t.Fatal("more")
		}
		eq(t, int64(len(h.work+plain+"step-token-abcdef\nno runner token\noops\n")), *p.Offset, "the cursor counts the log's bytes")
		after := h.page("e1", *p.Offset, true)
		eq(t, "", after.Text)
		eq(t, *p.Offset, *after.Offset)
		if strings.Contains(h.read(h.ed("e1")+"/log"), "***") {
			t.Fatal("the file is the log")
		}
		for _, f := range []string{"oom0", "exit", "pid"} {
			if strings.Contains(h.read(h.ed("e1")+"/"+f), "step-token") {
				t.Fatal(f)
			}
		}
		argv := h.read(h.calls)
		for _, no := range []string{"step-token-abcdef", "plain value", "Straße", h.work} {
			if strings.Contains(argv, no) {
				t.Fatalf("%q on a docker command line", no)
			}
		}
		eq(t, "rwx--x--x", perms(t, h.ed("e1")), "others enter it and read its states")
		eq(t, "rw-------", perms(t, h.ed("e1")+"/log"), "only its user reads its log")
		eq(t, "rw-r--r--", perms(t, h.ed("e1")+"/exit"))
	})
}

func TestARequestsContainerTakesASecretTooAndRunsAsItsOwnUser(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		status(t, protocol.StatusOK, h.start("s1", map[string]string{"QITS_STEP_TOKEN": "step-token-abcdef"}, "true"))
		calls := h.read(h.calls)
		if strings.Contains(calls, "-u") || strings.Contains(calls, "step-token-abcdef") {
			t.Fatal(calls)
		}
		h.awaitEnd("s1")
	})
}

func TestAPreparerCommandRunsInItsRequestsDirectoryOrInTmp(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.preparer()
		status(t, protocol.StatusOK, h.ask(ask{op: protocol.ExecStart, execID: "p4", argv: []string{"pwd"}}))
		h.awaitEnd("p4")
		eq(t, "/tmp\n", h.page("p4", 0, false).Text)
		status(t, protocol.StatusOK, h.ask(ask{op: protocol.ExecStart, execID: "p5", argv: []string{"pwd"}, workKey: "rel-b"}))
		h.awaitEnd("p5")
		if !strings.Contains(h.page("p5", 0, false).Text, "cannot enter /work/rel-b") {
			t.Fatal("a request's command runs in its directory")
		}
		status(t, protocol.StatusOK, h.ask(ask{op: protocol.ExecStart, execID: "p6", argv: []string{"sleep", "30"}, workKey: "rel-b"}))
		status(t, protocol.StatusOK, h.ask(ask{op: protocol.ExecStart, execID: "p7", argv: []string{"true"}, workKey: "rel-b"}))
		status(t, protocol.StatusOK, h.cancel("p6"))
	})
}

func TestAPreparerCommandNamesOnlyAWellFormedWorkKeyHeldOnThisTarget(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.preparer()
		for _, key := range []string{"rel-../x", "rel-a/b", "ws-1", "rel-", "rel-.git"} {
			r := h.ask(ask{op: protocol.ExecStart, execID: "k1", argv: []string{"true"}, workKey: key})
			status(t, protocol.StatusRefused, r)
			if !strings.Contains(*r.Detail, "not a release work key") {
				t.Fatal(*r.Detail)
			}
		}
		missing := h.ask(ask{op: protocol.ExecStart, execID: "k1", argv: []string{"true"}, workKey: "rel-other"})
		status(t, protocol.StatusRefused, missing)
		if !strings.Contains(*missing.Detail, "not held on this target") {
			t.Fatal(*missing.Detail)
		}
		if exists(h.ed("k1")) {
			t.Fatal("started")
		}
		h.put(release(l1, nil))
		status(t, protocol.StatusOK, h.ask(ask{op: protocol.ExecStart, execID: "k2", argv: []string{"true"}, workdir: h.work, workKey: "rel-other"}))
		h.awaitEnd("k2")
	})
}

func TestAStatesReadThatFailsIsAFailedAnswer(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.start("f0", nil, "true")
		h.writeFile(h.failSt, "")
		s := h.states("f0")
		status(t, protocol.StatusFailed, s)
		if !strings.Contains(*s.Detail, "states were not read") {
			t.Fatal(*s.Detail)
		}
	})
}

func TestALogStartedWithASecretTheRunnerNoLongerHoldsIsWithheld(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.preparer()
		h.start("w1", map[string]string{"QITS_STEP_TOKEN": "step-token-abcdef"}, "sh", "-c", "echo $QITS_STEP_TOKEN")
		h.awaitEnd("w1")
		restarted := h.newExecs(filepath.Join(h.dir, "docker"), func(*Deps) {})
		zero := int64(0)
		for _, secretEnv := range []*bool{ptr(true), nil} {
			r := restarted.Exec(context.Background(), protocol.Exec{RequestID: "x", Op: protocol.ExecLogPage, LeaseID: l1,
				ExecID: ptr("w1"), Offset: &zero, SecretEnv: secretEnv})
			status(t, protocol.StatusRefused, r)
			if !strings.Contains(*r.Detail, "withheld") {
				t.Fatal(*r.Detail)
			}
		}
		r := restarted.Exec(context.Background(), protocol.Exec{RequestID: "x", Op: protocol.ExecLogPage, LeaseID: l1,
			ExecID: ptr("w1"), Offset: &zero, SecretEnv: ptr(false)})
		status(t, protocol.StatusOK, r)
		status(t, protocol.StatusOK, h.page("w1", 0, true))
	})
}

// qits-4809: the stand-in of a lease this runner cannot read has no spec, so no secrets to redact.
func TestALogOfALeaseWithoutAReadableSpecIsWithheld(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.start("u1", nil, "sh", "-c", "echo "+secret)
		h.awaitEnd("u1")
		e, _ := h.entry(l1)
		e.Spec = nil
		h.put(e)
		zero := int64(0)
		r := h.execs.Exec(context.Background(), protocol.Exec{RequestID: "x", Op: protocol.ExecLogPage, LeaseID: l1,
			ExecID: ptr("u1"), Offset: &zero, SecretEnv: ptr(false)})
		status(t, protocol.StatusRefused, r)
		if !strings.Contains(*r.Detail, "withheld") {
			t.Fatal(*r.Detail)
		}
	})
}

func TestASecretIsRedactedAcrossPageBoundariesAndFromAnyOffset(t *testing.T) {
	s := []byte("page-boundary-secret")
	log := bytes.Repeat([]byte("a"), PageBytes+100)
	at := PageBytes - 5
	copy(log[at:], s)
	first := Cut(log, 0, 0, int64(len(log)), [][]byte{s})
	if !strings.HasSuffix(first.Text, "***") || strings.Contains(first.Text, "page-") {
		t.Fatal("not cut inside the secret")
	}
	eq(t, int64(at+len(s)), first.Next, "the page takes the whole secret")
	if !first.More {
		t.Fatal("more")
	}
	offset := at + 7
	from := offset - (len(s) - 1)
	inside := Cut(log[from:], offset-from, int64(from), int64(len(log)), [][]byte{s})
	if !strings.HasPrefix(inside.Text, "***") || strings.Contains(inside.Text, "secret") {
		t.Fatal(inside.Text[:30])
	}
	lines := []byte("one\ntwo page-boundary-secret\nthree\n")
	whole := Cut(lines, 0, 0, int64(len(lines)), [][]byte{s, {}})
	eq(t, "one\ntwo ***\nthree\n", whole.Text)
	if whole.More {
		t.Fatal("more")
	}
	past := Cut(lines, len(lines), 0, int64(len(lines)), [][]byte{s})
	eq(t, "", past.Text)
	eq(t, int64(len(lines)), past.Next)
}

func TestASecretWithNonASCIIBytesIsRedactedOnAPageAndAcrossItsEdge(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		value := "tökén-ßecret-ü"
		status(t, protocol.StatusOK, h.start("u1", map[string]string{"QITS_STEP_TOKEN": value}, "sh", "-c", "echo \"před $QITS_STEP_TOKEN po\""))
		eq(t, exited("u1", 0), h.awaitEnd("u1"))
		eq(t, "před *** po\n", h.page("u1", 0, true).Text)
	})
	s := []byte("tökén-ßecret-ü")
	log := bytes.Repeat([]byte("a"), PageBytes+100)
	at := PageBytes - 3
	copy(log[at:], s)
	first := Cut(log, 0, 0, int64(len(log)), [][]byte{s})
	if !strings.HasSuffix(first.Text, "a***") {
		t.Fatal("the page takes the whole secret, not half a ö")
	}
	eq(t, int64(at+len(s)), first.Next)
	inside := Cut(log[at:], 2, int64(at), int64(len(log)), [][]byte{s})
	if !strings.HasPrefix(inside.Text, "***a") || strings.Contains(inside.Text, "�") {
		t.Fatal(inside.Text[:10])
	}
}

func TestALongLineIsCutBetweenCharactersNeverInsideOne(t *testing.T) {
	log := bytes.Repeat([]byte("a"), PageBytes+10)
	copy(log[PageBytes-1:], "ü")
	p := Cut(log, 0, 0, int64(len(log)), nil)
	eq(t, int64(PageBytes-1), p.Next, "the ü comes whole with the next page")
	if !p.More {
		t.Fatal("more")
	}
	if !strings.HasPrefix(Cut(log[p.Next:], 0, p.Next, int64(len(log)), nil).Text, "ü") {
		t.Fatal("ü")
	}
	cont := bytes.Repeat([]byte{0x80}, PageBytes+4)
	eq(t, int64(PageBytes), Cut(cont, 0, 0, int64(len(cont)), nil).Next, "a page of no whole character still moves on")
}

func TestTheWorkdirCommandAndEnvironmentGoOnStdinAsASCIIBase64Lines(t *testing.T) {
	env := map[string]string{"A": "x y", "B": "", "C": "ü"}
	eq(t, "@w L3c=\n@a ZWNobw==\n@a w7w=\nA=eCB5\nB=\nC=w7w=\n", StdinOf(env, nil, "/w", []string{"echo", "ü"}, false))
}

// ---- secrets as files (qits-3510) ----

func (h *harness) shmOf(execID string) string { return filepath.Join(h.shmRoot, "x."+execID) }

func needShm(t *testing.T, h *harness) {
	if h.shmRoot == "" {
		t.Skip("no /dev/shm here")
	}
}

func TestWithSecretFilesASecretIsAFileNamedByKeyFileAndInNoEnvironmentOrCommandLine(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		needShm(t, h)
		env := map[string]string{"QITS_STEP_TOKEN": "step-token-filed-0123456789", "PLAIN": "plain value"}
		ready, gofile := filepath.Join(h.dir, "ready"), filepath.Join(h.dir, "go")
		started := h.startFiles("sf1", env, "sh", "-c",
			"echo \"file=$QITS_STEP_TOKEN_FILE\"; echo \"var=${QITS_STEP_TOKEN-unset}\";"+
				" echo \"plain=$PLAIN\"; echo \"read=$(cat \"$QITS_STEP_TOKEN_FILE\")\";"+
				" : > "+ready+"; i=0; while [ ! -f "+gofile+" ] && [ $i -lt 400 ]; do sleep 0.05; i=$((i+1)); done")
		status(t, protocol.StatusOK, started)
		eq(t, 1, h.execs.Held())
		h.await(func() bool { return exists(ready) })
		secrets := h.shmOf("sf1")
		file := filepath.Join(secrets, "QITS_STEP_TOKEN")
		eq(t, "rwx------", perms(t, secrets))
		eq(t, "r--------", perms(t, file))
		eq(t, "step-token-filed-0123456789", h.read(file))
		eq(t, []string(nil), processesHolding("step-token-filed-0123456789"), "no process holds the value")
		if c := h.read(h.calls); strings.Contains(c, "step-token-filed") || strings.Contains(c, "c3RlcC10b2tlbi1maWxlZ") {
			t.Fatal("on a docker argv")
		}
		h.writeFile(gofile, "")
		eq(t, exited("sf1", 0), h.awaitEnd("sf1"))
		h.await(func() bool { return !exists(secrets) })
		eq(t, "file="+file+"\nvar=unset\nplain=plain value\nread=***\n", h.page("sf1", 0, true).Text)
	})
}

func TestWithSecretFilesAValueTheContainerCarriesIsUnsetToo(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		needShm(t, h)
		path := filepath.Join(h.dir, "docker")
		text := h.read(path)
		changed := strings.Replace(text, `exec env -i PATH="`, `exec env -i QITS_STEP_TOKEN=container-value-0123 PATH="`, 1)
		if changed == text {
			t.Fatal("the container's env")
		}
		writeExec(t, path, changed)
		h.startFiles("sf2", map[string]string{"QITS_STEP_TOKEN": "step-token-abcdef"}, "sh", "-c", "echo \"${QITS_STEP_TOKEN-unset}\"")
		h.awaitEnd("sf2")
		eq(t, "unset\n", h.page("sf2", 0, true).Text)
	})
}

func TestWithoutSecretFilesASecretIsInTheEnvironmentAsBeforeAndNoDirectoryIsMade(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		needShm(t, h)
		h.start("sf3", map[string]string{"QITS_STEP_TOKEN": "step-token-abcdef"}, "sh", "-c", "echo \"${QITS_STEP_TOKEN_FILE-none}\"")
		h.awaitEnd("sf3")
		eq(t, "none\n", h.page("sf3", 0, true).Text)
		if exists(h.shmOf("sf3")) {
			t.Fatal("a directory")
		}
	})
}

func TestACancelledCommandsSecretFilesAreRemoved(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		needShm(t, h)
		h.startFiles("sf4", map[string]string{"QITS_STEP_TOKEN": "step-token-abcdef"}, "sleep", "60")
		h.await(func() bool { return exists(filepath.Join(h.shmOf("sf4"), "QITS_STEP_TOKEN")) })
		status(t, protocol.StatusOK, h.cancel("sf4"))
		if exists(h.shmOf("sf4")) {
			t.Fatal("gone with the cancel")
		}
	})
}

func TestSecretFilesOutsideATmpfsAreRefusedWith73BeforeAnythingIsWritten(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		disk := filepath.Join(h.dir, "not-shm")
		must(t, os.MkdirAll(disk, 0o755))
		h.execs.d.Shm = filepath.Join(disk, "x.")
		r := h.startFiles("sf5", map[string]string{"QITS_STEP_TOKEN": "step-token-abcdef"}, "true")
		status(t, protocol.StatusRefused, r)
		if !strings.Contains(*r.Detail, "not a tmpfs") || !strings.Contains(*r.Detail, "was not started") {
			t.Fatal(*r.Detail)
		}
		if exists(filepath.Join(disk, "x.sf5")) || exists(h.ed("sf5")) {
			t.Fatal("written")
		}
		eq(t, 0, h.execs.Held())
		status(t, protocol.StatusOK, h.startFiles("sf6", map[string]string{"PLAIN": "x"}, "true"))
		h.awaitEnd("sf6")
	})
}

func TestASecretAndItsFileVariableBothNamedAreRefused(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		r := h.startFiles("sf7", map[string]string{"QITS_STEP_TOKEN": "step-token-abcdef", "QITS_STEP_TOKEN_FILE": "/elsewhere"}, "true")
		status(t, protocol.StatusRefused, r)
		if !strings.Contains(*r.Detail, "QITS_STEP_TOKEN_FILE") {
			t.Fatal(*r.Detail)
		}
	})
}

func TestWithSecretFilesASecretGoesOnStdinAsAnAtSLine(t *testing.T) {
	env := map[string]string{"A": "x y", "QITS_TOKEN": "t"}
	eq(t, "@w L3c=\n@a ZWNobw==\nA=eCB5\n@s QITS_TOKEN=dA==\n", StdinOf(env, nil, "/w", []string{"echo"}, true))
	eq(t, "@w L3c=\n@a ZWNobw==\nA=eCB5\nQITS_TOKEN=dA==\n", StdinOf(env, nil, "/w", []string{"echo"}, false))
	eq(t, "@w L3c=\n@u QITS_NODE_GIT_URL\n", StdinOf(nil, []string{"QITS_NODE_GIT_URL"}, "/w", nil, false))
}

func TestTheLeasesOwnSecretIsRedactedTooAndALongLogComesInWholeLinePages(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.start("e2", nil, "sh", "-c", "echo "+secret+"; i=0; while [ $i -lt 40000 ]; do echo line-$i; i=$((i+1)); done")
		h.awaitEnd("e2")
		fi, err := os.Stat(h.ed("e2") + "/log")
		must(t, err)
		size := fi.Size()
		if size <= PageBytes {
			t.Fatal(size)
		}
		first := h.ask(ask{op: protocol.ExecLogPage, execID: "e2"})
		if !first.More || !strings.HasPrefix(first.Text, "***\nline-0\n") || !strings.HasSuffix(first.Text, "\n") {
			t.Fatal(first.Text[:30])
		}
		second := h.ask(ask{op: protocol.ExecLogPage, execID: "e2", offset: first.Offset})
		if second.More || *second.Offset != size || !strings.HasSuffix(second.Text, "line-39999\n") {
			t.Fatal("second page")
		}
		eq(t, 40001, len(strings.Split(strings.TrimSuffix(first.Text+second.Text, "\n"), "\n")), "nothing lost or doubled")
	})
}

func TestACancelEndsTheCommandAndEveryProcessItStarted(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.start("e3", nil, "sh", "-c", "sleep 60 & sleep 60; echo never")
		h.await(func() bool { return exists(h.ed("e3") + "/pid") })
		eq(t, protocol.ExecStateRunning, h.state("e3").State)
		c := h.cancel("e3")
		status(t, protocol.StatusOK, c)
		eq(t, []protocol.ExecReport{report("e3", protocol.ExecStateCancelled, nil, nil, ptr("cancelled"))}, c.Execs)
		pid := strings.TrimSpace(h.read(h.ed("e3") + "/pid"))
		h.await(func() bool { return !exists("/proc/"+pid) || !alive(atoi(pid)) })
		if strings.Contains(h.read(h.ed("e3")+"/log"), "never") {
			t.Fatal("never")
		}
		eq(t, protocol.ExecStateCancelled, h.cancel("e3").Execs[0].State, "idempotent")
	})
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

// ---- what a smaller memory limit waits for (qits-4348) ----

func TestALookThatHangsIsGivenUpAndItsLeaseIsLeftAloneForAWhileButItsCommandsStart(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		hang := filepath.Join(h.dir, "hang")
		h.writeFile(hang, "")
		before := time.Now()
		look := make(chan string, 1)
		go func() { look <- h.waits() }()
		h.await(func() bool { return exists(h.calls) && h.looks() == 1 })
		status(t, protocol.StatusOK, h.start("meanwhile", nil, "true"))
		select {
		case <-look:
			t.Fatal("a START does not wait for a look")
		default:
		}
		if w := <-look; !strings.Contains(w, "could not be read") {
			t.Fatal(w)
		}
		if took := time.Since(before); took > 10*time.Second {
			t.Fatal(took)
		}
		must(t, os.Remove(hang))
		eq(t, "the last look into it timed out", h.waits())
		eq(t, 1, h.looks(), "docker is not asked again yet")
		h.awaitEnd("meanwhile")
	})
}

func TestALookAllowsNoLongerALimitOnceACommandStarted(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		set := 0
		look := h.execs.Look(context.Background(), l1, "c1", idle, true, false)
		if look.Waits != nil {
			t.Fatal(look.Waits)
		}
		h.start("since", nil, "true")
		eq(t, &ShrinkWait{Why: "a command started in it", ByWork: true}, h.execs.Set(l1, look, func() { set++ }))
		old := Look{Kept: true, Starts: look.Starts + 1, At: time.Now().Add(-LookValid - time.Millisecond)}
		if h.execs.Set(l1, old, func() { set++ }) == nil {
			t.Fatal("too old")
		}
		eq(t, 0, set)
		h.awaitEnd("since")
	})
}

func TestWhatAnEndedCommandLeftBehindIsEndedOnlyWhenItHoldsAShrink(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		left := h.leaveBehind("ended", "")
		unmarked := h.leaveBehind("unmarked", "env -u QITS_EXEC_DIR")
		unknown := h.leaveBehind("unknown", "env QITS_EXEC_DIR="+h.base+"nobody")
		lookalike := h.leaveBehind("lookalike", "env -u QITS_EXEC_DIR OTHER=\"a\nQITS_EXEC_DIR="+h.ed("ended")+"\"")
		h.using(20)
		eq(t, "", h.clearing())
		if !alive(left) {
			t.Fatal("a later step may use it")
		}
		cg := h.using(500)
		if h.waits() == "" || !alive(left) {
			t.Fatal("an estate's look ends nothing")
		}
		looks := h.looks()
		if !strings.Contains(h.clearing(), "cannot be reclaimed") {
			t.Fatal("still held")
		}
		if !h.log.has(func(l string) bool {
			return strings.Contains(l, "ended 1 process(es) that exec ended left behind in lease "+l1)
		}) {
			t.Fatal(h.log.lines)
		}
		eq(t, looks+2, h.looks(), "looked at again after it")
		if alive(left) {
			t.Fatal("left")
		}
		if !alive(unmarked) || !alive(unknown) || !alive(lookalike) {
			t.Fatal("only a marked process of an ended command here")
		}
		h.writeFile(filepath.Join(cg, "memory.current"), strconv.FormatInt(4<<20, 10)+"\n")
		eq(t, "", h.clearing())
	})
}

func TestNothingIsEndedWhileACommandRunsOrInALeaseThatIsNoReleaseLease(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		left := h.leaveBehind("ended", "")
		h.using(500)
		gofile := filepath.Join(h.dir, "go")
		h.start("runs", nil, "sh", "-c", "while [ ! -f \"$1\" ]; do sleep 0.05; done", "x", gofile)
		running := h.pidIn(h.ed("runs") + "/pid")
		if h.clearing() == "" || !alive(left) || !alive(running) {
			t.Fatal("the command that runs may use it")
		}
		h.writeFile(gofile, "")
		h.awaitEnd("runs")
		rel, _ := h.entry(l1)
		ws := rel
		ws.SlotType = protocol.SlotWorkspace
		ws.WorkVolume = ptr("ws-1")
		h.put(ws)
		if h.clearing() == "" || !alive(left) {
			t.Fatal("no release lease")
		}
		h.put(rel)
		if h.clearing() == "" || alive(left) {
			t.Fatal("ended")
		}
	})
}

func TestTheScriptThatEndsLeftoversRefusesWhileACommandRuns(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		left := h.leaveBehind("ended", "")
		h.start("runs", nil, "sleep", "300")
		h.mineIn(h.ed("runs") + "/pid")
		eq(t, "busy\ndone\n", h.runScript(Leftovers, h.base, "2", "1"))
		if !alive(left) {
			t.Fatal("left")
		}
		h.cancel("runs")
	})
}

func TestWhatIgnoresTheTermIsKilled(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		file := filepath.Join(h.dir, "deaf-left")
		h.start("deafleft", nil, "sh", "-c", "(setsid sh -c \"$1\" &)", "x",
			"trap '' TERM; echo $$ > "+file+"; while :; do sleep 0.1; done")
		pid := h.mineIn(file)
		h.awaitEnd("deafleft")
		h.using(500)
		h.clearing()
		if alive(pid) {
			t.Fatal("alive")
		}
	})
}

func TestACancelEndsAProcessThatDetachedBefore(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		file := filepath.Join(h.dir, "detached")
		h.start("parent", nil, "sh", "-c", "(setsid sh -c \"$1\" &); sleep 300", "x", stays(file))
		pid := h.mineIn(file)
		lead := h.pidIn(h.ed("parent") + "/pid")
		h.await(func() bool { return parentOf(pid) != lead })
		bystander := h.leaveBehind("other", "")
		h.cancel("parent")
		if alive(pid) {
			t.Fatal("detached")
		}
		if !alive(bystander) {
			t.Fatal("another command's process is not this cancel's")
		}
		if !exists(h.ed("parent") + "/gone") {
			t.Fatal("gone")
		}
	})
}

func parentOf(pid int) int {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return -1
	}
	s := string(b)
	f := strings.Fields(s[strings.LastIndex(s, ") ")+2:])
	if len(f) < 2 {
		return -1
	}
	return atoi(f[1])
}

func TestPagesNotYetWrittenAreWrittenWhenTheyAloneHoldAShrink(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		cg := h.using(900)
		synced := filepath.Join(h.dir, "synced")
		h.execs.d.Work = h.work
		clean := filepath.Join(h.dir, "clean")
		memoryStat(h, cg, 860, 0)
		must(t, os.Rename(filepath.Join(cg, "memory.stat"), clean))
		memoryStat(h, cg, 860, 400)
		writeExec(t, filepath.Join(h.dir, "bin", "sync"), "#!/bin/sh\necho \"$*\" >> "+synced+"\nsleep 1\ncat "+clean+" > "+filepath.Join(cg, "memory.stat")+"\n")
		left := h.leaveBehind("ended", "")
		if h.waits() == "" || exists(synced) {
			t.Fatal("an estate's look does not wait for a sync")
		}
		eq(t, "", h.clearing())
		eq(t, "-f "+h.work+"\n", h.read(synced))
		if !alive(left) {
			t.Fatal("nothing is ended for what a sync solves")
		}
	})
}

func TestASmallerLimitLeavesAMarginAndAnIdleContainerStillFits(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.using(4)
		eq(t, "", h.waits())
		h.using(96)
		eq(t, "", h.waits())
		h.using(97)
		if h.waits() == "" {
			t.Fatal("31 MiB free is too little")
		}
	})
}

func TestAHeldShrinkWaitsForTheCommandThatStartedUnderTheLargerLimit(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		cg := h.cgroup()
		gofile := filepath.Join(h.dir, "go")
		set := 0
		h.writeFile(filepath.Join(cg, "memory.max"), strconv.FormatInt(2048<<20, 10)+"\n")
		h.start("big", nil, "sh", "-c", "while [ ! -f \"$1\" ]; do sleep 0.05; done", "x", gofile)
		h.writeFile(filepath.Join(cg, "memory.max"), strconv.FormatInt(idle, 10)+"\n")
		h.await(func() bool { return exists(h.ed("big") + "/pid") })
		eq(t, &ShrinkWait{Why: "exec big started under a larger limit", ByWork: true}, h.heldShrinkOn(h.execs, &set))
		eq(t, 0, set)
		eq(t, "", h.waits(), "an ordinary shrink does not wait for it")
		h.writeFile(gofile, "")
		h.awaitEnd("big")
		eq(t, (*ShrinkWait)(nil), h.heldShrinkOn(h.execs, &set))
		eq(t, 1, set, "applied once it ended")
	})
}

func TestAHeldShrinkDoesNotWaitForACommandThatStartedUnderNoMoreThanIt(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		cg := h.cgroup()
		set := 0
		h.writeFile(filepath.Join(cg, "memory.max"), strconv.FormatInt(idle, 10)+"\n")
		h.start("small", nil, "sleep", "300")
		h.await(func() bool { return exists(h.ed("small") + "/pid") })
		eq(t, (*ShrinkWait)(nil), h.heldShrinkOn(h.execs, &set))
		eq(t, 1, set)
		must(t, os.Remove(h.ed("small")+"/limit"))
		if w := h.heldShrinkOn(h.execs, &set); w == nil || !w.ByWork {
			t.Fatal("a limit nobody noted may have been more")
		}
		eq(t, 1, set)
		h.cancel("small")
		eq(t, (*ShrinkWait)(nil), h.heldShrinkOn(h.execs, &set))
	})
}

func TestAHeldShrinkIsNotSetWhileACommandStarts(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		starting, started := make(chan struct{}), make(chan struct{})
		var once sync.Once
		slow := h.newExecs(filepath.Join(h.dir, "docker"), func(d *Deps) {
			d.RunStdin = func(context.Context, []string, string, time.Duration) runner.DockerResult {
				once.Do(func() { close(starting) })
				<-started
				return runner.DockerResult{}
			}
		})
		set := 0
		done := make(chan protocol.ExecResult, 1)
		go func() {
			done <- h.askOn(slow, ask{op: protocol.ExecStart, execID: "s1", argv: []string{"true"}})
		}()
		<-starting
		eq(t, &ShrinkWait{Why: "a command starts in it", ByWork: true}, h.heldShrinkOn(slow, &set))
		close(started)
		status(t, protocol.StatusOK, <-done)
		eq(t, (*ShrinkWait)(nil), h.heldShrinkOn(slow, &set))
		eq(t, 1, set)
	})
}

func TestAShrinkWaitsForACancelledCommandsChildrenThatEndLate(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		group, own := filepath.Join(h.dir, "group-pid"), filepath.Join(h.dir, "own-pid")
		late := "trap 'sleep 2; exit 0' TERM; echo $$ > %s; while :; do sleep 0.1; done"
		h.start("late", nil, "sh", "-c", "sh -c \"$1\" & setsid sh -c \"$2\" & wait", "x",
			strings.Replace(late, "%s", group, 1), strings.Replace(late, "%s", own, 1))
		groupPid, ownPid := h.pidIn(group), h.pidIn(own)
		eq(t, "", h.waits(), "a running command that was not cancelled is no reason")
		done := make(chan protocol.ExecResult, 1)
		go func() { done <- h.cancel("late") }()
		h.await(func() bool { return exists(h.ed("late") + "/cancelled") })
		eq(t, protocol.ExecStateCancelled, h.state("late").State, "qits-system hears of it at once")
		if w := h.waits(); !strings.Contains(w, "cancelled exec late still has") {
			t.Fatal(w)
		}
		status(t, protocol.StatusOK, <-done)
		if alive(groupPid) || alive(ownPid) {
			t.Fatal("the cancel answers once they are gone")
		}
		eq(t, "", h.waits())
	})
}

func TestACancelKillsAChildInItsOwnSessionThatIgnoresTheTerm(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		own := filepath.Join(h.dir, "deaf-pid")
		h.start("deaf", nil, "sh", "-c", "setsid sh -c \"$1\" & wait", "x",
			"trap '' TERM; echo $$ > "+own+"; while :; do sleep 0.1; done")
		pid := h.pidIn(own)
		h.cancel("deaf")
		if alive(pid) {
			t.Fatal("alive")
		}
		eq(t, "", h.waits())
	})
}

func TestACancelledCommandThatNeverEndsKeepsTheMemoryWithAWarningUntilItIsGone(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.start("never", nil, "sleep", "300")
		pid := h.pidIn(h.ed("never") + "/pid")
		immortal := filepath.Join(h.dir, "immortal")
		h.writeFile(immortal, "")
		before := time.Now()
		c := h.cancel("never")
		if took := time.Since(before); took >= 14*time.Second {
			t.Fatalf("qits-system waits 15 s, the cancel took %s", took)
		}
		status(t, protocol.StatusOK, c)
		if !h.log.has(func(l string) bool {
			return strings.HasPrefix(l, "WARN") && strings.Contains(l, "never") && strings.Contains(l, "outlived")
		}) {
			t.Fatal(h.log.lines)
		}
		if w := h.waits(); !strings.Contains(w, "cancelled exec never still has 2 process") {
			t.Fatal(w)
		}
		must(t, os.Remove(immortal))
		h.cancel("never")
		if alive(pid) {
			t.Fatal("alive")
		}
		eq(t, "", h.waits())
	})
}

func TestAShrinkNeverGoesBelowTheMemoryTheKernelCannotReclaim(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		cg := h.cgroup()
		h.writeFile(filepath.Join(cg, "memory.current"), strconv.FormatInt(900<<20, 10)+"\n")
		memoryStat(h, cg, 800, 0)
		eq(t, "", h.waits(), "page cache is no reason")
		memoryStat(h, cg, 800, 100)
		eq(t, strconv.FormatInt(180<<20, 10)+" bytes in use cannot be reclaimed", h.waits())
		memoryStat(h, cg, 300, 0)
		if h.waits() == "" {
			t.Fatal("a tmpfs file")
		}
	})
}

func TestALookThatFailsIsAReasonNotToShrink(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.writeFile(h.fail, "")
		if w := h.waits(); !strings.Contains(w, "could not be read") {
			t.Fatal(w)
		}
	})
}

func TestACancelOfACommandThatEndedChangesNothing(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.start("e4", nil, "true")
		h.awaitEnd("e4")
		eq(t, exited("e4", 0), h.cancel("e4").Execs[0])
	})
}

func TestAnIDTakenIsRefusedAndAWorkdirThatIsNotThereEndsWith126(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.start("e5", nil, "true")
		twice := h.start("e5", nil, "true")
		status(t, protocol.StatusRefused, twice)
		if !strings.Contains(*twice.Detail, "exists already") {
			t.Fatal(*twice.Detail)
		}
		h.ask(ask{op: protocol.ExecStart, execID: "e6", argv: []string{"true"}, workdir: "/no/such/dir"})
		eq(t, ptr(126), h.awaitEnd("e6").ExitCode)
		if !strings.Contains(h.page("e6", 0, false).Text, "cannot enter /no/such/dir") {
			t.Fatal("126")
		}
	})
}

func TestTheDefaultWorkdirOfARequestsContainerIsWhereThePreparerSeesItsDirectory(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.ask(ask{op: protocol.ExecStart, execID: "e7", argv: []string{"pwd"}})
		h.awaitEnd("e7")
		seven := h.page("e7", 0, false).Text
		if seven != "/work/rel-r1\n" && !strings.Contains(seven, "cannot enter /work/rel-r1\n") {
			t.Fatal(seven)
		}
	})
}

func TestTheWorkdirOfARequestsLeaseWhoseKeyIsNoReleaseKeyIsTheWorkspace(t *testing.T) {
	odd := release(l1, nil)
	noKey, badKey := odd, odd
	noKey.WorkVolume = nil
	badKey.WorkVolume = ptr("rel-../x")
	start := protocol.Exec{Op: protocol.ExecStart, LeaseID: l1, ExecID: ptr("w"), Argv: []string{"pwd"}}
	eq(t, "/work/rel-r1", WorkdirOf(start, odd))
	eq(t, "/workspace", WorkdirOf(start, noKey))
	eq(t, "/workspace", WorkdirOf(start, badKey))
	prep := release(l1, ptr(protocol.RolePreparer))
	eq(t, "/tmp", WorkdirOf(start, prep))
	start.WorkVolume = ptr("rel-a")
	eq(t, "/work/rel-a", WorkdirOf(start, prep))
}

func TestAShellThatDiedWithoutAnExitRecordIsFailed(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.start("e9", nil, "sleep", "60")
		pid := strconv.Itoa(h.pidIn(h.ed("e9") + "/pid"))
		_ = exec.Command("kill", "-KILL", "--", "-"+pid).Run()
		_ = exec.Command("kill", "-KILL", pid).Run()
		f := h.awaitEnd("e9")
		eq(t, protocol.ExecStateFailed, f.State)
		if f.ExitCode != nil {
			t.Fatal(*f.ExitCode)
		}
	})
}

// statesWhile is States of a command whose process is gone, with between run
// after its pid was read, before the second look (qits-4727).
func (h *harness) statesWhile(between string) string {
	h.t.Helper()
	d := filepath.Join(h.work, "race-e1")
	must(h.t, os.MkdirAll(d, 0o755))
	gone := exec.Command("true")
	must(h.t, gone.Run())
	h.writeFile(filepath.Join(d, "pid"), strconv.Itoa(gone.Process.Pid)+"\n")
	h.writeFile(filepath.Join(d, "oom0"), "0\n")
	read := `read -r pid _ < "$d/pid"`
	if !strings.Contains(States, read) {
		h.t.Fatal("the place between the two looks")
	}
	return h.runScript(strings.Replace(States, read, read+"\n"+between, 1), filepath.Join(h.work, "race-"), "e1")
}

func TestACommandThatEndsDuringTheLookIsToldByItsExitCode(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		r := ParseStates(h.statesWhile(`echo '3 0' > "$d/exit"`))[0]
		eq(t, protocol.ExecStateExited, r.State)
		eq(t, ptr(3), r.ExitCode)
	})
}

func TestACommandGoneWithoutAnExitCodeHasFailed(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		eq(t, protocol.ExecStateFailed, ParseStates(h.statesWhile(":"))[0].State)
	})
}

func TestACommandCancelledDuringTheLookIsCancelled(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		eq(t, protocol.ExecStateCancelled, ParseStates(h.statesWhile(`: > "$d/cancelled"`))[0].State)
	})
}

// An empty exit file, as a power loss leaves one, was read as exit code 0.
func TestAnExitFileWithoutANumberIsNoSuccess(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		eq(t, protocol.ExecStateFailed, ParseStates(h.statesWhile(`: > "$d/exit"`))[0].State)
		h.writeFile(filepath.Join(h.work, "race-e1", "exit"), "")
		eq(t, protocol.ExecStateFailed, ParseStates(h.runScript(Wait, filepath.Join(h.work, "race-"), "e1"))[0].State)
	})
}

func TestWhatIsNotARunningReleaseLeaseOrAKnownCommandIsNotFound(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		status(t, protocol.StatusNotFound, h.ask(ask{op: protocol.ExecStates, lease: "other"}))
		h.put(protocol.LeaseEntry{LeaseID: "ended", SlotType: protocol.SlotRelease, Desired: protocol.DesiredEnded})
		status(t, protocol.StatusNotFound, h.ask(ask{op: protocol.ExecStates, lease: "ended"}))
		h.put(protocol.LeaseEntry{LeaseID: "ws", SlotType: protocol.SlotWorkspace, Desired: protocol.DesiredRunning,
			Spec: &protocol.LeaseSpec{Image: image, User: ptr("1000")}, SpecHash: ptr("h"), WorkVolume: ptr("ws-1")})
		status(t, protocol.StatusNotFound, h.ask(ask{op: protocol.ExecStates, lease: "ws"}))
		status(t, protocol.StatusNotFound, h.page("nope", 0, false))
		status(t, protocol.StatusNotFound, h.cancel("nope"))
		eq(t, []protocol.ExecReport{}, h.ask(ask{op: protocol.ExecStates}).Execs, "none asked")
		eq(t, []protocol.ExecReport{}, h.states("e1").Execs, "none yet")
		h.writeFile(h.inspect, "c1|exited|0|"+l1+"|RELEASE|h|m|false|null|0|net |0\n")
		stopped := h.start("e10", nil, "true")
		status(t, protocol.StatusNotFound, stopped)
		if !strings.Contains(*stopped.Detail, "no running container") {
			t.Fatal(*stopped.Detail)
		}
		h.writeFile(h.inspect, "")
		status(t, protocol.StatusNotFound, h.start("e10", nil, "true"))
	})
}

func TestAnIDAKeyAWorkdirOrACommandItCannotTakeIsRefused(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		status(t, protocol.StatusRefused, h.start("../x", nil, "true"))
		status(t, protocol.StatusRefused, h.start("e1", map[string]string{"A-B": "x"}, "true"))
		status(t, protocol.StatusRefused, h.ask(ask{op: protocol.ExecStart, execID: "e1", argv: []string{"true"}, workdir: "relative"}))
		status(t, protocol.StatusRefused, h.start("e1", nil, "echo", "a\x00b"))
		status(t, protocol.StatusRefused, h.start("e1", map[string]string{"A": "a\x00b"}, "true"))
		status(t, protocol.StatusRefused, h.states("n1", "../x"))
	})
}

func TestDockerThatFailsIsAFailedAnswer(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.start("e11", nil, "true")
		h.awaitEnd("e11")
		h.writeFile(h.fail, "")
		for _, r := range []protocol.ExecResult{h.start("e12", nil, "true"), h.states("e11"), h.page("e11", 0, false), h.cancel("e11")} {
			status(t, protocol.StatusFailed, r)
		}
	})
}

func TestDockerExecThatFailsAfterTheInspectIsAFailedAnswer(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		path := filepath.Join(h.dir, "docker2")
		writeExec(t, path, "#!/bin/sh\ncase \"$1\" in\n  inspect) cat \""+h.inspect+"\"; exit 0 ;;\n  exec) echo \"exec broke\" >&2; exit 1 ;;\nesac\n")
		broken := h.newExecs(path, func(*Deps) {})
		zero := int64(0)
		for _, op := range []protocol.ExecOp{protocol.ExecStart, protocol.ExecStates, protocol.ExecLogPage, protocol.ExecCancel} {
			r := broken.Exec(context.Background(), protocol.Exec{RequestID: "x", Op: op, LeaseID: l1, ExecID: ptr("e1"),
				Argv: []string{"true"}, Env: map[string]string{}, Offset: &zero, SecretEnv: ptr(false), ExecIDs: []string{"e1"}})
			status(t, protocol.StatusFailed, r)
			if !strings.Contains(*r.Detail, "exec broke") {
				t.Fatal(op, *r.Detail)
			}
		}
	})
}

func TestAnUnreadableLogSizeIsAFailedAnswer(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		must(t, os.MkdirAll(h.ed("bad"), 0o755))
		path := filepath.Join(h.dir, "docker3")
		writeExec(t, path, "#!/bin/sh\ncase \"$1\" in\n  inspect) cat \""+h.inspect+"\"; exit 0 ;;\n  exec) case \"$*\" in *\"for id in\"*) echo \"bad 1000 RUNNING\" ;; *) echo \"not a number\" ;; esac\n    exit 0 ;;\nesac\n")
		odd := h.newExecs(path, func(*Deps) {})
		zero := int64(0)
		r := odd.Exec(context.Background(), protocol.Exec{RequestID: "x", Op: protocol.ExecLogPage, LeaseID: l1, ExecID: ptr("bad"), Offset: &zero, SecretEnv: ptr(false)})
		status(t, protocol.StatusFailed, r)
	})
}

func TestACommandRunsUnderUmask022AndItsStateFilesAreReadable(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.preparer()
		h.start("m1", nil, "sh", "-c", "echo t > own-file; mkdir own-dir")
		h.awaitEnd("m1")
		eq(t, "rw-r--r--", perms(t, filepath.Join(h.work, "own-file")))
		eq(t, "rwxr-xr-x", perms(t, filepath.Join(h.work, "own-dir")))
		eq(t, "rw-------", perms(t, h.ed("m1")+"/log"))
		for _, f := range []string{"oom0", "pid", "exit"} {
			eq(t, "rw-r--r--", perms(t, h.ed("m1")+"/"+f), f)
		}
	})
}

func TestOnlyTheCommandsQitsSystemNamesAreReportedAndAStateFileAddsNoLine(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		must(t, os.MkdirAll(h.ed("forged"), 0o755))
		h.writeFile(h.ed("forged")+"/exit", "0 0\n")
		h.start("n1", nil, "true")
		h.awaitEnd("n1")
		h.writeFile(h.ed("n1")+"/oom0", "0\nforged 1000 EXITED 0 0 0\n")
		r := h.states("n1")
		eq(t, 1, len(r.Execs))
		eq(t, "n1", r.Execs[0].ExecID)
		two := h.states("n1", "nope")
		eq(t, []protocol.ExecReport{exited("n1", 0)}, two.Execs, "an id without a directory is not there")
	})
}

func TestTheStatesAreReadLineByLineAndAnOOMKillIsAnExitWith137AndARisenCount(t *testing.T) {
	reports := ParseStates("b 1 EXITED 137 2 3\na 1 EXITED 137 2 2\nc 1 EXITED x y z\nd 1 CANCELLED\ne 1 FAILED\n" +
		"f 1 RUNNING\ng 1 LOST\n../h 1 RUNNING\nj x RUNNING\nlonely 1\n\ni 1 EXITED\n")
	eq(t, []protocol.ExecReport{
		exited("a", 137),
		report("b", protocol.ExecStateExited, ptr(137), ptr(true), ptr("the kernel's OOM killer ended it: the lease's memory was too small")),
		report("c", protocol.ExecStateExited, nil, ptr(false), nil),
		report("d", protocol.ExecStateCancelled, nil, nil, ptr("cancelled")),
		report("e", protocol.ExecStateFailed, nil, nil, ptr("its shell ended without an exit code")),
		report("f", protocol.ExecStateRunning, nil, nil, nil),
		report("i", protocol.ExecStateExited, nil, ptr(false), nil),
	}, reports)
	eq(t, []protocol.ExecReport(nil), ParseStates(""))
}

func TestSecretsAreTheLongValuesOfSecretKeysAndAreKeptWhileTheirLeaseRuns(t *testing.T) {
	eq(t, []string{"long-enough-token"}, SecretsOf(map[string]string{"QITS_TOKEN": "long-enough-token", "API_TOKEN": "short", "PLAIN": "not-a-secret-value"}))
	shells(t, func(t *testing.T, h *harness) {
		h.preparer()
		h.start("e13", map[string]string{"QITS_TOKEN": "long-enough-token"}, "true")
		eq(t, 1, h.execs.Held())
		h.execs.Retain([]string{l1})
		eq(t, 1, h.execs.Held())
		h.execs.Retain(nil)
		eq(t, 0, h.execs.Held(), "forgotten when the lease ends")
		h.awaitEnd("e13")
	})
}

func nodeArtifacts(gateway string) map[string]string {
	registry := "http://" + gateway + ":47380/artifacts/registry"
	return map[string]string{
		"QITS_MAVEN_REPOSITORY_URL": registry + "/artifacts/maven/maven",
		"QITS_MAVEN_CENTRAL_URL":    registry + "/artifacts/maven/central",
		"QITS_MAVEN_GOOGLE_URL":     registry + "/artifacts/maven/google",
		"QITS_NPM_REGISTRY_URL":     registry + "/artifacts/npm/npm/",
		"QITS_NPM_PROXY_URL":        registry + "/artifacts/npm/npmjs/",
		"GOPROXY":                   registry + "/artifacts/go/go," + registry + "/artifacts/go/golang,off",
	}
}

func preparerWith(specEnv map[string]string) protocol.LeaseEntry {
	return protocol.LeaseEntry{LeaseID: l1, SlotType: protocol.SlotRelease, Desired: protocol.DesiredRunning,
		Spec:     &protocol.LeaseSpec{Image: image, Env: specEnv, User: ptr("1001"), Limits: protocol.Limits{Memory: ptr("1g")}},
		SpecHash: ptr("h"), Role: ptr(protocol.RolePreparer)}
}

func TestACommandGetsTheLiveNodeMirrorAddressesAndDropsCallerNodeVars(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.put(preparerWith(map[string]string{
			"QITS_MAVEN_REPOSITORY_URL": "https://registry.example/artifacts/maven/maven",
			"QITS_MAVEN_CENTRAL_URL":    "https://mirror.example/mirror/maven/central",
			"GOPROXY":                   "https://registry.example/artifacts/go/go,https://mirror.example/mirror/go/golang,off",
		}))
		var mu sync.Mutex
		routed := map[string]string{}
		x := h.newExecs(filepath.Join(h.dir, "docker"), func(d *Deps) {
			d.NodeArtifacts = func(n names.NodeArtifacts) map[string]string {
				mu.Lock()
				defer mu.Unlock()
				if n == names.ArtifactsLeaseNetwork {
					return routed
				}
				return nil
			}
		})
		live := nodeArtifacts("172.18.0.1")
		live[names.NodeGitURL] = "http://172.18.0.1:47380/git/"
		mu.Lock()
		routed = live
		mu.Unlock()
		caller := map[string]string{"QITS_NODE_GOPROXY": "http://evil/go", "QITS_NODE_GIT_URL": "http://evil/git/"}
		status(t, protocol.StatusOK, h.askOn(x, ask{op: protocol.ExecStart, execID: "e-mirror-on", workdir: h.work, workKey: "rel-me", env: caller,
			argv: []string{"sh", "-c", `printf '%s|%s|%s|%s|%s\n' "$QITS_MAVEN_CENTRAL_URL" "$QITS_MAVEN_REPOSITORY_URL" "$GOPROXY" "$QITS_NODE_GOPROXY" "$QITS_NODE_GIT_URL"`}}))
		h.await(func() bool { return exists(h.ed("e-mirror-on") + "/exit") })
		goproxy := "http://172.18.0.1:47380/artifacts/registry/artifacts/go/go,http://172.18.0.1:47380/artifacts/registry/artifacts/go/golang,off"
		eq(t, "http://172.18.0.1:47380/artifacts/registry/artifacts/maven/central"+
			"|http://172.18.0.1:47380/artifacts/registry/artifacts/maven/maven|"+goproxy+"|"+goproxy+"|http://172.18.0.1:47380/git/",
			strings.TrimSpace(h.read(h.ed("e-mirror-on")+"/log")))
		mu.Lock()
		routed = map[string]string{}
		mu.Unlock()
		status(t, protocol.StatusOK, h.askOn(x, ask{op: protocol.ExecStart, execID: "e-mirror-off", workdir: h.work, workKey: "rel-me", env: caller,
			argv: []string{"sh", "-c", `printf '%s|%s|%s|%s\n' "$QITS_MAVEN_CENTRAL_URL" "$GOPROXY" "${QITS_NODE_GOPROXY-unset}" "${QITS_NODE_GIT_URL-unset}"`}}))
		h.await(func() bool { return exists(h.ed("e-mirror-off") + "/exit") })
		eq(t, "https://mirror.example/mirror/maven/central|https://registry.example/artifacts/go/go,https://mirror.example/mirror/go/golang,off|unset|unset",
			strings.TrimSpace(h.read(h.ed("e-mirror-off")+"/log")))
	})
}

// qits-3986: while the node mirror is on but not routed yet, a release command is refused for now.
func TestACommandWaitsWhileTheNodeMirrorIsOnButNotRoutedAndStartsOnceItIs(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.put(preparerWith(map[string]string{"QITS_MAVEN_CENTRAL_URL": "https://mirror.example/mirror/maven/central"}))
		var mu sync.Mutex
		routed := map[string]string{}
		waits := ptr("the node mirror does not serve its artifacts yet")
		x := h.newExecs(filepath.Join(h.dir, "docker"), func(d *Deps) {
			d.NodeArtifacts = func(names.NodeArtifacts) map[string]string { mu.Lock(); defer mu.Unlock(); return routed }
			d.MirrorWaits = func() *string { mu.Lock(); defer mu.Unlock(); return waits }
		})
		start := func(id string) protocol.ExecResult {
			return h.askOn(x, ask{op: protocol.ExecStart, execID: id, workdir: h.work, workKey: "rel-me",
				argv: []string{"sh", "-c", `printf '%s\n' "$QITS_MAVEN_CENTRAL_URL"`}})
		}
		r := start("e-waits")
		status(t, protocol.StatusRefused, r)
		if !strings.Contains(*r.Detail, "node mirror") || exists(h.ed("e-waits")) {
			t.Fatal(*r.Detail)
		}
		mu.Lock()
		routed, waits = nodeArtifacts("172.18.0.1"), nil
		mu.Unlock()
		status(t, protocol.StatusOK, start("e-routed"))
		h.await(func() bool { return exists(h.ed("e-routed") + "/exit") })
		eq(t, "http://172.18.0.1:47380/artifacts/registry/artifacts/maven/central", strings.TrimSpace(h.read(h.ed("e-routed")+"/log")))
	})
}

// qits-3986: a lease with its own image builder gets the shared builder's registry tables of now.
func TestAnOwnBuilderCommandGetsTheBuildersRegistryTablesOfNow(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		e := preparerWith(map[string]string{protocol.EnvReleaseImageBuilder: protocol.ImageBuilderRootless})
		e.Role = nil
		h.put(e)
		var mu sync.Mutex
		tables := "[registry.\"a\"]\n"
		x := h.newExecs(filepath.Join(h.dir, "docker"), func(d *Deps) {
			d.BuilderRegistries = func() string { mu.Lock(); defer mu.Unlock(); return tables }
		})
		key := protocol.EnvReleaseBuildkitRegistryConfig
		start := func(id string) protocol.ExecResult {
			return h.askOn(x, ask{op: protocol.ExecStart, execID: id, workdir: h.work, workKey: "rel-me", env: map[string]string{key: "c3Bvb2Y="},
				argv: []string{"sh", "-c", `printf '%s\n' "${` + key + `-unset}"`}})
		}
		status(t, protocol.StatusOK, start("e-b1"))
		h.await(func() bool { return exists(h.ed("e-b1") + "/exit") })
		eq(t, base64.StdEncoding.EncodeToString([]byte("[registry.\"a\"]\n")), strings.TrimSpace(h.read(h.ed("e-b1")+"/log")))
		mu.Lock()
		tables = "[registry.\"cache\"]\n[registry.\"a\"]\n"
		mu.Unlock()
		status(t, protocol.StatusOK, start("e-b2"))
		h.await(func() bool { return exists(h.ed("e-b2") + "/exit") })
		eq(t, base64.StdEncoding.EncodeToString([]byte("[registry.\"cache\"]\n[registry.\"a\"]\n")), strings.TrimSpace(h.read(h.ed("e-b2")+"/log")))
	})
}

type sharedFake struct {
	mu                    sync.Mutex
	refusal, address      string
	begun, ended, dropped []string
	runs                  map[string]bool
}

func (s *sharedFake) Refusal(context.Context) string { return s.refusal }
func (s *sharedFake) Begin(_ context.Context, exec, request, image, _ string) (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.begun = append(s.begun, exec+" "+request+" "+image)
	s.runs[exec] = s.address != ""
	return s.address, "no builder"
}
func (s *sharedFake) Abandon(exec string) { s.dropped = append(s.dropped, exec) }
func (s *sharedFake) Runs(exec string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runs[exec]
}
func (s *sharedFake) End(_ context.Context, exec string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runs[exec] {
		s.runs[exec], s.ended = false, append(s.ended, exec)
	}
}

// qits-5447: a build that asks for the shared builder gets its address, and
// only from the runner; one that cannot have it builds with its request's own.
func TestASharedImageBuildGetsTheBuildersAddressAndIsEnded(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		e := preparerWith(map[string]string{protocol.EnvReleaseImageBuilder: protocol.ImageBuilderRootless})
		e.Role, e.WorkVolume = nil, ptr("rel-me")
		h.put(e)
		s := &sharedFake{address: "tcp://b:1234", runs: map[string]bool{}}
		x := h.newExecs(filepath.Join(h.dir, "docker"), func(d *Deps) {
			d.Shared, d.Exited = s, func(string, protocol.ExecReport) {}
		})
		run := func(id string, env map[string]string) protocol.ExecResult {
			env[EnvBuildkitHost] = "tcp://spoofed:1"
			return h.askOn(x, ask{op: protocol.ExecStart, execID: id, workdir: h.work, env: env,
				argv: []string{"sh", "-c", `printf '%s\n' "${` + EnvBuildkitHost + `-unset}"`}})
		}
		log := func(id string) string {
			h.await(func() bool { return exists(h.ed(id) + "/exit") })
			return strings.TrimSpace(h.read(h.ed(id) + "/log"))
		}
		status(t, protocol.StatusOK, run("e-s1", map[string]string{EnvSharedImage: "svc docker"}))
		eq(t, "tcp://b:1234", log("e-s1"))
		h.await(func() bool { s.mu.Lock(); defer s.mu.Unlock(); return len(s.ended) == 1 })
		eq(t, e.LeaseID+"/e-s1 rel-me svc docker", s.begun[0])
		status(t, protocol.StatusOK, run("e-s2", map[string]string{}))
		eq(t, "unset", log("e-s2"))
		s.address = ""
		status(t, protocol.StatusOK, run("e-s3", map[string]string{EnvSharedImage: "svc"}))
		eq(t, "unset", log("e-s3"))
		s.refusal = "the node's disk has 1 GiB free"
		status(t, protocol.StatusRefused, run("e-s4", map[string]string{EnvSharedImage: "svc"}))
		eq(t, 2, len(s.begun))
	})
}

func TestAPanicIsAFailedAnswerNamingIt(t *testing.T) {
	x := New(Deps{Names: names.New(target), Entry: func(string) (protocol.LeaseEntry, bool) { panic("estate unreadable") }})
	r := x.Exec(context.Background(), protocol.Exec{RequestID: "x", Op: protocol.ExecStates, LeaseID: l1})
	status(t, protocol.StatusFailed, r)
	if !strings.Contains(*r.Detail, "estate unreadable") {
		t.Fatal(*r.Detail)
	}
}

func TestWatcherPushesExecExitedWhenCommandCompletes(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		type pushed struct {
			lease  string
			report protocol.ExecReport
		}
		got := make(chan pushed, 4)
		x := h.newExecs(filepath.Join(h.dir, "docker"), func(d *Deps) {
			d.Exited = func(lease string, r protocol.ExecReport) { got <- pushed{lease, r} }
		})
		defer x.Close()
		status(t, protocol.StatusOK, h.askOn(x, ask{op: protocol.ExecStart, execID: "e-watch", workdir: h.work, workKey: "rel-me", argv: []string{"sh", "-c", "exit 7"}}))
		select {
		case p := <-got:
			eq(t, l1, p.lease)
			eq(t, exited("e-watch", 7), p.report)
		case <-time.After(20 * time.Second):
			t.Fatal("no exec-exited")
		}
	})
}

// Two leases' execs never wait on each other: one lease's slow START holds
// nothing of another's look, states or start.
func TestOneLeasesSlowStartDelaysNoOtherLease(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		l2 := "l2"
		h.put(release(l2, nil))
		release1 := make(chan struct{})
		var once sync.Once
		starting := make(chan struct{})
		x := h.newExecs(filepath.Join(h.dir, "docker"), func(d *Deps) {
			d.RunStdin = func(ctx context.Context, argv []string, stdin string, deadline time.Duration) runner.DockerResult {
				if strings.Contains(stdin, b64("slow")) {
					once.Do(func() { close(starting) })
					<-release1
					return runner.DockerResult{}
				}
				return Forked(ctx, argv, stdin, deadline)
			}
		})
		go h.askOn(x, ask{op: protocol.ExecStart, execID: "s", argv: []string{"slow"}, lease: l2})
		<-starting
		before := time.Now()
		status(t, protocol.StatusOK, h.askOn(x, ask{op: protocol.ExecStart, execID: "fast", argv: []string{"true"}, workdir: h.work}))
		took := time.Since(before)
		// fast started under a limit nobody noted, so while it runs a held
		// shrink rightly waits for it (TestAHeldShrinkDoesNotWaitFor...): the
		// look comes once it ended, still while l2's START is held
		h.awaitEnd("fast")
		set := 0
		before = time.Now()
		eq(t, (*ShrinkWait)(nil), h.heldShrinkOn(x, &set))
		eq(t, 1, set)
		if took += time.Since(before); took > 5*time.Second {
			t.Fatal("waited on another lease")
		}
		close(release1)
	})
}

func TestIsSecret(t *testing.T) {
	for k, want := range map[string]bool{"QITS_TOKEN_SUBJECT": true, "DB_PASSWORD": true, "HTTP_AUTHORIZATION": true,
		"X_API_KEY": true, "SSH_PRIVATE_KEY": true, "qits.auth.header": true, "BASIC_AUTH": true,
		"QITS_GIT_AUTH_HOST": false, "GIT_AUTHOR_NAME": false, "TOKENIZER_PATH": false, "": false, "KEY": false} {
		eq(t, want, IsSecret(k), k)
	}
}

// qits-4386: a watcher's docker exec is open for as long as its command runs,
// so the slow-call log skips its process (Java: LeaseExecs.watches).
func TestAWatchersDockerExecIsKnownByItsPidWhileItsCommandRuns(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		pids := make(chan int, 1)
		x := h.newExecs(filepath.Join(h.dir, "docker"), func(d *Deps) {
			d.Exited = func(string, protocol.ExecReport) {}
			d.WatchRun = func(ctx context.Context, argv []string, pid func(int)) (string, bool) {
				return Watched(ctx, argv, func(p int) { pid(p); pids <- p })
			}
		})
		status(t, protocol.StatusOK, h.askOn(x, ask{op: protocol.ExecStart, execID: "w-long", workdir: h.work, argv: []string{"sleep", "300"}}))
		pid := <-pids
		if !x.Watches(pid) || x.Watches(os.Getpid()) {
			t.Fatal("watches")
		}
		x.Close()
		if x.Watches(pid) {
			t.Fatal("closed")
		}
		h.cancel("w-long")
	})
}

// ---- the old preparer replaced once nothing runs in it (qits-4734) ----

func TestAnIdleActRunsOnlyWhileNoCommandRunsOrStartsInTheContainer(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		// a day later no log is waited for and no hold is on
		var days atomic.Int64
		later := func(d *Deps) { d.Now = func() time.Time { return time.Now().AddDate(0, 0, int(days.Load())) } }
		h.execs = h.newExecs(filepath.Join(h.dir, "docker"), later)
		starting, started := make(chan struct{}), make(chan struct{})
		var once sync.Once
		slow := h.newExecs(filepath.Join(h.dir, "docker"), func(d *Deps) {
			later(d)
			d.RunStdin = func(context.Context, []string, string, time.Duration) runner.DockerResult {
				once.Do(func() { close(starting) })
				<-started
				return runner.DockerResult{}
			}
		})
		acts := 0
		act := func() { acts++ }
		done := make(chan protocol.ExecResult, 1)
		go func() {
			done <- h.askOn(slow, ask{op: protocol.ExecStart, execID: "s1", argv: []string{"true"}})
		}()
		<-starting
		eq(t, &ShrinkWait{Why: "a command starts in it", ByWork: true}, slow.WhenIdle(context.Background(), l1, "c1", act))
		close(started)
		status(t, protocol.StatusOK, <-done)
		eq(t, &ShrinkWait{Why: "the log of exec s1 is not read yet", ByWork: true}, slow.WhenIdle(context.Background(), l1, "c1", act))
		days.Add(1)
		eq(t, (*ShrinkWait)(nil), slow.WhenIdle(context.Background(), l1, "c1", act))
		eq(t, 1, acts)

		gofile := filepath.Join(h.dir, "go")
		h.start("long", nil, "sh", "-c", "while [ ! -f \"$1\" ]; do sleep 0.05; done", "x", gofile)
		h.await(func() bool { return exists(h.ed("long") + "/pid") })
		eq(t, &ShrinkWait{Why: "exec long runs in it", ByWork: true}, h.execs.WhenIdle(context.Background(), l1, "c1", act))
		h.writeFile(gofile, "")
		h.awaitEnd("long")
		days.Add(1)
		eq(t, (*ShrinkWait)(nil), h.execs.WhenIdle(context.Background(), l1, "c1", act))
		eq(t, 2, acts)

		h.writeFile(h.fail, "")
		if w := h.execs.WhenIdle(context.Background(), l1, "c1", act); w == nil || w.ByWork ||
			!strings.Contains(w.Why, "what runs in it could not be read") {
			t.Fatal(w)
		}
		eq(t, 2, acts)
	})
}

// qits-5044: a START under way during the look, whose command the look so
// missed, may be done before the look is.
func TestAStartThatEndsDuringTheLookIsNoIdleContainer(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		starting, looked, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		x := h.newExecs(filepath.Join(h.dir, "docker"), func(d *Deps) {
			d.RunStdin = func(ctx context.Context, argv []string, stdin string, deadline time.Duration) runner.DockerResult {
				close(starting)
				<-looked
				return Forked(ctx, argv, stdin, deadline)
			}
			run := d.Docker
			d.Docker = runner.NewFakeDocker(run.Binary, run.Deadline, func(ctx context.Context, argv []string, deadline time.Duration) docker.Separated {
				ran := docker.RunSeparate(ctx, argv, nil, nil, deadline, docker.StdoutCap)
				if slices.Contains(argv, Shrink) {
					close(looked)
					<-done
				}
				return ran
			})
		})
		go func() {
			defer close(done)
			h.askOn(x, ask{op: protocol.ExecStart, execID: "s1", workdir: h.work, argv: []string{"sleep", "300"}})
		}()
		<-starting
		eq(t, &ShrinkWait{Why: "a command started in it", ByWork: true},
			x.WhenIdle(context.Background(), l1, "c1", func() { t.Error("its command runs") }))
		h.cancel("s1")
	})
}

// clocked is the harness's execs under a clock the test moves.
func (h *harness) clocked() func(time.Duration) {
	var past atomic.Int64
	began := time.Now()
	h.execs = h.newExecs(filepath.Join(h.dir, "docker"), func(d *Deps) {
		d.Now = func() time.Time { return began.Add(time.Duration(past.Load())) }
	})
	return func(d time.Duration) { past.Add(int64(d)) }
}

// why is what keeps the container, "" when it went.
func (h *harness) why() string {
	if w := h.execs.WhenIdle(context.Background(), l1, "c1", func() {}); w != nil {
		return w.Why
	}
	return ""
}

func TestAnEndedCommandsContainerStaysUntilItsLogIsReadToItsEnd(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		pass := h.clocked()
		gofile := filepath.Join(h.dir, "go")
		h.start("e1", nil, "sh", "-c", "echo one; while [ ! -f \"$1\" ]; do sleep 0.05; done; head -c 262143 /dev/zero | tr '\\0' x", "x", gofile)
		h.await(func() bool { return h.page("e1", 0, false).Text != "" }) // read while it runs: not its end
		h.writeFile(gofile, "")
		h.awaitEnd("e1")
		const unread = "the log of exec e1 is not read yet"
		eq(t, unread, h.why())
		first := h.page("e1", 0, false)
		eq(t, true, first.More)
		pass(LogKept - time.Second)
		eq(t, unread, h.why())
		eq(t, false, h.page("e1", *first.Offset, false).More)
		eq(t, "a log was read just now", h.why())
		pass(LogSettle)
		eq(t, "", h.why())

		pass(HoldEvery)
		h.start("e2", nil, "true")
		h.awaitEnd("e2")
		eq(t, "the log of exec e2 is not read yet", h.why())
		pass(LogKept)
		eq(t, "", h.why(), "a log nobody reads keeps it no longer")
	})
}

func TestALeaseWhoseContainerIsToBeReplacedTakesNoCommandForHoldMaxAndNotWhileItGoes(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		pass := h.clocked()
		starts := func(id string, want protocol.DockerStatus) {
			t.Helper()
			status(t, want, h.start(id, nil, "true"))
		}
		h.start("long", nil, "sleep", "300")
		eq(t, "exec long runs in it", h.why())
		starts("a", protocol.StatusRefused)
		status(t, protocol.StatusOK, h.page("long", 0, false))
		pass(HoldMax)
		starts("b", protocol.StatusOK)
		h.why()
		starts("c", protocol.StatusOK) // no second hold yet
		pass(HoldEvery - HoldMax)
		h.why()
		starts("d", protocol.StatusRefused)

		h.cancel("long")
		h.awaitEnd("b")
		h.awaitEnd("c")
		pass(LogKept)
		went := false
		eq(t, (*ShrinkWait)(nil), h.execs.WhenIdle(context.Background(), l1, "c1", func() {
			went = true
			starts("e", protocol.StatusRefused)
		}))
		eq(t, true, went)
		starts("f", protocol.StatusOK)
	})
}

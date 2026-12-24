package session

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

const (
	goodLease = `{"leaseId":"good","slotType":"WORKSPACE","desired":"RUNNING","spec":{"image":"i:1","env":{"A":"<&>"}},"specHash":"h","workVolume":"ws-1","adopt":null}`
	badSpec   = `"spec":{"image":"i:1","mountPolicy":"STANDARD"}`
)

func estateWith(leases ...string) []byte {
	return []byte(`{"type":"estate","leases":[` + strings.Join(leases, ",") + `],"purges":["p"],"warmImages":["w"],"workVolumes":["ws-1"],"hostCleanup":"NODE"}`)
}

// qits-4809: one lease the codec refuses reaches the domain beside the others, unread and not gone.
func TestOneUnreadableLeaseDoesNotCostTheEstate(t *testing.T) {
	h := start(t, nil)
	c := h.host.accept()
	next[protocol.Hello](t, c)
	c.send(t, ack(1))
	c.sendRaw(t, estateWith(goodLease, `{"leaseId":"bad","slotType":"RELEASE","desired":"RUNNING",`+badSpec+`,"specHash":"h","workVolume":"rel-1","role":"PREPARER"}`))
	select {
	case f := <-h.domain.frameSignal:
		e, ok := f.(runner.PartialEstate)
		if !ok || len(e.Leases) != 2 || e.Leases[0].Spec.Env["A"] != "<&>" || e.Purges[0] != "p" || e.WarmImages[0] != "w" ||
			e.WorkVolumes[0] != "ws-1" || *e.HostCleanup != "NODE" {
			t.Fatalf("%#v", f)
		}
		bad := e.Leases[1]
		if bad.LeaseID != "bad" || bad.Desired != protocol.DesiredRunning || bad.Spec != nil || !bad.Preparer() || *bad.WorkVolume != "rel-1" {
			t.Fatalf("%+v", bad)
		}
		if len(e.Unread) != 1 || e.Unread["bad"] != "unknown spec.mountPolicy: STANDARD" {
			t.Fatalf("%v", e.Unread)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the estate did not arrive")
	}
}

func TestEveryValueTheCodecRefusesIsOneUnreadLeaseThatNamesItsField(t *testing.T) {
	lease := func(more string) string {
		return `{"leaseId":"bad","slotType":"IMAGE_BUILD","desired":"RUNNING","specHash":"h","workVolume":"rel-1",` + more + `}`
	}
	for more, field := range map[string]string{
		`"spec":null`: "spec",
		`"spec":{}`:   "spec.image",
		`"spec":{"image":"i","limits":{"pidsLimit":"many"}}`: "pidsLimit",
		`"spec":{"image":"i","env":"A=b"}`:                   "env",
		`"spec":{"image":"i"},"imageBuild":{"context":"/x"}`: "imageBuild.context",
		`"spec":{"image":"i"},"generation":"two"`:            "generation",
		`"spec":{"image":"i"},"adopt":"x"`:                   "adopt",
		`"spec":{"image":"i"},"slotType":"NEWER"`:            "slotType",
		`"spec":{"image":"i"},"desired":"PAUSED"`:            "desired",
	} {
		f, err := readFrame(estateWith(lease(more), goodLease))
		e, ok := f.(runner.PartialEstate)
		if err != nil || !ok || len(e.Leases) != 2 || !strings.Contains(e.Unread["bad"], field) {
			t.Errorf("%s: %#v %v", more, f, err)
			continue
		}
		if bad := e.Leases[0]; bad.Desired != protocol.DesiredRunning || bad.WorkVolume == nil || *bad.WorkVolume != "rel-1" {
			t.Errorf("%s: the stand-in %+v", more, bad)
		}
	}
}

// What an ending lease was to run is no longer of interest: it ends.
func TestAnUnreadableLeaseThatIsToEndIsReadAsEnded(t *testing.T) {
	for _, slot := range []string{"RELEASE", "NEWER"} {
		f, err := readFrame(estateWith(fmt.Sprintf(`{"leaseId":"bad","slotType":%q,"desired":"ENDED",%s,"specHash":"h"}`, slot, badSpec)))
		e, ok := f.(runner.PartialEstate)
		if err != nil || !ok || len(e.Unread) != 0 || len(e.Leases) != 1 || e.Leases[0].Desired != protocol.DesiredEnded {
			t.Errorf("%s: %#v %v", slot, f, err)
		}
	}
}

// Without a list, or without the id of a lease, reading on would take running leases as gone.
func TestAnEstateThatCannotSayWhichLeasesItHasIsRefusedWhole(t *testing.T) {
	for _, raw := range []string{
		`{"type":"estate","leases":null}`,
		`{"type":"estate"}`,
		`{"type":"estate","leases":{}}`,
		`{"type":"estate","leases":[],"purges":"all"}`,
		string(estateWith(goodLease, `null`)),
		string(estateWith(goodLease, `{"slotType":"WORKSPACE","desired":"RUNNING"}`)),
		string(estateWith(goodLease, `{"leaseId":" ","slotType":"WORKSPACE","desired":"RUNNING"}`)),
	} {
		if f, err := readFrame([]byte(raw)); err == nil {
			t.Errorf("%s: %#v", raw, f)
		}
	}
}

package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// readFrame is protocol.Decode, except that a lease the codec refuses does not
// cost the node the rest of its estate (qits-4809): the estate is then a
// runner.PartialEstate.
func readFrame(data []byte) (protocol.Frame, error) {
	frame, err := protocol.Decode(data)
	var d *protocol.DecodeError
	if errors.As(err, &d) && d.Reason == protocol.ReasonMalformed && d.Type == protocol.TypeEstate {
		if e, ok := partialEstate(data); ok {
			return e, nil
		}
	}
	return frame, err
}

// partialEstate reads an estate lease by lease, each through the codec. False
// when the estate is unreadable apart from its leases, or a lease it cannot
// read has no id: nobody could then say which container is to be left alone.
func partialEstate(data []byte) (runner.PartialEstate, bool) {
	var none runner.PartialEstate
	var top map[string]json.RawMessage
	var raws []json.RawMessage
	if json.Unmarshal(data, &top) != nil || json.Unmarshal(top["leases"], &raws) != nil {
		return none, false
	}
	top["leases"] = json.RawMessage("[]")
	rest, err := json.Marshal(top)
	if err != nil {
		return none, false
	}
	frame, err := protocol.Decode(rest)
	if err != nil {
		return none, false
	}
	e := runner.PartialEstate{Estate: frame.(protocol.Estate), Unread: map[runner.LeaseID]string{}}
	refused := false
	for _, raw := range raws {
		read, err := readLease(raw)
		if err != nil {
			refused = true
			entry, ok := standIn(raw)
			if !ok {
				return none, false
			}
			if entry.Desired == protocol.DesiredRunning {
				e.Unread[runner.LeaseID(entry.LeaseID)] = strings.TrimPrefix(err.Error(),
					fmt.Sprintf("malformed runner '%s' message: ", protocol.TypeEstate))
			}
			read = []protocol.LeaseEntry{entry}
		}
		e.Leases = append(e.Leases, read...)
	}
	// no lease refused: something else is wrong, such as no list, which is never an empty one
	return e, refused
}

// readLease is one lease as the codec reads it; none for one it drops.
func readLease(raw []byte) ([]protocol.LeaseEntry, error) {
	frame, err := protocol.Decode(fmt.Appendf(nil, `{"type":%q,"leases":[%s]}`, protocol.TypeEstate, raw))
	if err != nil {
		return nil, err
	}
	return frame.(protocol.Estate).Leases, nil
}

// standIn is the entry in the place of a lease the codec refuses: what can be
// read of it without its spec and image build, so that its container, its
// volume and its commands stay its own. One that is to end needs no more than
// that; any other is wanted RUNNING, never taken as over.
func standIn(raw []byte) (protocol.LeaseEntry, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return protocol.LeaseEntry{}, false
	}
	text := func(key string) string {
		var s string
		_ = json.Unmarshal(fields[key], &s)
		return s
	}
	id, desired := text("leaseId"), protocol.DesiredRunning
	if strings.TrimSpace(id) == "" {
		return protocol.LeaseEntry{}, false
	}
	if text("desired") == string(protocol.DesiredEnded) {
		desired = protocol.DesiredEnded
	}
	entry := protocol.LeaseEntry{LeaseID: id, SlotType: protocol.SlotType(text("slotType"))}
	if key := text("workVolume"); key != "" {
		entry.WorkVolume = &key
	}
	delete(fields, "spec")
	delete(fields, "imageBuild")
	fields["desired"] = json.RawMessage(`"` + string(protocol.DesiredEnded) + `"`) // the codec asks a RUNNING one for its spec
	if bare, err := json.Marshal(fields); err == nil {
		if read, err := readLease(bare); err == nil && len(read) == 1 {
			entry = read[0]
		}
	}
	entry.Desired = desired
	return entry, true
}

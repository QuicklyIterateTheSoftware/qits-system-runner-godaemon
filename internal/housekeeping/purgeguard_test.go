package housekeeping

import (
	"slices"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"
)

type guarded struct {
	workVolumes
	gmu     sync.Mutex
	held    []string
	said    []string
	removed []string
}

func (g *guarded) StillPurged(volume string) bool {
	g.gmu.Lock()
	defer g.gmu.Unlock()
	return !slices.Contains(g.held, volume)
}

func (g *guarded) ReleaseWorkPurging(key string) {
	g.gmu.Lock()
	g.said = append(g.said, "purging "+key)
	g.gmu.Unlock()
}

func (g *guarded) ReleaseWorkKept(key string) {
	g.gmu.Lock()
	g.said = append(g.said, "kept "+key)
	g.gmu.Unlock()
}

// qits-4383: a request's volume is told before docker is asked; docker's
// clear refusal keeps it, its silence does not; a volume the newest estate
// holds again is not removed.
func TestAPurgeTellsTheReleaseWorkAndSkipsAVolumeHeldAgain(t *testing.T) {
	g := &guarded{held: []string{"qits-system-runner-work-ws-2-r1"}}
	f := newAreaFixture(nil, Options{WorkVolumes: g})
	f.fake.answer("docker volume rm", "")
	f.fake.answerWith("docker volume rm qits-system-runner-work-rel-8-r1", 1, "", "Error response from daemon: remove qits-system-runner-work-rel-8-r1: volume is in use")
	f.fake.timeout("docker volume rm qits-system-runner-work-rel-7-r1")
	e := protocol.Estate{Purges: []string{"qits-system-runner-work-ws-2-r1", "qits-system-runner-work-rel-9-r1",
		"qits-system-runner-work-rel-8-r1", "qits-system-runner-work-rel-7-r1"}}
	equal(t, true, f.area.Purge(ctx, e) == nil)
	equalSlices(t, []string{
		"docker volume rm qits-system-runner-work-rel-9-r1",
		"docker volume rm qits-system-runner-work-rel-8-r1",
		"docker volume rm qits-system-runner-work-rel-7-r1",
	}, f.fake.lines())
	equalSlices(t, []string{"purging rel-9", "purging rel-8", "kept rel-8", "purging rel-7"}, g.said)
	equalSlices(t, []string{"rel-9"}, g.released)
}

// qits-4739: the purge of a work volume leaves the session volume of its
// project, and one that names a session volume is refused.
func TestAPurgeNeverRemovesASessionVolume(t *testing.T) {
	f := newAreaFixture(nil, Options{WorkVolumes: &guarded{}})
	f.fake.answer("docker volume rm", "")
	e := protocol.Estate{Purges: []string{"qits-system-runner-work-ws-2-r1",
		"qits-system-runner-sessions-0b7c1f0e-3f54-4f0e-9a55-0d5c2f6c9e11-r1"}}
	equal(t, true, f.area.Purge(ctx, e) == nil)
	equalSlices(t, []string{"docker volume rm qits-system-runner-work-ws-2-r1"}, f.fake.lines())
}

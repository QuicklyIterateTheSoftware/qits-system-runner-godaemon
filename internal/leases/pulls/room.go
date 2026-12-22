package pulls

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// GiBBytes is a gibibyte.
const GiBBytes = int64(1024 * 1024 * 1024)

// UnknownImageBytes is what an image is taken to be when none of its repository is on the node.
const UnknownImageBytes = 5 * GiBBytes

// Disk is the disk the pulls land on: free and total bytes, false when unreadable.
type Disk interface {
	Free() (int64, bool)
	Total() (int64, bool)
}

// SizeOf is the estimated size of an image not on the node; false when nothing says.
type SizeOf func(ctx context.Context, image string) (int64, bool)

// Room decides whether a speculative pull (a warm pull, the pre-pull at the
// Ack) still fits on the node's disk (qits-4266). A lease's own pull is never
// asked here. Java: PullRoom.
type Room struct {
	disk    Disk
	sizeOf  SizeOf
	reserve settings.Reserve
	log     *slog.Logger

	mu      sync.Mutex
	refused map[string]bool
}

// NewRoom is the room over disk, sizes from sizeOf, keeping reserve.
func NewRoom(disk Disk, sizeOf SizeOf, reserve settings.Reserve, log *slog.Logger) *Room {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Room{disk: disk, sizeOf: sizeOf, reserve: reserve, log: log, refused: map[string]bool{}}
}

// RoomOf is the node's room: the disk under stateDir, sizes from d's images.
func RoomOf(d *runner.Docker, stateDir string, reserve settings.Reserve, log *slog.Logger) *Room {
	return NewRoom(DiskUnder(stateDir), func(ctx context.Context, image string) (int64, bool) {
		return SizeOfRepository(ctx, d, image)
	}, reserve, log)
}

// Reserve is the room's reserve.
func (r *Room) Reserve() settings.Reserve { return r.reserve }

// Admits reports whether a speculative pull of image may start; logs a
// refusal once, and the image fitting again once.
func (r *Room) Admits(ctx context.Context, image string) bool {
	why, refused := r.Refusal(ctx, image)
	r.mu.Lock()
	defer r.mu.Unlock()
	if refused {
		if !r.refused[image] {
			r.refused[image] = true
			r.log.Warn(fmt.Sprintf("system-runner does not pull %s ahead of need: %s", image, why))
		}
		return false
	}
	if r.refused[image] {
		delete(r.refused, image)
		r.log.Info(fmt.Sprintf("system-runner pulls %s ahead of need again: the disk has room for it", image))
	}
	return true
}

// Refusal is why a speculative pull of image would cut into the reserve; false when it fits.
func (r *Room) Refusal(ctx context.Context, image string) (string, bool) {
	if r.reserve.Off() {
		return "", false
	}
	free, ok1 := r.disk.Free()
	total, ok2 := r.disk.Total()
	if !ok1 || !ok2 {
		return "", false
	}
	size, ok := r.sizeOf(ctx, image)
	if !ok {
		size = UnknownImageBytes
	}
	keep := r.reserve.Of(total)
	after := free - size
	if after >= keep {
		return "", false
	}
	return GiB(free) + " free of " + GiB(total) + ", less about " + GiB(size) + " for the image, leaves " +
		GiB(max(0, after)) + ", below the pull reserve of " + GiB(keep) + " (" + Spelled(r.reserve) + ")", true
}

// SizeOfRepository is the largest image of image's repository on the node
// (docker image inspect --format {{.Size}}); false when none or docker cannot say.
func SizeOfRepository(ctx context.Context, d *runner.Docker, image string) (int64, bool) {
	repository := Repository(strings.TrimSpace(image))
	listed := d.Run(ctx, d.Argv.ImageLsFormat("{{.Repository}}:{{.Tag}}"))
	if !listed.OK() {
		return 0, false
	}
	largest := int64(-1)
	for _, line := range strings.Split(listed.Stdout, "\n") {
		ref := strings.TrimSpace(line)
		colon := strings.LastIndex(ref, ":")
		if colon <= 0 || strings.HasSuffix(ref, ":<none>") || ref[:colon] != repository {
			continue
		}
		argv, err := d.Argv.ImageInspectFormat(ref, "{{.Size}}")
		if err != nil {
			continue
		}
		size := d.Run(ctx, argv)
		if !size.OK() {
			continue
		}
		if n, err := strconv.ParseInt(strings.TrimSpace(size.Stdout), 10, 64); err == nil {
			largest = max(largest, n)
		}
	}
	if largest < 0 {
		return 0, false
	}
	return largest, true
}

// GiB is "22.5 GiB".
func GiB(bytes int64) string { return fmt.Sprintf("%.1f GiB", float64(bytes)/float64(GiBBytes)) }

// Spelled is "20.0 GiB or 15%", as the log line says a reserve.
func Spelled(r settings.Reserve) string {
	return GiB(r.Bytes) + " or " + strconv.FormatFloat(r.Percent, 'f', -1, 64) + "%"
}

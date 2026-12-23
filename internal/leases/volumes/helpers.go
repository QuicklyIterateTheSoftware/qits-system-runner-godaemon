package volumes

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Helpers runs the leases area's short-lived `docker run --rm` helpers
// (qits-4386 part 4): each call gets a unique name, <base>-<6 hex>, under the
// runner's owner label, so a helper left by a call that timed out never holds
// the name of the next one; and a call that timed out has its helper removed
// with `docker rm -f` in the background, which never blocks the caller. What
// is still left is the housekeeping's to remove by the owner label. The
// release work runs none since qits-5028 (its keeper, keeper.go); the sign-in
// and the node mirror still do.
type Helpers struct {
	targetID string
	docker   *runner.Docker
	log      *slog.Logger
	// Suffix is the per-call random part; tests make it fixed.
	Suffix func() string
	// RemoveDeadline bounds the background rm -f.
	RemoveDeadline time.Duration
	// removed, when set, is told each background removal's end (tests).
	removed func(name string, r runner.DockerResult)
}

// NewHelpers is the helper runner of targetID over d.
func NewHelpers(targetID string, d *runner.Docker, log *slog.Logger) *Helpers {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Helpers{targetID: targetID, docker: d, log: log, Suffix: randomSuffix, RemoveDeadline: 30 * time.Second}
}

func randomSuffix() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Name is base with a fresh per-call suffix.
func (h *Helpers) Name(base string) string { return base + "-" + h.Suffix() }

// Removed is a `docker run --rm` builder of image, owner-labelled, named name.
func (h *Helpers) Removed(image, name string) *docker.HostRunBuilder {
	return docker.HostRunRemovedSpec(image).Name(name).Label(identity.OwnerLabel(), h.targetID)
}

// Run runs spec (named by Removed) under deadline; on a timeout its container
// is removed in the background.
func (h *Helpers) Run(ctx context.Context, spec docker.HostRunSpec, deadline time.Duration) runner.DockerResult {
	argv, err := h.docker.Argv.HostRun(spec)
	if err != nil {
		return runner.DockerResult{ExitCode: -1, Stderr: err.Error()}
	}
	r := h.docker.RunWithin(ctx, argv, deadline)
	if r.TimedOut && spec.Name != "" {
		h.removeLater(spec.Name)
	}
	return r
}

func (h *Helpers) removeLater(name string) {
	argv, err := h.docker.Argv.Rm(name)
	if err != nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), h.RemoveDeadline+time.Second)
		defer cancel()
		r := h.docker.RunWithin(ctx, argv, h.RemoveDeadline)
		// a --rm helper that docker is removing already is as good as gone
		if !r.OK() && !runner.Absent(r.Detail()) && !strings.Contains(r.Detail(), "is already in progress") {
			h.log.Warn("system-runner could not remove the helper " + name + " that did not answer in time: " + r.Detail())
		}
		if h.removed != nil {
			h.removed(name, r)
		}
	}()
}

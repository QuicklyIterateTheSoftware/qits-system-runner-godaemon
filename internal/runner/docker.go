package runner

import (
	"context"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// DockerResult is one docker command's answer. Java: RunnerDocker.Result.
type DockerResult struct {
	ExitCode        int
	Stdout          string
	Stderr          string
	TimedOut        bool
	StdoutTruncated bool
}

// OK is exit 0 and no timeout.
func (r DockerResult) OK() bool { return r.ExitCode == 0 && !r.TimedOut }

// Detail is stderr, or stdout when stderr is blank, stripped.
func (r DockerResult) Detail() string {
	t := r.Stderr
	if strings.TrimSpace(t) == "" {
		t = r.Stdout
	}
	return strings.TrimSpace(t)
}

// RunSeparateFunc is the process seam under Docker: integrations-golib's
// docker.RunSeparate in production, a fake in tests.
type RunSeparateFunc func(ctx context.Context, argv []string, deadline time.Duration) docker.Separated

// Docker is the runner's docker. Java: RunnerDocker.
type Docker struct {
	Binary       string
	Deadline     time.Duration
	PullDeadline time.Duration
	// Driver is integrations-golib's ContainersDriver under the runner's label namespace.
	Driver docker.ContainersDriver
	// Argv builds belted command lines for Binary.
	Argv docker.Argv
	// Namespace is the driver's label namespace, "qits.system.runner.".
	Namespace docker.LabelNamespace
	run       RunSeparateFunc
}

// NewDocker is the production docker for s.
func NewDocker(s settings.Settings) *Docker {
	ns := docker.MustLabelNamespace(identity.DriverNamespace())
	group := docker.NewDockerSocketGroup("")
	return &Docker{
		Binary:       s.DockerBinary,
		Deadline:     s.DockerTimeout,
		PullDeadline: s.PullTimeout,
		Driver:       docker.NewDriver(s.DockerBinary, ns, group.Value),
		Argv:         docker.Argv{Binary: s.DockerBinary},
		Namespace:    ns,
		run: func(ctx context.Context, argv []string, deadline time.Duration) docker.Separated {
			return docker.RunSeparate(ctx, argv, nil, nil, deadline, docker.StdoutCap)
		},
	}
}

// NewFakeDocker is a Docker whose commands run fn instead of a process.
func NewFakeDocker(binary string, deadline time.Duration, fn RunSeparateFunc) *Docker {
	return &Docker{Binary: binary, Deadline: deadline, PullDeadline: deadline,
		Argv: docker.Argv{Binary: binary}, Namespace: docker.MustLabelNamespace(identity.DriverNamespace()), run: fn}
}

// Run is argv under the default deadline.
func (d *Docker) Run(ctx context.Context, argv []string) DockerResult {
	return d.RunWithin(ctx, argv, d.Deadline)
}

// RunWithin is argv under deadline. A timeout answers -1 with "docker <a b>
// did not answer within Ns"; a process that could not start answers -1 with
// "could not run <binary>: ...", as the Java does.
func (d *Docker) RunWithin(ctx context.Context, argv []string, deadline time.Duration) DockerResult {
	if deadline <= 0 {
		deadline = d.Deadline
	}
	a := d.run(ctx, argv, deadline)
	if a.TimedOut {
		words := argv[1:min(len(argv), 3)]
		return DockerResult{ExitCode: -1, Stdout: a.Stdout, TimedOut: true, StdoutTruncated: a.StdoutTruncated,
			Stderr: "docker " + strings.Join(words, " ") + " did not answer within " + strconv.FormatInt(int64(deadline/time.Second), 10) + "s"}
	}
	stderr, exit := a.StderrTail, a.ExitCode
	notStarted := exit == 127 && a.Stdout == "" && strings.HasPrefix(stderr, "cannot start ")
	if (exit == -1 && a.Stdout == "") || notStarted {
		exit = -1
		stderr = "could not run " + argv[0] + ": " + stderr
	}
	return DockerResult{ExitCode: exit, Stdout: a.Stdout, Stderr: stderr, StdoutTruncated: a.StdoutTruncated}
}

// Absent reports whether a docker answer means "no such object".
func Absent(detail string) bool {
	d := strings.ToLower(detail)
	return strings.Contains(d, "no such") || strings.Contains(d, "not found")
}

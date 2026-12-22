package selfupdate

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/housekeeping"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// HelperTiming is how long the helper waits for a runner container to exit,
// how often it looks, and how often it tries a volume. Java: Decommission.Settings.
type HelperTiming struct {
	ExitWait       time.Duration
	Poll           time.Duration
	VolumeAttempts int
}

// DefaultHelperTiming is a minute, a second, ten attempts.
var DefaultHelperTiming = HelperTiming{ExitWait: time.Minute, Poll: time.Second, VolumeAttempts: 10}

// RunHelper is the helper mode on the production docker. Java:
// RunnerLauncher.decommissionHelper.
var RunHelper Helper = NewHelper(nil, housekeeping.DetectSelf, DefaultHelperTiming)

// NewHelper is the helper mode with its seams: dockerFor builds the docker for
// a binary (nil is the production one, under the default docker deadline),
// self names the helper's own container.
func NewHelper(dockerFor func(binary string) *runner.Docker, self func() string, timing HelperTiming) Helper {
	if dockerFor == nil {
		dockerFor = func(binary string) *runner.Docker {
			return runner.NewDocker(settings.Settings{DockerBinary: binary,
				DockerTimeout: settings.DefaultDockerTimeoutSeconds * time.Second,
				PullTimeout:   settings.DefaultPullTimeoutSeconds * time.Second})
		}
	}
	return func(ctx context.Context, env settings.Env, runnerID string, out io.Writer) int {
		say := func(line string) { fmt.Fprintln(out, HelperSay+line) }
		get := func(name string) string {
			v, _ := env(identity.Env(name))
			return strings.TrimSpace(v)
		}
		binary := get(settings.DockerBinary)
		if binary == "" {
			binary = "docker"
		}
		teardown, err := DecodeTeardown(get(settings.DecommissionTeardown))
		if err != nil {
			say("failed: " + err.Error())
			return 1
		}
		if _, err := RequireRunnerID(runnerID); err != nil {
			say("failed: " + err.Error())
			return 1
		}
		own := ""
		if self != nil {
			own = self()
		}
		return Finish(ctx, dockerFor(binary), runnerID, get(settings.DecommissionVolume), teardown, own, timing, say)
	}
}

// Finish removes everything of runner runnerID, in order, and the helper itself
// last: every container labelled <labelRoot>.process=<id> (waited for), every
// container labelled <labelRoot>=<id>, every volume so labelled whose name
// starts with <namePrefix>-, each teardown item of that prefix, the state
// volume, then itself. 0 when everything went; 1 when anything is left, and
// then the helper stays too, with its log. Java: DecommissionHelper.finish.
//
// The listings go through the argv builders on the runner's process seam, not
// the driver's listing methods, which degrade a failed listing to empty: here
// "could not list" must leave the helper standing.
func Finish(ctx context.Context, d *runner.Docker, runnerID, volume string, teardown []runner.TeardownItem,
	self string, timing HelperTiming, say func(string)) int {
	clean := true
	a := d.Argv
	processes := runner.DockerResult{ExitCode: -1}
	if argv, err := PsProcess(a, runnerID); err == nil {
		processes = d.Run(ctx, argv)
	} else {
		processes.Stderr = err.Error()
	}
	if !processes.OK() {
		say("could not list runner " + runnerID + "'s containers: " + processes.Detail())
		clean = false
	} else {
		for _, line := range strings.Split(processes.Stdout, "\n") {
			id := strings.TrimSpace(strings.Split(strings.TrimSpace(line), "|")[0])
			if id == "" {
				continue
			}
			if _, err := Rm(a, id); err != nil {
				say("ignored a line docker ps answered: " + err.Error())
				continue
			}
			state := awaitExit(ctx, d, id, timing.ExitWait, timing.Poll, nil)
			clean = removeContainer(ctx, d, id, "runner container ("+state+")", say) && clean
		}
	}
	owned := map[string]string{identity.OwnerLabel(): runnerID}
	if workloads := d.Run(ctx, a.PsByLabels(owned)); workloads.OK() {
		for _, id := range strings.Fields(workloads.Stdout) {
			clean = removeContainer(ctx, d, id, "workload container", say) && clean
		}
	} else {
		say("could not list runner " + runnerID + "'s workloads: " + workloads.Detail())
		clean = false
	}
	if volumes := d.Run(ctx, a.VolumeLsByLabels(owned)); volumes.OK() {
		for _, name := range strings.Fields(volumes.Stdout) {
			// A volume is removed by name, and a name this runner does not own is
			// not its to remove whatever label it carries: a label is anybody's to write.
			clean = removeVolume(ctx, d, name, "labelled volume", timing, say) && clean
		}
	} else {
		say("could not list runner " + runnerID + "'s volumes: " + volumes.Detail())
		clean = false
	}
	for _, item := range teardown {
		removeTeardownItem(ctx, d, item, say)
	}
	if strings.TrimSpace(volume) != "" {
		if !OwnsName(volume) {
			say("refused to remove the state volume " + volume + ": it does not start with " +
				identity.NamePrefix + "-, so it is the operator's")
		} else {
			clean = removeVolume(ctx, d, volume, "state volume", timing, say) && clean
		}
	}
	if !clean {
		say("decommission of runner " + runnerID + " is incomplete; this helper stays")
		return 1
	}
	say("runner " + runnerID + " is decommissioned")
	// Last, and only on success: this is the process being removed.
	if self != "" {
		if argv, err := Rm(a, self); err == nil {
			d.Run(ctx, argv)
		}
	}
	return 0
}

// removeTeardownItem: refused unless the name is this runner's, then removed
// best-effort; an item that would not go is a person's cleanup, not a reason
// to leave the runner undecommissioned.
func removeTeardownItem(ctx context.Context, d *runner.Docker, item runner.TeardownItem, say func(string)) {
	what := strings.ToLower(string(item.Kind))
	argv, err := Teardown(d.Argv, item)
	if err != nil {
		say("refused to remove the " + what + " " + item.Name + ": " + err.Error())
		return
	}
	if gone := d.Run(ctx, argv); gone.OK() || runner.Absent(gone.Detail()) {
		say("removed the " + what + " " + item.Name)
	} else {
		say("could not remove the " + what + " " + item.Name + ": " + gone.Detail())
	}
}

func removeContainer(ctx context.Context, d *runner.Docker, id, what string, say func(string)) bool {
	argv, err := Rm(d.Argv, id)
	if err != nil {
		say("ignored a line docker ps answered: " + err.Error())
		return true
	}
	if gone := d.Run(ctx, argv); gone.OK() {
		say("removed " + what + " " + id)
		return true
	} else {
		say("could not remove " + what + " " + id + ": " + gone.Detail())
	}
	return false
}

// removeVolume: a volume is released a moment after the container using it is
// removed, so a refusal is tried again a few times before it counts. An absent
// volume is as good as a removed one.
func removeVolume(ctx context.Context, d *runner.Docker, volume, what string, timing HelperTiming, say func(string)) bool {
	argv, err := VolumeRm(d.Argv, volume)
	if err != nil {
		say("refused to remove the " + what + " " + volume + ": " + err.Error())
		return false
	}
	var gone runner.DockerResult
	for attempt := 0; attempt < max(1, timing.VolumeAttempts); attempt++ {
		gone = d.Run(ctx, argv)
		if gone.OK() || strings.Contains(strings.ToLower(gone.Detail()), "no such volume") {
			say("removed the " + what + " " + volume)
			return true
		}
		select {
		case <-ctx.Done():
			attempt = timing.VolumeAttempts
		case <-time.After(timing.Poll):
		}
	}
	say("could not remove the " + what + " " + volume + ": " + gone.Detail())
	return false
}

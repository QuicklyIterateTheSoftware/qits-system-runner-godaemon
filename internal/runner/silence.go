package runner

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
)

// Whether a docker call that failed says anything at all about what it was
// asked (qits-4383). A docker that did not answer, or is still busy with an
// earlier call for the same thing, does not: such a call is made again, and
// never fails a lease. Read off the words, like Absent, since a failure reaches
// an area as the reason a volume, a network or the builder is not there, with
// docker's words at its end. Java: DockerSilence.

// noAnswer is RunWithin's words for a deadline and a docker that did not
// start, the docker CLI's, and ReleaseWork's: the runner runs in a container,
// so it always has an image, and only docker's silence hides it.
var noAnswer = regexp.MustCompile(`did not answer within \d+s` +
	`|could not run \S+: (cannot start |interrupted)` +
	`|cannot connect to the docker daemon` +
	`|failed to connect to the docker api` +
	`|trying to connect to the docker` +
	`|error during connect:` +
	`|knows no image of its own`)

// busy is an earlier call that docker still works on: a removal, or a create
// that holds the name; and ReleaseWork's words for a purge at work. Then what
// docker says when its own parts (containerd, the swarm) did not answer it,
// when a container did not end by its kill, and when the container went before
// its join or start. A bare "context deadline exceeded" behind a URL is a
// registry's, and stays an answer.
var busy = regexp.MustCompile(`removal of container \S+ is already in progress|name \S+ is already in use` +
	`|still purges the release work directory` +
	`|failed to create (shim )?task\b.*deadline exceeded` +
	`|daemon: context deadline exceeded` +
	`|code = (deadlineexceeded|unavailable)` +
	`|containerd\.sock\b.*connection refused` +
	`|did not receive an exit event` +
	`|attaching to network failed\b.*deadline exceeded` +
	`|is marked for removal and cannot be` +
	`|no such container`)

// DockerSilent reports whether docker did not answer: it may or may not have
// done what it was asked. Java: DockerSilence.in.
func DockerSilent(detail string) bool { return noAnswer.MatchString(strings.ToLower(detail)) }

// DockerUnsettled is DockerSilent, or docker answered that it is busy or
// overloaded: the call is made again. Java: DockerSilence.unsettled.
func DockerUnsettled(detail string) bool {
	return DockerSilent(detail) || busy.MatchString(strings.ToLower(detail))
}

// Worded is result of the driver's "docker <call>", saying so when it did not
// answer: the driver answers a deadline that passed as a failure without words,
// and docker itself never fails without any. Java: DockerSilence.worded.
func Worded(result docker.OpResult, call string, deadline time.Duration) docker.OpResult {
	if result.OK || strings.TrimSpace(result.Detail) != "" {
		return result
	}
	return docker.OpResult{OK: false,
		Detail: "docker " + call + " did not answer within " + strconv.FormatInt(int64(deadline/time.Second), 10) + "s"}
}

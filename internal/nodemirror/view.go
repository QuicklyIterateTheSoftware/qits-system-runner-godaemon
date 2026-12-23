package nodemirror

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// What of the node git mirror a release container sees (qits-3545): a
// request's lease its repository's objects read-only (docker 26 or newer, the
// mirror holding it: `docker exec <mirror> test -d`), the preparer the whole
// state volume read-only. Decided at create, never hashed. Never panics.
//
// qits-4677: a docker that did not answer (a timeout, any error but a clean
// exit 1 of test -d, a version it did not say, an inspect that could not say
// whether the state volume is there) is not a no. GitWaits asks once per look
// and makes the lease later, kicked again after AskAgain; after AskAttempts
// unanswered, or past AskWithin, the lease is made with no mount and a warn. A
// real no is never asked again, and no answer outlives the create that got it:
// a mirror reset may remove the repository. Java: NodeGitObjectsView, which
// takes no answer as no.

// SubpathEngine is the first docker Engine whose --mount takes volume-subpath.
const SubpathEngine = 26

const (
	// AskAttempts is how often one lease's create asks docker what it sees of the mirror.
	AskAttempts = 3
	// AskWithin bounds one lease's attempts, first asked to last answered.
	AskWithin = 30 * time.Second
	// AskDeadline bounds each of those docker calls, below the docker deadline.
	AskDeadline = 8 * time.Second
	// AskAgainAfter is when a lease docker did not answer for is converged again.
	AskAgainAfter = 2 * time.Second
)

// sight is what a lease sees of the mirror: its env and views, or why none:
// not for docker's no, unsure for what docker did not answer.
type sight struct {
	env    map[string]string
	views  []docker.VolumeView
	not    string
	unsure string
}

// asking is one lease's attempts until its create: the first's start, the
// newest's end, and the sight GitWaits got for GitObjects (nil while it waits).
type asking struct {
	tries       int
	first, last time.Time
	seen        *sight
}

// GitWaits is the leases port: why a lease of entry under policy is not made
// now, as it would see the mirror's objects and git is on but not routed
// (qits-4030), or docker did not answer what it sees yet (qits-4677). Java:
// NodeGitObjectsView.waits.
func (a *Area) GitWaits(policy *slots.Policy, entry protocol.LeaseEntry) (why string) {
	defer func() {
		if recover() != nil {
			why = ""
		}
	}()
	if policy == nil {
		return ""
	}
	kind := policy.NodeGitObjects()
	if kind == slots.NodeGitNone || (kind == slots.NodeGitRepository && entry.Repository == nil) {
		return ""
	}
	if why = a.GitWaitsFor(a.current()); why != "" {
		if kind == slots.NodeGitRepository {
			if major := a.Engine(context.Background()); major != nil && *major < SubpathEngine {
				return ""
			}
		}
	} else {
		why = a.ask(policy, entry)
	}
	if why != "" {
		a.mu.Lock()
		a.waited = true
		a.mu.Unlock()
	}
	return why
}

// ask is one attempt for entry: "" once docker answered, or the attempts are
// spent; else why it waits, asked again after askAgain.
func (a *Area) ask(policy *slots.Policy, entry protocol.LeaseEntry) string {
	start := a.env.Clock()
	seen := a.see(context.Background(), policy, entry)
	now := a.env.Clock()
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, q := range a.asked {
		if now.Sub(q.last) > AskWithin {
			delete(a.asked, id) // a lease never made, or one looked at no more
		}
	}
	q := a.asked[entry.LeaseID]
	if q == nil {
		q = &asking{first: start}
		a.asked[entry.LeaseID] = q
	}
	q.tries++
	q.last, q.seen = now, &seen
	if seen.unsure == "" || q.tries >= AskAttempts || now.Sub(q.first)+a.askAgain+a.askDeadline() > AskWithin {
		return ""
	}
	q.seen = nil
	if a.askAgain > 0 && a.env.Kick != nil {
		id := runner.LeaseID(entry.LeaseID)
		time.AfterFunc(a.askAgain, func() {
			select {
			case <-a.stop:
			default:
				a.env.Kick(id)
			}
		})
	}
	return "docker did not answer " + seen.unsure + "; it is asked again"
}

// GitObjects is the leases port: the env and views a lease of entry under
// policy sees of the mirror now, as GitWaits just found it. Java: NodeGitObjectsView.of.
func (a *Area) GitObjects(policy *slots.Policy, entry protocol.LeaseEntry) (env map[string]string, views []docker.VolumeView) {
	defer func() {
		if r := recover(); r != nil {
			a.log.Warn(fmt.Sprintf("system-runner gives lease %s no node git objects: %v", entry.LeaseID, r))
			env, views = nil, nil
		}
	}()
	if policy == nil {
		return nil, nil
	}
	a.mu.Lock()
	q := a.asked[entry.LeaseID]
	delete(a.asked, entry.LeaseID)
	a.mu.Unlock()
	tries := 0
	var seen sight
	if q != nil {
		tries = q.tries
	}
	if q != nil && q.seen != nil {
		seen = *q.seen
	} else {
		seen = a.see(context.Background(), policy, entry)
		tries++
	}
	who := fmt.Sprintf("system-runner gives lease %s no node git objects: ", entry.LeaseID)
	if policy.NodeGitObjects() == slots.NodeGitWhole {
		who = fmt.Sprintf("system-runner gives the preparer %s no node git mirror: ", entry.LeaseID)
	}
	switch {
	case seen.unsure != "":
		plural := "s"
		if tries == 1 {
			plural = ""
		}
		a.log.Warn(fmt.Sprintf("%sdocker did not answer %s in %d attempt%s", who, seen.unsure, tries, plural))
	case seen.not != "":
		a.log.Info(who + seen.not)
	}
	return seen.env, seen.views
}

func (a *Area) gitOn() bool {
	cfg := a.current()
	return cfg != nil && cfg.Git
}

// askDeadline is AskDeadline, or the docker deadline when that is shorter.
func (a *Area) askDeadline() time.Duration {
	if d := a.docker.Deadline; d > 0 && d < AskDeadline {
		return d
	}
	return AskDeadline
}

// see asks docker once what a lease of entry under policy sees of the mirror.
func (a *Area) see(ctx context.Context, policy *slots.Policy, entry protocol.LeaseEntry) sight {
	switch policy.NodeGitObjects() {
	case slots.NodeGitWhole:
		return a.whole(ctx)
	case slots.NodeGitRepository:
		return a.repository(ctx, entry)
	}
	return sight{}
}

func (a *Area) whole(ctx context.Context) sight {
	if !a.gitOn() {
		return sight{}
	}
	exists, err := volumes.Exists(ctx, a.docker, a.stateVolume, a.askDeadline())
	if err != nil {
		return sight{unsure: "whether " + a.stateVolume + " is there"}
	}
	if !exists {
		return sight{not: a.stateVolume + " is not there yet"}
	}
	return sight{env: map[string]string{protocol.EnvNodeGitMirror: protocol.NodeGitDir},
		views: []docker.VolumeView{docker.VolumeViewReadOnly(a.stateVolume, "", protocol.NodeGitDir)}}
}

func (a *Area) repository(ctx context.Context, entry protocol.LeaseEntry) sight {
	repo := entry.Repository
	if repo == nil {
		return sight{}
	}
	if !a.gitOn() {
		return sight{not: "the node mirror's git is off"}
	}
	major := a.Engine(ctx)
	if major == nil {
		return sight{unsure: "which version it is"}
	}
	if *major < SubpathEngine {
		return sight{not: fmt.Sprintf("docker %d cannot mount a volume subpath (%d or newer can)", *major, SubpathEngine)}
	}
	argv, err := a.docker.Argv.Exec(a.container, []string{"test", "-d", DataDir + "/" + repo.ObjectsSubpath()})
	if err != nil {
		return sight{not: "its test cannot be spelled: " + err.Error()}
	}
	found := a.docker.RunWithin(ctx, argv, a.askDeadline())
	switch {
	case found.OK():
		return sight{env: map[string]string{protocol.EnvNodeGitObjects: repo.ObjectsPath()},
			views: []docker.VolumeView{docker.VolumeViewReadOnly(a.stateVolume, repo.ObjectsSubpath(), repo.ObjectsPath())}}
	case Absent(found):
		return sight{not: fmt.Sprintf("the mirror does not hold %s/%s", repo.ProjectID, repo.Name)}
	}
	return sight{unsure: fmt.Sprintf("whether the node mirror holds %s/%s", repo.ProjectID, repo.Name)}
}

// Absent is test -d's no: exit 1 in time with nothing on stderr; anything
// else non-zero is docker not answering (qits-4677).
func Absent(r runner.DockerResult) bool {
	return r.ExitCode == 1 && !r.TimedOut && strings.TrimSpace(r.Stderr) == ""
}

// Engine is docker's major version, read once it answers; nil while it does
// not, or says what is no version.
func (a *Area) Engine(ctx context.Context) *int {
	a.mu.Lock()
	known := a.engine
	a.mu.Unlock()
	if known != nil {
		return known
	}
	answered := a.docker.RunWithin(ctx, a.docker.Argv.Version("{{.Server.Version}}"), a.askDeadline())
	if !answered.OK() {
		return nil
	}
	major := Major(answered.Stdout)
	if major != nil {
		a.mu.Lock()
		a.engine = major
		a.mu.Unlock()
	}
	return major
}

// Major is the major version of docker's "26.1.5+dfsg1"; nil for anything else.
func Major(version string) *int {
	v := strings.TrimSpace(version)
	end := 0
	for end < len(v) && end < 4 && unicode.IsDigit(rune(v[end])) {
		end++
	}
	if end == 0 || (end < len(v) && v[end] != '.') {
		return nil
	}
	n, _ := strconv.Atoi(v[:end])
	return &n
}

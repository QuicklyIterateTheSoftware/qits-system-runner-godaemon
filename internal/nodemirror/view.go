package nodemirror

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
)

// What of the node git mirror a release container sees (qits-3545): a
// request's lease its repository's objects read-only (docker 26 or newer, the
// mirror holding it: `docker exec <mirror> test -d`), the preparer the whole
// state volume read-only. Decided at create, never hashed. Never panics: a
// docker that cannot say is no mount. Java: NodeGitObjectsView.

// SubpathEngine is the first docker Engine whose --mount takes volume-subpath.
const SubpathEngine = 26

// GitWaits is the leases port: why a lease of entry under policy is not made
// now, as it would see the mirror's objects and git is on but not routed
// (qits-4030). Java: NodeGitObjectsView.waits.
func (a *Area) GitWaits(policy *slots.Policy, entry protocol.LeaseEntry) (why string) {
	defer func() {
		if recover() != nil {
			why = ""
		}
	}()
	if policy == nil {
		return ""
	}
	cfg := a.current()
	switch policy.NodeGitObjects() {
	case slots.NodeGitWhole:
		why = a.GitWaitsFor(cfg)
	case slots.NodeGitRepository:
		if entry.Repository == nil {
			return ""
		}
		if why = a.GitWaitsFor(cfg); why == "" {
			return ""
		}
		if major := a.Engine(context.Background()); major != nil && *major < SubpathEngine {
			return ""
		}
	}
	if why != "" {
		a.mu.Lock()
		a.waited = true
		a.mu.Unlock()
	}
	return why
}

// GitObjects is the leases port: the env and views a lease of entry under
// policy sees of the mirror now. Java: NodeGitObjectsView.of.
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
	ctx := context.Background()
	switch policy.NodeGitObjects() {
	case slots.NodeGitWhole:
		return a.whole(ctx, entry)
	case slots.NodeGitRepository:
		return a.repository(ctx, entry)
	}
	return nil, nil
}

func (a *Area) gitOn() bool {
	cfg := a.current()
	return cfg != nil && cfg.Git
}

func (a *Area) whole(ctx context.Context, entry protocol.LeaseEntry) (map[string]string, []docker.VolumeView) {
	if !a.gitOn() {
		return nil, nil
	}
	if exists, err := volumes.Exists(ctx, a.docker, a.stateVolume, 0); err != nil || !exists {
		a.log.Info(fmt.Sprintf("system-runner gives the preparer %s no node git mirror: %s is not there yet",
			entry.LeaseID, a.stateVolume))
		return nil, nil
	}
	return map[string]string{protocol.EnvNodeGitMirror: protocol.NodeGitDir},
		[]docker.VolumeView{docker.VolumeViewReadOnly(a.stateVolume, "", protocol.NodeGitDir)}
}

func (a *Area) repository(ctx context.Context, entry protocol.LeaseEntry) (map[string]string, []docker.VolumeView) {
	repo := entry.Repository
	if repo == nil {
		return nil, nil
	}
	if !a.gitOn() {
		a.log.Info(fmt.Sprintf("system-runner gives lease %s no node git objects: the node mirror's git is off", entry.LeaseID))
		return nil, nil
	}
	major := a.Engine(ctx)
	if major == nil || *major < SubpathEngine {
		version := "of an unknown version"
		if major != nil {
			version = strconv.Itoa(*major)
		}
		a.log.Info(fmt.Sprintf("system-runner gives lease %s no node git objects: docker %s cannot mount a volume"+
			" subpath (%d or newer can)", entry.LeaseID, version, SubpathEngine))
		return nil, nil
	}
	held := DataDir + "/" + repo.ObjectsSubpath()
	argv, err := a.docker.Argv.Exec(a.container, []string{"test", "-d", held})
	if found := a.run(ctx, argv, err); !found.OK() {
		a.log.Info(fmt.Sprintf("system-runner gives lease %s no node git objects: the mirror does not hold %s/%s",
			entry.LeaseID, repo.ProjectID, repo.Name))
		return nil, nil
	}
	return map[string]string{protocol.EnvNodeGitObjects: repo.ObjectsPath()},
		[]docker.VolumeView{docker.VolumeViewReadOnly(a.stateVolume, repo.ObjectsSubpath(), repo.ObjectsPath())}
}

// Engine is docker's major version, read once it answers; nil while it does not.
func (a *Area) Engine(ctx context.Context) *int {
	a.mu.Lock()
	known := a.engine
	a.mu.Unlock()
	if known != nil {
		return known
	}
	answered := a.docker.Run(ctx, a.docker.Argv.Version("{{.Server.Version}}"))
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

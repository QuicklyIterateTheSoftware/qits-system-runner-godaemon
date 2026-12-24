package leases

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// sessionUser owns the session files: the uid agents run as, and the one the
// sign-in's helpers write the credential volume with.
const sessionUser = "1000"

// SessionFilesScript makes the entries named by its arguments (a directory
// ends in /) in the credential volume, as mount points, and in the session
// volume. It never changes what is there: a directory or file that exists
// stays as it is, and the file is made without truncating one that another
// helper made just now. A symlink is refused, because a mount over it would
// land where it points.
const SessionFilesScript = `set -u
umask 077
for root in ` + slots.ClaudeHome + ` ` + names.WorkspaceTarget + `; do
  for entry in "$@"; do
    path="$root/${entry%/}"
    if [ -L "$path" ]; then echo "$path is a symlink" >&2; exit 1; fi
    case "$entry" in
      */) [ -d "$path" ] || mkdir "$path" || [ -d "$path" ] ||
            { echo "could not make the directory $path" >&2; exit 1; } ;;
      *) [ -f "$path" ] || (set -C; : > "$path") || [ -f "$path" ] ||
            { echo "could not make the file $path" >&2; exit 1; } ;;
    esac
  done
done
`

// sessionEntries is the script's arguments: each ancestor directory once
// (outermost first), then every entry of slots.SessionFiles.
func sessionEntries() []string {
	var parents, entries []string
	for _, f := range slots.SessionFiles {
		var chain []string
		for dir := path.Dir(f.Path); dir != "." && dir != "/"; dir = path.Dir(dir) {
			chain = append(chain, dir+"/")
		}
		for i := len(chain) - 1; i >= 0; i-- {
			if !slices.Contains(parents, chain[i]) {
				parents = append(parents, chain[i])
			}
		}
		if f.File {
			entries = append(entries, f.Path)
		} else {
			entries = append(entries, f.Path+"/")
		}
	}
	return append(parents, entries...)
}

// projectSessions gets the session volumes of projects ready to be mounted
// (qits-4739): docker refuses a subpath that is not there, and would make a
// missing mount point on the credential volume as root.
type projectSessions struct {
	docker  *runner.Docker
	names   names.Names
	volumes *volumes.Volumes
	helpers *volumes.Helpers
	// lookDeadline bounds the short questions to docker.
	lookDeadline func() time.Duration

	mu     sync.Mutex
	engine *int
	// ready is, by session volume, when it and the credential volume were
	// created as the helper last ran. A volume removed by hand and made again
	// has another time, so the helper runs again.
	ready map[string]string
	locks map[string]*sync.Mutex
}

func newProjectSessions(d *runner.Docker, n names.Names, v *volumes.Volumes, h *volumes.Helpers,
	lookDeadline func() time.Duration) *projectSessions {
	return &projectSessions{docker: d, names: n, volumes: v, helpers: h, lookDeadline: lookDeadline,
		ready: map[string]string{}, locks: map[string]*sync.Mutex{}}
}

// projectOf is the project whose session files a lease of entry sees, "" for
// one that names none.
func projectOf(policy *slots.Policy, entry protocol.LeaseEntry) string {
	if !policy.CredentialHome || entry.Spec == nil {
		return ""
	}
	return deref(entry.Spec.Project)
}

// cannot is why this docker cannot mount a project's session files, "" when it
// can. unsure: docker did not say its version, so it is asked again. The lease
// never falls back to the files all projects share.
func (s *projectSessions) cannot(ctx context.Context) (why string, unsure bool) {
	s.mu.Lock()
	major := s.engine
	s.mu.Unlock()
	if major == nil {
		if major = s.docker.ReadEngineMajor(ctx, s.lookDeadline()); major == nil {
			return "docker did not say which version it is, and only docker " + fmt.Sprint(runner.SubpathEngine) +
				" or newer can mount the session files of the lease's project", true
		}
		s.mu.Lock()
		s.engine = major
		s.mu.Unlock()
	}
	if *major < runner.SubpathEngine {
		return fmt.Sprintf("docker %d cannot mount a volume subpath (%d or newer can), so the lease cannot have the session files of its project alone",
			*major, runner.SubpathEngine), false
	}
	return "", false
}

func (s *projectSessions) lock(volume string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locks[volume] == nil {
		s.locks[volume] = &sync.Mutex{}
	}
	return s.locks[volume]
}

// ensure makes the entries of slots.SessionFiles in the session volume and
// their mount points on the credential volume, with a helper from image. Both
// volumes are there already. The helper runs once per process and volume. ""
// on success.
func (s *projectSessions) ensure(ctx context.Context, volume, image string, deadline time.Duration) string {
	turn := s.lock(volume)
	turn.Lock()
	defer turn.Unlock()
	var created []string
	for _, v := range []string{volume, s.volumes.Credential()} {
		at, why := s.createdAt(ctx, v)
		if why != "" {
			return why
		}
		created = append(created, at)
	}
	stamp := strings.Join(created, "|")
	s.mu.Lock()
	done := s.ready[volume] == stamp
	s.mu.Unlock()
	if done {
		return ""
	}
	made := s.helpers.Run(ctx, s.helper(volume, image), deadline)
	if !made.OK() {
		return fmt.Sprintf("the session files of %s could not be made ready (exit %d): %s", volume, made.ExitCode,
			names.Brief(made.Detail()))
	}
	s.mu.Lock()
	s.ready[volume] = stamp
	s.mu.Unlock()
	return ""
}

// forget makes the next lease of volume run the helper again.
func (s *projectSessions) forget(volume string) {
	s.mu.Lock()
	delete(s.ready, volume)
	s.mu.Unlock()
}

func (s *projectSessions) createdAt(ctx context.Context, volume string) (at, why string) {
	argv, err := s.docker.Argv.VolumeInspectFormat(volume, "{{.CreatedAt}}")
	if err != nil {
		return "", err.Error()
	}
	r := s.docker.RunWithin(ctx, argv, s.lookDeadline())
	if !r.OK() {
		return "", "docker could not say when the volume " + volume + " was created: " + names.Brief(r.Detail())
	}
	return strings.TrimSpace(r.Stdout), ""
}

// helper is the docker run that makes the entries, from the lease's own image.
//
// It is uid 1000 and needs no root: docker gives a new, empty volume the owner
// and mode of the image's directory it is first mounted on, and the agent
// images make both /claude-home and /workspace writable for any uid. A lease's
// credential and work volumes become writable the same way. So the session
// volume is mounted at /workspace here.
func (s *projectSessions) helper(volume, image string) docker.HostRunSpec {
	return s.helpers.Removed(image, s.helpers.Name(s.names.SessionFiles())).
		Network("none").
		User(sessionUser).
		Entrypoint("/bin/sh").
		Volume(s.volumes.Credential() + ":" + slots.ClaudeHome).
		Volume(volume + ":" + names.WorkspaceTarget).
		Args(append([]string{"-c", SessionFilesScript, "qits-session-files"}, sessionEntries()...)...).
		Build()
}

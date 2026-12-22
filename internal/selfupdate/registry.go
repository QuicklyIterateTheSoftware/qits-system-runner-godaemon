package selfupdate

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/session"
)

// redacted is what a pull failure's detail says in place of the secret and its base64 (Java's word).
const redacted = "[redacted]"

// ClientPair is the runner's own commissioned client pair from client.json:
// ok false before the runner is registered.
type ClientPair func() (clientID, secret string, ok bool)

// StateClient is the pair in <stateDir>/client.json.
func StateClient(stateDir string) ClientPair {
	return func() (string, string, bool) {
		c, ok, err := session.ReadClient(filepath.Join(stateDir, session.ClientFile))
		if err != nil || !ok {
			return "", "", false
		}
		return c.ClientID, c.Secret, true
	}
}

// RegistryLogin pulls under the runner's own login. Java: the toolkit's
// RegistryLogin, ported here for the successor's image (the signin area's
// port for workload images may reuse it: PullImage fits leases.Registry).
//
// The login is a throwaway docker --config directory: auths[<registry
// host>].auth is base64(clientId:secret), the directory 0700 and the file
// 0600 from creation, removed when the pull is over. Never the short-lived JWT
// the socket dials with: the edge's docker realm refuses a JWT in the
// password slot. The host's docker config is never written, the secret never
// logged, and a failure's detail has both it and its base64 taken out.
type RegistryLogin struct {
	docker *runner.Docker
	client ClientPair
	log    *slog.Logger
	// tempDir is where the config directory is made ("" is os.TempDir).
	tempDir string
}

// NewRegistryLogin is the login over d with the pair client gives.
func NewRegistryLogin(d *runner.Docker, client ClientPair, log *slog.Logger) *RegistryLogin {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &RegistryLogin{docker: d, client: client, log: log}
}

// Pull pulls image under the pull deadline; "" when it is here now, else why not, secret-free.
func (l *RegistryLogin) Pull(ctx context.Context, image string) string {
	if _, err := RequireImage(image); err != nil {
		return err.Error()
	}
	id, secret, ok := "", "", false
	if l.client != nil {
		id, secret, ok = l.client()
	}
	if !ok {
		return "the runner is not registered yet, so it has no login to pull with"
	}
	auth := base64.StdEncoding.EncodeToString([]byte(id + ":" + secret))
	document, _ := json.Marshal(map[string]any{"auths": map[string]any{RegistryHost(image): map[string]string{"auth": auth}}})
	dir, err := stageConfig(l.tempDir, document)
	if err != nil {
		return "could not stage its registry login: " + err.Error()
	}
	defer removeConfig(dir, l.log)
	argv, err := Pull(l.docker.Argv, dir, image)
	if err != nil {
		return err.Error()
	}
	pulled := l.docker.RunWithin(ctx, argv, l.docker.PullDeadline)
	if !pulled.OK() {
		detail := pulled.Detail()
		if secret != "" {
			detail = strings.ReplaceAll(detail, secret, redacted)
		}
		detail = strings.ReplaceAll(detail, auth, redacted)
		return "docker pull " + image + " failed: " + detail
	}
	return ""
}

// PullImage is Pull under the leases area's Registry port.
func (l *RegistryLogin) PullImage(ctx context.Context, image string) string {
	return l.Pull(ctx, image)
}

// RegistryHost is the registry an image reference names, the auths key docker
// looks its login up by: a first segment with a dot, a colon or localhost is
// a host; anything else is Docker Hub's historical index url.
func RegistryHost(image string) string {
	if slash := strings.IndexByte(image, '/'); slash > 0 {
		first := image[:slash]
		if strings.ContainsAny(first, ".:") || first == "localhost" {
			return first
		}
	}
	return "https://index.docker.io/v1/"
}

func stageConfig(base string, document []byte) (string, error) {
	dir, err := os.MkdirTemp(base, identity.NamePrefix+"-pull-")
	if err != nil {
		return "", fmt.Errorf("%T", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("%T", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "config.json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("%T", err)
	}
	_, werr := f.Write(document)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("could not write the login")
	}
	return dir, nil
}

func removeConfig(dir string, log *slog.Logger) {
	if dir == "" {
		return
	}
	err := os.Remove(filepath.Join(dir, "config.json"))
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		err = os.Remove(dir)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		// The path only, never the content: a stranded 0600 file in a 0700 directory is the worst.
		log.Warn(fmt.Sprintf("%s could not remove its pull login at %s: %s", identity.LogName, dir, err.Error()))
	}
}

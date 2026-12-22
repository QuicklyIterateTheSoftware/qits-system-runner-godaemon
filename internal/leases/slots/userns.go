package slots

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"qits.wohlben.eu/qits-integrations-golib/docker"
)

// UserNamespaceProfile is what a release request's own image builder runs
// under (qits-3959): the driver's UserNamespaces with its seccomp profile
// written where the docker CLI reads it at docker create, ProfileFile in the
// runner's state directory, through a temporary file and a rename, so a
// create never reads half a profile. On a host with AppArmor the builder runs
// apparmor=unconfined. Java: UserNamespaceProfile.
type UserNamespaceProfile struct {
	file     string
	appArmor string
	mu       sync.Mutex
}

const (
	// ProfileFile is the file's name in the state directory.
	ProfileFile = "seccomp-user-namespaces.json"
	// Unconfined is the AppArmor profile of the builder's container on an AppArmor host.
	Unconfined = "unconfined"
	// AppArmorState is where the kernel says whether AppArmor is on: Y or N.
	AppArmorState = "/sys/module/apparmor/parameters/enabled"
)

// NewUserNamespaceProfile is the profile under stateDir, reading AppArmorState.
func NewUserNamespaceProfile(stateDir string) *UserNamespaceProfile {
	return NewUserNamespaceProfileAt(stateDir, AppArmorState)
}

// NewUserNamespaceProfileAt reads the AppArmor state at appArmor (tests).
func NewUserNamespaceProfileAt(stateDir, appArmor string) *UserNamespaceProfile {
	abs, err := filepath.Abs(stateDir)
	if err != nil {
		abs = stateDir
	}
	return &UserNamespaceProfile{file: filepath.Join(abs, ProfileFile), appArmor: appArmor}
}

// File is the profile's path.
func (u *UserNamespaceProfile) File() string { return u.file }

// AppArmorOn reports whether the AppArmor state exists and does not say N;
// one that cannot be read counts as on.
func (u *UserNamespaceProfile) AppArmorOn() bool {
	if _, err := os.Stat(u.appArmor); err != nil {
		return false
	}
	b, err := os.ReadFile(u.appArmor)
	if err != nil {
		return true
	}
	return strings.TrimSpace(string(b)) != "N"
}

// Get is the driver's user namespaces for a container of uid (its group the
// uid), the profile written first when it is not the driver's.
func (u *UserNamespaceProfile) Get(uid int) (docker.UserNamespaces, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	want := []byte(docker.SeccompProfile)
	if b, err := os.ReadFile(u.file); err != nil || !bytes.Equal(b, want) {
		if err := u.write(want); err != nil {
			return docker.UserNamespaces{}, fmt.Errorf("the seccomp profile %s could not be written: %w", u.file, err)
		}
	}
	apparmor := ""
	if u.AppArmorOn() {
		apparmor = Unconfined
	}
	return docker.UserNamespaces{SeccompProfilePath: u.file, AppArmorProfile: apparmor, GID: uid}, nil
}

func (u *UserNamespaceProfile) write(want []byte) error {
	dir := filepath.Dir(u.file)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	staged, err := os.CreateTemp(dir, ProfileFile+"*.tmp")
	if err != nil {
		return err
	}
	name := staged.Name()
	defer os.Remove(name)
	if _, err := staged.Write(want); err != nil {
		staged.Close()
		return err
	}
	if err := staged.Close(); err != nil {
		return err
	}
	return os.Rename(name, u.file)
}

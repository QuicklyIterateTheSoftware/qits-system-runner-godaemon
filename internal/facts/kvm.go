package facts

import (
	"os"
	"syscall"
)

// KVMDevicePath is the device a lease gets, at the same path inside.
// Java: KvmProbe.DEVICE.
const KVMDevicePath = "/dev/kvm"

// KVMDevice is a usable kvm device: its host path and the numeric group that
// owns it, which a lease's user is added to (--group-add, numeric).
type KVMDevice struct {
	Path string
	GID  int
}

// Filesystem is the four reads the probe makes; tests replace it.
// Java: KvmProbe.Filesystem.
type Filesystem interface {
	Exists(path string) bool
	CharacterDevice(path string) (bool, error)
	GID(path string) (int, error)
	// OpenReadWrite opens path read-write and closes it again; an error when it cannot.
	OpenReadWrite(path string) error
}

// RealFilesystem is the host's.
var RealFilesystem Filesystem = realFS{}

type realFS struct{}

func (realFS) Exists(path string) bool { _, err := os.Lstat(path); return err == nil }

func (realFS) CharacterDevice(path string) (bool, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return false, err
	}
	return st.Mode&syscall.S_IFMT == syscall.S_IFCHR, nil
}

func (realFS) GID(path string) (int, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0, err
	}
	return int(st.Gid), nil
}

func (realFS) OpenReadWrite(path string) error {
	// opening is the whole test: KVM_CREATE_VM needs the descriptor read-write
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return f.Close()
}

// KVMProbe is whether this node can give a lease hardware virtualisation
// (qits-4172): the device is there, is a character device, and opens
// read-write for the runner. Asked for every Hello and again at every create
// of a lease whose spec requires kvm, so a device that went away fails the
// lease. Never configured by hand, read-only, never fails: anything it cannot
// read is no kvm. Java: KvmProbe.
type KVMProbe func() (KVMDevice, bool)

// ProbeOf is a probe of device through fs. Java: KvmProbe.of.
func ProbeOf(device string, fs Filesystem) KVMProbe {
	return func() (d KVMDevice, ok bool) {
		defer func() {
			if recover() != nil {
				d, ok = KVMDevice{}, false
			}
		}()
		if !fs.Exists(device) {
			return KVMDevice{}, false
		}
		if char, err := fs.CharacterDevice(device); err != nil || !char {
			return KVMDevice{}, false
		}
		gid, err := fs.GID(device)
		if err != nil {
			return KVMDevice{}, false
		}
		if err := fs.OpenReadWrite(device); err != nil {
			return KVMDevice{}, false
		}
		return KVMDevice{Path: device, GID: gid}, true
	}
}

// HostKVM is the node's own /dev/kvm. Java: KvmProbe.HOST.
var HostKVM = ProbeOf(KVMDevicePath, RealFilesystem)

// NoKVM is no kvm, whatever the host has. Java: KvmProbe.ABSENT.
var NoKVM KVMProbe = func() (KVMDevice, bool) { return KVMDevice{}, false }

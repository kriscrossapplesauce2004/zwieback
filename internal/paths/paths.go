// Package paths holds every filesystem location zwieback touches on the host.
package paths

import "path/filepath"

const (
	// Base is where zwieback keeps persistent state. On ChromeOS /usr/local
	// lives on the stateful partition and is executable in developer mode.
	Base = "/usr/local/zwieback"
	// RunDir is volatile runtime state (tmpfs on ChromeOS).
	RunDir = "/run/zwieback"
	// CtlDir holds the daemon control socket. It is bind-mounted into the
	// chroot at /run/zwieback so `zwieback switch` works from inside Linux.
	CtlDir = RunDir + "/ctl"
	// Socket is the daemon control socket on the host.
	Socket = CtlDir + "/zwieback.sock"
	// ChrootSocketDir is where CtlDir appears inside a chroot.
	ChrootSocketDir = "/run/zwieback"
	// MountRoot is where chroots get bind-mounted with dev,exec,suid.
	MountRoot = RunDir + "/mnt"
)

// ChrootsDir is where chroot root filesystems live.
func ChrootsDir() string { return filepath.Join(Base, "chroots") }

// CacheDir holds downloaded rootfs tarballs.
func CacheDir() string { return filepath.Join(Base, "cache") }

// MetaDir holds one JSON metadata file per chroot.
func MetaDir() string { return filepath.Join(Base, "meta") }

// LogDir holds daemon and session logs.
func LogDir() string { return filepath.Join(Base, "logs") }

// ChrootSrc is the on-disk location of a chroot's root filesystem.
func ChrootSrc(name string) string { return filepath.Join(ChrootsDir(), name) }

// ChrootMount is where a chroot is mounted while in use.
func ChrootMount(name string) string { return filepath.Join(MountRoot, name) }

// Meta is the metadata file for a chroot.
func Meta(name string) string { return filepath.Join(MetaDir(), name+".json") }

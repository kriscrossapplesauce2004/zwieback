package host

import (
	"fmt"

	"golang.org/x/sys/unix"
)

const securityfsFlags = unix.MS_NODEV | unix.MS_NOEXEC | unix.MS_NOSUID

// mountSecurityfs mounts securityfs at target. It reports whether it did, so
// the caller can take it down again.
func mountSecurityfs(target string) (bool, error) {
	switch err := unix.Mount("securityfs", target, "securityfs", securityfsFlags, ""); err {
	case nil:
		return true, nil
	case unix.EBUSY:
		return false, nil
	default:
		return false, err
	}
}

// statfs flags share their values with the mount flags they report, but
// spell the mapping out rather than rely on it.
var keptFlags = []struct{ st, ms uintptr }{
	{unix.ST_NOSUID, unix.MS_NOSUID},
	{unix.ST_NODEV, unix.MS_NODEV},
	{unix.ST_NOEXEC, unix.MS_NOEXEC},
	{unix.ST_NOATIME, unix.MS_NOATIME},
	{unix.ST_NODIRATIME, unix.MS_NODIRATIME},
	{unix.ST_RELATIME, unix.MS_RELATIME},
}

// withWritable runs fn with the filesystem at dir mounted read-write: the Go
// spelling of crouton's `mount -o remount,rw /sys/kernel/security`. Newer
// ChromeOS mounts securityfs read-only; if it was, it goes back to read-only
// afterwards, with its other mount options intact.
func withWritable(dir string, fn func() error) error {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return err
	}
	if uintptr(st.Flags)&unix.ST_RDONLY == 0 {
		return fn()
	}
	var keep uintptr
	for _, f := range keptFlags {
		if uintptr(st.Flags)&f.st != 0 {
			keep |= f.ms
		}
	}
	if err := unix.Mount("", dir, "", unix.MS_REMOUNT|keep, ""); err != nil {
		return fmt.Errorf("remount %s read-write: %w", dir, err)
	}
	defer unix.Mount("", dir, "", unix.MS_REMOUNT|unix.MS_RDONLY|keep, "")
	return fn()
}

package host

import "golang.org/x/sys/unix"

func mountSecurityfs(target string) error {
	if err := unix.Mount("securityfs", target, "securityfs", unix.MS_NODEV|unix.MS_NOEXEC|unix.MS_NOSUID, ""); err != nil && err != unix.EBUSY {
		return err
	}
	return unix.Mount("", target, "", unix.MS_REMOUNT|unix.MS_NODEV|unix.MS_NOEXEC|unix.MS_NOSUID, "")
}

// Package host answers questions about the machine zwieback runs on.
package host

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

// Arch returns the Linux architecture name for this binary (x86_64, aarch64).
func Arch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	case "arm":
		return "armv7h"
	default:
		return runtime.GOARCH
	}
}

// LSBRelease parses /etc/lsb-release.
func LSBRelease() map[string]string {
	out := map[string]string{}
	f, err := os.Open("/etc/lsb-release")
	if err != nil {
		return out
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		k, v, ok := strings.Cut(s.Text(), "=")
		if ok {
			out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"`)
		}
	}
	return out
}

// IsChromeOS reports whether we are on ChromeOS (or ChromeOS Flex).
func IsChromeOS() bool {
	_, ok := LSBRelease()["CHROMEOS_RELEASE_BOARD"]
	return ok
}

// Board returns the ChromeOS board name, or "" off ChromeOS.
func Board() string { return LSBRelease()["CHROMEOS_RELEASE_BOARD"] }

// RequireRoot fails unless we run as uid 0.
func RequireRoot() error {
	if os.Geteuid() != 0 {
		return errors.New("zwieback needs root: run it with sudo")
	}
	return nil
}

// ResolvConf returns the host's resolver configuration contents. On ChromeOS
// /etc/resolv.conf is a symlink into /run/shill, which ReadFile follows.
func ResolvConf() []byte {
	for _, p := range []string{"/etc/resolv.conf", "/run/shill/resolv.conf", "/var/run/shill/resolv.conf"} {
		if b, err := os.ReadFile(p); err == nil && len(b) > 0 {
			return b
		}
	}
	return []byte("nameserver 8.8.8.8\nnameserver 1.1.1.1\n")
}

// Timezone returns the host's IANA timezone name, or "" if unknown.
func Timezone() string {
	for _, p := range []string{"/var/lib/timezone/localtime", "/etc/localtime"} {
		if t, err := filepath.EvalSymlinks(p); err == nil {
			if i := strings.Index(t, "zoneinfo/"); i >= 0 {
				return t[i+len("zoneinfo/"):]
			}
		}
	}
	return ""
}

// WhitelistPath tells the ChromiumOS LSM to allow symlinks and fifos under
// path. Since R67 they are blocked on the stateful partition, which breaks a
// Linux root filesystem in fun ways. Off ChromeOS this is a no-op.
func WhitelistPath(path string) error {
	const sec = "/sys/kernel/security"
	policies := filepath.Join(sec, "chromiumos", "inode_security_policies")
	if _, err := os.Stat(policies); err != nil {
		if !IsChromeOS() {
			return nil
		}
		mounted, err := mountSecurityfs(sec)
		if err != nil {
			return fmt.Errorf("mount securityfs: %w", err)
		}
		if mounted {
			defer unix.Unmount(sec, 0)
		}
		if _, err := os.Stat(policies); err != nil {
			return nil // kernel without the policy knobs; nothing to do
		}
	}
	return withWritable(sec, func() error {
		// Order matters: touching allow_symlink first avoids a kernel crash
		// on chromeos-5.15 (crouton learned this the hard way).
		for _, knob := range []string{"allow_symlink", "allow_fifo"} {
			if err := os.WriteFile(filepath.Join(policies, knob), []byte(path), 0); err != nil {
				return fmt.Errorf("whitelist %s for %s: %w", knob, path, err)
			}
		}
		return nil
	})
}

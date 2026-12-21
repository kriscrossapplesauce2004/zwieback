package host

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func statFlags(t *testing.T, dir string) uintptr {
	t.Helper()
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		t.Fatal(err)
	}
	return uintptr(st.Flags)
}

// Mirrors newer ChromeOS: the filesystem is mounted read-only with
// nosuid,nodev,noexec, and the policy write must still get through.
func TestWithWritable(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root to mount")
	}
	for _, fstype := range []string{"tmpfs", "securityfs"} {
		t.Run(fstype, func(t *testing.T) {
			dir := t.TempDir()
			opts := uintptr(unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC)
			if err := unix.Mount(fstype, dir, fstype, opts, ""); err != nil {
				t.Skipf("mount %s: %v", fstype, err)
			}
			defer unix.Unmount(dir, unix.MNT_DETACH)
			if err := unix.Mount("", dir, "", unix.MS_REMOUNT|unix.MS_RDONLY|opts, ""); err != nil {
				t.Fatal(err)
			}
			want := uintptr(unix.ST_RDONLY | unix.ST_NOSUID | unix.ST_NODEV | unix.ST_NOEXEC)
			if f := statFlags(t, dir); f&want != want {
				t.Fatalf("setup: flags %#x", f)
			}
			err := withWritable(dir, func() error {
				if f := statFlags(t, dir); f&unix.ST_RDONLY != 0 {
					t.Errorf("still read-only inside fn: %#x", f)
				}
				if fstype == "tmpfs" {
					return os.WriteFile(filepath.Join(dir, "policy"), []byte("x"), 0o644)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if f := statFlags(t, dir); f&want != want {
				t.Errorf("not restored: flags %#x, want %#x set", f, want)
			}
			if fstype == "tmpfs" {
				if err := os.WriteFile(filepath.Join(dir, "again"), nil, 0o644); err == nil {
					t.Error("write succeeded after restore")
				}
			}
		})
	}
}

// Package chroot mounts, enters and tears down zwieback chroots.
//
// The isolation model is "it just works": the chroot shares the network,
// PID space, devices and udev state with ChromeOS, exactly like crouton.
// What it does NOT share is /run and /tmp, so the chroot can run its own
// D-Bus system bus and (fake) logind without stepping on ChromeOS.
package chroot

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	securejoin "github.com/cyphar/filepath-securejoin"
	"github.com/kriscrossapplesauce2004/zwieback/internal/host"
	"github.com/kriscrossapplesauce2004/zwieback/internal/paths"
	"golang.org/x/sys/unix"
)

// Chroot is one installed Linux environment.
type Chroot struct {
	Name string
	Src  string // on-disk root filesystem
	Root string // mount point used while running
}

// New returns the Chroot for name. It does not check that it exists.
func New(name string) *Chroot {
	return &Chroot{Name: name, Src: paths.ChrootSrc(name), Root: paths.ChrootMount(name)}
}

// ValidName reports whether name is usable as a chroot name.
func ValidName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// Exists reports whether the chroot's root filesystem is on disk.
func (c *Chroot) Exists() bool {
	fi, err := os.Stat(c.Src)
	return err == nil && fi.IsDir()
}

// Path maps an absolute path inside the chroot to a host path, resolving
// symlinks without escaping the chroot.
func (c *Chroot) Path(p string) string {
	r, err := securejoin.SecureJoin(c.Root, p)
	if err != nil {
		return filepath.Join(c.Root, p)
	}
	return r
}

// mountInfo returns mount points from /proc/self/mountinfo.
func mountInfo() ([]string, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 64<<10), 1<<20)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) > 4 {
			out = append(out, unescape(fields[4]))
		}
	}
	return out, s.Err()
}

func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// IsMountpoint reports whether p is a mount point.
func IsMountpoint(p string) bool {
	mps, err := mountInfo()
	if err != nil {
		return false
	}
	p = filepath.Clean(p)
	for _, m := range mps {
		if m == p {
			return true
		}
	}
	return false
}

// HasMountsUnder reports whether anything is mounted at or below dir.
func HasMountsUnder(dir string) bool {
	mps, err := mountInfo()
	if err != nil {
		return true // be paranoid: callers use this before deleting things
	}
	dir = filepath.Clean(dir)
	for _, m := range mps {
		if m == dir || strings.HasPrefix(m, dir+"/") {
			return true
		}
	}
	return false
}

// IsMounted reports whether the chroot root is mounted.
func (c *Chroot) IsMounted() bool { return IsMountpoint(c.Root) }

// MountBase bind-mounts the root filesystem to its run location with
// dev,exec,suid (the ChromeOS stateful partition is nosuid/noexec/nodev and
// sometimes nosymfollow), and whitelists it with the ChromiumOS LSM.
func (c *Chroot) MountBase() error {
	if err := os.MkdirAll(paths.MountRoot, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(paths.MountRoot, 0o700)
	if err := os.MkdirAll(c.Root, 0o755); err != nil {
		return err
	}
	if err := host.WhitelistPath(c.Src); err != nil {
		return err
	}
	if err := host.WhitelistPath(c.Root); err != nil {
		return err
	}
	if c.IsMounted() {
		return nil
	}
	if err := unix.Mount(c.Src, c.Root, "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("bind %s: %w", c.Src, err)
	}
	// A bind remount with no flags clears nosuid, nodev, noexec, ro and
	// ChromeOS's nosymfollow on this mount only.
	if err := unix.Mount("", c.Root, "", unix.MS_BIND|unix.MS_REMOUNT, ""); err != nil {
		return fmt.Errorf("remount %s dev,exec,suid: %w", c.Root, err)
	}
	if err := unix.Mount("", c.Root, "", unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make %s private: %w", c.Root, err)
	}
	return nil
}

func (c *Chroot) mkdir(p string, mode os.FileMode) (string, error) {
	t := filepath.Join(c.Root, p)
	if fi, err := os.Lstat(t); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		// Never mount over a symlink: it could point anywhere on the host.
		if err := os.Remove(t); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(t, mode); err != nil {
		return "", err
	}
	return t, nil
}

func (c *Chroot) bind(src, dst string, ro, recursive bool) error {
	if _, err := os.Stat(src); err != nil {
		return nil // host lacks it; skip
	}
	t, err := c.mkdir(dst, 0o755)
	if err != nil {
		return err
	}
	if IsMountpoint(t) {
		return nil
	}
	flags := uintptr(unix.MS_BIND)
	if recursive {
		flags |= unix.MS_REC
	}
	if err := unix.Mount(src, t, "", flags, ""); err != nil {
		return fmt.Errorf("bind %s -> %s: %w", src, t, err)
	}
	if recursive {
		if err := unix.Mount("", t, "", unix.MS_SLAVE|unix.MS_REC, ""); err != nil {
			return fmt.Errorf("make %s rslave: %w", t, err)
		}
	}
	if ro {
		if err := unix.Mount("", t, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV, ""); err != nil {
			return fmt.Errorf("remount %s ro: %w", t, err)
		}
	}
	return nil
}

func (c *Chroot) tmpfs(dst string, opts string, flags uintptr) error {
	t, err := c.mkdir(dst, 0o755)
	if err != nil {
		return err
	}
	if IsMountpoint(t) {
		return nil
	}
	if err := unix.Mount("tmpfs", t, "tmpfs", flags, opts); err != nil {
		return fmt.Errorf("tmpfs %s: %w", t, err)
	}
	return nil
}

// Mount sets up everything needed to run programs in the chroot. It is
// idempotent.
func (c *Chroot) Mount() error {
	if !c.Exists() {
		return fmt.Errorf("chroot %q does not exist", c.Name)
	}
	if err := c.MountBase(); err != nil {
		return err
	}
	if err := c.bind("/dev", "/dev", false, true); err != nil {
		return err
	}
	if t, err := c.mkdir("/proc", 0o555); err != nil {
		return err
	} else if !IsMountpoint(t) {
		if err := unix.Mount("proc", t, "proc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
			return fmt.Errorf("mount proc: %w", err)
		}
	}
	if err := c.bind("/sys", "/sys", false, true); err != nil {
		return err
	}
	// ChromeOS runs SELinux. If the chroot's userland sees it, half the
	// tools think they must label files. Mask it with a fake, permissive one.
	if sel := filepath.Join(c.Root, "sys/fs/selinux"); IsMountpoint(sel) {
		if err := unix.Unmount(sel, unix.MNT_DETACH); err == nil {
			if err := unix.Mount("none", sel, "tmpfs", 0, "mode=0755"); err == nil {
				_ = os.WriteFile(filepath.Join(sel, "enforce"), []byte("0"), 0o444)
				_ = unix.Mount("", sel, "", unix.MS_REMOUNT|unix.MS_RDONLY, "")
			}
		}
	}
	// Private /run: our own dbus, fake logind state, XDG_RUNTIME_DIRs.
	if err := c.tmpfs("/run", "mode=0755", unix.MS_NOSUID|unix.MS_NODEV); err != nil {
		return err
	}
	for _, d := range []string{"/run/lock", "/run/dbus", "/run/user", "/run/systemd"} {
		if _, err := c.mkdir(d, 0o755); err != nil {
			return err
		}
	}
	_ = os.Chmod(filepath.Join(c.Root, "run/lock"), 0o1777)
	// libinput and Mesa need udev's device database; share ChromeOS's.
	if err := c.bind("/run/udev", "/run/udev", true, false); err != nil {
		return err
	}
	if err := os.MkdirAll(paths.CtlDir, 0o755); err != nil {
		return err
	}
	if err := c.bind(paths.CtlDir, paths.ChrootSocketDir, false, false); err != nil {
		return err
	}
	if err := c.tmpfs("/tmp", "mode=1777", unix.MS_NOSUID|unix.MS_NODEV); err != nil {
		return err
	}
	// systemd-tmpfiles normally makes these at boot. Xwayland can't start
	// without .X11-unix ("Could not find a free socket for the XServer").
	for _, d := range []string{"/tmp/.X11-unix", "/tmp/.ICE-unix"} {
		t := filepath.Join(c.Root, d)
		if err := os.Mkdir(t, 0o755); err != nil && !os.IsExist(err) {
			return err
		}
		if err := os.Chmod(t, 0o777|os.ModeSticky); err != nil {
			return err
		}
	}
	return c.syncResolvConf()
}

func (c *Chroot) syncResolvConf() error {
	p := filepath.Join(c.Root, "etc/resolv.conf")
	if fi, err := os.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		os.Remove(p) // e.g. a systemd-resolved stub link that can't work here
	}
	return os.WriteFile(p, host.ResolvConf(), 0o644)
}

// Processes returns PIDs whose root directory is inside the chroot.
func (c *Chroot) Processes() []int {
	ents, _ := os.ReadDir("/proc")
	var pids []int
	self := os.Getpid()
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		root, err := os.Readlink(filepath.Join("/proc", e.Name(), "root"))
		if err != nil {
			continue
		}
		if root == c.Root || strings.HasPrefix(root, c.Root+"/") || root == c.Src || strings.HasPrefix(root, c.Src+"/") {
			pids = append(pids, pid)
		}
	}
	return pids
}

// KillAll terminates every process in the chroot: SIGTERM, then SIGKILL.
func (c *Chroot) KillAll(grace time.Duration) {
	pids := c.Processes()
	if len(pids) == 0 {
		return
	}
	for _, p := range pids {
		_ = syscall.Kill(p, syscall.SIGTERM)
	}
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if len(c.Processes()) == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, p := range c.Processes() {
		_ = syscall.Kill(p, syscall.SIGKILL)
	}
	time.Sleep(200 * time.Millisecond)
}

// Unmount kills everything in the chroot and removes all of its mounts.
func (c *Chroot) Unmount() error {
	c.KillAll(5 * time.Second)
	mps, err := mountInfo()
	if err != nil {
		return err
	}
	var mine []string
	for _, m := range mps {
		if m == c.Root || strings.HasPrefix(m, c.Root+"/") {
			mine = append(mine, m)
		}
	}
	// Deepest first.
	sort.Slice(mine, func(i, j int) bool { return len(mine[i]) > len(mine[j]) })
	var errs []error
	seen := map[string]bool{}
	for _, m := range mine {
		if seen[m] {
			continue
		}
		seen[m] = true
		if err := unix.Unmount(m, unix.MNT_DETACH); err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
			errs = append(errs, fmt.Errorf("umount %s: %w", m, err))
		}
	}
	return errors.Join(errs...)
}

// User is an account from the chroot's /etc/passwd.
type User struct {
	Name   string
	UID    uint32
	GID    uint32
	Home   string
	Shell  string
	Groups []uint32
}

// LookupUser finds name (or a numeric uid) in the chroot's passwd file.
func (c *Chroot) LookupUser(name string) (*User, error) {
	root := c.Root
	if !c.IsMounted() {
		root = c.Src
	}
	pw, err := os.ReadFile(filepath.Join(root, "etc/passwd"))
	if err != nil {
		return nil, err
	}
	var u *User
	for _, line := range strings.Split(string(pw), "\n") {
		f := strings.Split(line, ":")
		if len(f) < 7 {
			continue
		}
		if f[0] == name || f[2] == name {
			uid, _ := strconv.ParseUint(f[2], 10, 32)
			gid, _ := strconv.ParseUint(f[3], 10, 32)
			u = &User{Name: f[0], UID: uint32(uid), GID: uint32(gid), Home: f[5], Shell: f[6]}
			break
		}
	}
	if u == nil {
		return nil, fmt.Errorf("no user %q in chroot %s", name, c.Name)
	}
	gr, _ := os.ReadFile(filepath.Join(root, "etc/group"))
	for _, line := range strings.Split(string(gr), "\n") {
		f := strings.Split(line, ":")
		if len(f) < 4 {
			continue
		}
		for _, m := range strings.Split(f[3], ",") {
			if m == u.Name {
				gid, _ := strconv.ParseUint(f[2], 10, 32)
				u.Groups = append(u.Groups, uint32(gid))
			}
		}
	}
	if u.Shell == "" {
		u.Shell = "/bin/sh"
	}
	return u, nil
}

// HostDeviceGroups returns the host group IDs that own GPU and sound device
// nodes. ChromeOS and Arch disagree about group numbers, so instead of
// editing /etc/group we just hand these gids to chroot processes directly.
func HostDeviceGroups() []uint32 {
	seen := map[uint32]bool{}
	var out []uint32
	for _, glob := range []string{"/dev/dri/*", "/dev/snd/*", "/dev/mali*"} {
		ms, _ := filepath.Glob(glob)
		for _, m := range ms {
			var st unix.Stat_t
			if unix.Stat(m, &st) == nil && st.Gid != 0 && !seen[st.Gid] {
				seen[st.Gid] = true
				out = append(out, st.Gid)
			}
		}
	}
	return out
}

// LookPath finds an executable inside the chroot.
func (c *Chroot) LookPath(name string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	for _, dir := range []string{"/usr/local/sbin", "/usr/local/bin", "/usr/bin", "/usr/sbin", "/bin", "/sbin"} {
		p := filepath.Join(dir, name)
		fi, err := os.Stat(c.Path(p))
		if err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s: not found in chroot %s", name, c.Name)
}

// DefaultPath is PATH inside the chroot.
const DefaultPath = "/usr/local/sbin:/usr/local/bin:/usr/bin:/usr/sbin:/bin:/sbin"

// Command builds an exec.Cmd that runs argv inside the chroot as u (nil
// means root). env is the complete environment.
func (c *Chroot) Command(u *User, argv []string, env []string) (*exec.Cmd, error) {
	if len(argv) == 0 {
		return nil, errors.New("empty command")
	}
	p, err := c.LookPath(argv[0])
	if err != nil {
		return nil, err
	}
	cmd := &exec.Cmd{Path: p, Args: argv, Env: env, Dir: "/"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Chroot: c.Root}
	if u != nil {
		groups := append([]uint32{}, u.Groups...)
		groups = append(groups, HostDeviceGroups()...)
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: u.UID, Gid: u.GID, Groups: groups}
		if fi, err := os.Stat(c.Path(u.Home)); err == nil && fi.IsDir() {
			cmd.Dir = u.Home
		}
	}
	return cmd, nil
}

// UserEnv is a login-ish environment for u inside the chroot.
func (c *Chroot) UserEnv(u *User) []string {
	env := []string{
		"PATH=" + DefaultPath,
		"HOME=" + u.Home,
		"USER=" + u.Name,
		"LOGNAME=" + u.Name,
		"SHELL=" + u.Shell,
		"LANG=" + c.Lang(),
	}
	if t := os.Getenv("TERM"); t != "" {
		env = append(env, "TERM="+t)
	}
	env = append(env, ProxyEnv()...)
	if u.UID != 0 {
		env = append(env, fmt.Sprintf("XDG_RUNTIME_DIR=/run/user/%d", u.UID))
	}
	return env
}

// ProxyEnv passes the host's proxy settings through, for networks (schools,
// offices) that force traffic through an HTTP proxy.
func ProxyEnv() []string {
	var out []string
	for _, k := range []string{"http_proxy", "https_proxy", "no_proxy", "all_proxy", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY"} {
		if v, ok := os.LookupEnv(k); ok {
			out = append(out, k+"="+v)
		}
	}
	return out
}

// RootUser is the chroot's root account.
func RootUser() *User { return &User{Name: "root", Home: "/root", Shell: "/bin/bash"} }

// Lang reads LANG from the chroot's /etc/locale.conf.
func (c *Chroot) Lang() string {
	b, err := os.ReadFile(c.Path("/etc/locale.conf"))
	if err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(l), "LANG="); ok {
				return strings.Trim(v, `"`)
			}
		}
	}
	return "C.UTF-8"
}

// EnsureRuntimeDir creates /run/user/UID for u inside the chroot.
func (c *Chroot) EnsureRuntimeDir(u *User) (string, error) {
	p := fmt.Sprintf("/run/user/%d", u.UID)
	t := filepath.Join(c.Root, p)
	if err := os.MkdirAll(t, 0o700); err != nil {
		return "", err
	}
	if err := os.Chown(t, int(u.UID), int(u.GID)); err != nil {
		return "", err
	}
	return p, os.Chmod(t, 0o700)
}

// Run runs argv as root inside the chroot with stdio attached, returning an
// error if it exits non-zero.
func (c *Chroot) Run(argv ...string) error {
	r := RootUser()
	cmd, err := c.Command(nil, argv, append(c.UserEnv(r), "DEBIAN_FRONTEND=noninteractive"))
	if err != nil {
		return err
	}
	cmd.Dir = "/"
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("[%s] %s: %w", c.Name, strings.Join(argv, " "), err)
	}
	return nil
}

// RunAs runs argv inside the chroot as u with stdio attached, from u's home.
func (c *Chroot) RunAs(u *User, argv ...string) error {
	cmd, err := c.Command(u, argv, c.UserEnv(u))
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("[%s] %s: %w", c.Name, strings.Join(argv, " "), err)
	}
	return nil
}

// RunCapture is Run that also returns the tail of stderr, for callers that
// need to react to specific failures. stdout stays on the terminal so tools
// like pacman still see a TTY and draw their progress bars.
func (c *Chroot) RunCapture(argv ...string) (string, error) {
	r := RootUser()
	cmd, err := c.Command(nil, argv, c.UserEnv(r))
	if err != nil {
		return "", err
	}
	cmd.Dir = "/"
	t := &tailBuf{max: 64 << 10}
	cmd.Stdout = os.Stdout
	cmd.Stderr = io.MultiWriter(os.Stderr, t)
	if err := cmd.Run(); err != nil {
		return t.String(), fmt.Errorf("[%s] %s: %w", c.Name, strings.Join(argv, " "), err)
	}
	return t.String(), nil
}

type tailBuf struct {
	b   []byte
	max int
}

func (t *tailBuf) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = t.b[len(t.b)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuf) String() string { return string(t.b) }

// RunInput is Run with stdin fed from input and output suppressed.
func (c *Chroot) RunInput(input string, argv ...string) error {
	r := RootUser()
	cmd, err := c.Command(nil, argv, c.UserEnv(r))
	if err != nil {
		return err
	}
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("[%s] %s: %w: %s", c.Name, argv[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Output runs argv as root and returns stdout.
func (c *Chroot) Output(argv ...string) (string, error) {
	r := RootUser()
	cmd, err := c.Command(nil, argv, c.UserEnv(r))
	if err != nil {
		return "", err
	}
	out, err := cmd.Output()
	return string(out), err
}

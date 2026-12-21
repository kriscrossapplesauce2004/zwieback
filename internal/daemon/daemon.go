// Package daemon is the long-running zwieback process: it keeps the chroot
// mounted, runs the chroot's D-Bus system bus and our fake logind, owns the
// fake VTs, listens for hotkeys and serves the control socket.
package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/kriscrossapplesauce2004/zwieback/internal/chromeos"
	"github.com/kriscrossapplesauce2004/zwieback/internal/chroot"
	"github.com/kriscrossapplesauce2004/zwieback/internal/ctl"
	"github.com/kriscrossapplesauce2004/zwieback/internal/distro"
	"github.com/kriscrossapplesauce2004/zwieback/internal/evdev"
	"github.com/kriscrossapplesauce2004/zwieback/internal/gpu"
	"github.com/kriscrossapplesauce2004/zwieback/internal/host"
	"github.com/kriscrossapplesauce2004/zwieback/internal/logind"
	"github.com/kriscrossapplesauce2004/zwieback/internal/meta"
	"github.com/kriscrossapplesauce2004/zwieback/internal/paths"
	"github.com/kriscrossapplesauce2004/zwieback/internal/vt"
	"golang.org/x/sys/unix"
)

type daemon struct {
	c        *chroot.Chroot
	meta     *meta.Meta
	user     *chroot.User
	log      *log.Logger
	vt       *vt.Manager
	gpu      gpu.Info
	shutdown chan struct{}
	helpers  []*exec.Cmd
	ctx      context.Context
	applying atomic.Bool
}

// Run runs the daemon for chroot name until stopped.
func Run(name string) (err error) {
	logger := log.New(os.Stdout, "", log.LstdFlags|log.Lmicroseconds)
	if err := host.RequireRoot(); err != nil {
		return err
	}
	if ctl.DaemonRunning() {
		return errors.New("a zwieback daemon is already running")
	}
	m, err := meta.Load(name)
	if err != nil {
		return fmt.Errorf("no chroot %q", name)
	}
	d := &daemon{c: chroot.New(name), meta: m, log: logger, shutdown: make(chan struct{})}
	logger.Printf("zwieback daemon starting for %s (%s/%s) on %s", name, m.Distro, m.Arch, describeHost())

	if err := d.c.Mount(); err != nil {
		return err
	}
	defer func() {
		logger.Printf("unmounting %s", name)
		if uerr := d.c.Unmount(); uerr != nil {
			logger.Printf("unmount: %v", uerr)
		}
	}()
	if d.user, err = d.c.LookupUser(m.User); err != nil {
		return err
	}
	if err := installSelf(d.c); err != nil {
		logger.Printf("could not copy zwieback into the chroot: %v", err)
	}
	d.gpu = gpu.Detect()
	logger.Printf("gpu: %s", d.gpu)
	if m.Desktop {
		mali := false
		if m.GPU == "mali" {
			// Restaged every start: a ChromeOS update can bring a new blob.
			if lib, err := gpu.PrepareMali(d.c.Root); err != nil {
				logger.Printf("gpu: Mali driver mode unavailable, using %s: %v", d.gpu, err)
			} else {
				mali = true
				logger.Printf("gpu: Mali driver mode (experimental), using the host's %s", lib)
			}
		}
		if err := gpu.WriteDenialConf(d.c.Root, d.gpu, mali); err != nil {
			logger.Printf("gpu: writing session.conf: %v", err)
		}
	}

	conn, busDone, err := d.startBus()
	if err != nil {
		return err
	}
	defer conn.Close()

	lg, err := logind.New(conn, d.c.Root, logger)
	if err != nil {
		return err
	}
	lg.AllowAnyDevice = os.Getenv("ZWIEBACK_TEST_ANY_DEVICE") == "1"
	d.startHelpers()

	cros := chromeos.Connect(logger)
	d.vt = vt.New(lg, cros, logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.ctx = ctx
	go evdev.Listen(ctx, func(slot int) {
		logger.Printf("hotkey: slot %d", slot)
		if err := d.vt.Switch(slot); err != nil {
			logger.Printf("hotkey: %v", err)
		}
	}, func() bool { return d.vt.Active() != 1 }, logger)

	ln, err := d.listen()
	if err != nil {
		return err
	}
	defer os.Remove(paths.Socket)
	go d.serve(ln)
	logger.Printf("ready; control socket %s", paths.Socket)

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	select {
	case s := <-sigs:
		logger.Printf("got %v; shutting down", s)
	case <-d.shutdown:
		logger.Printf("shutdown requested")
	case <-busDone:
		logger.Printf("chroot dbus-daemon died; shutting down")
	}
	ln.Close()
	d.vt.StopAll(5 * time.Second)
	cancel()
	for _, h := range d.helpers {
		if h.Process != nil {
			_ = h.Process.Signal(syscall.SIGTERM)
		}
	}
	return nil
}

func describeHost() string {
	if b := host.Board(); b != "" {
		return "ChromeOS board " + b
	}
	return "non-ChromeOS host"
}

// installSelf copies this binary into the chroot so `zwieback switch` etc.
// work from a Linux terminal.
func installSelf(c *chroot.Chroot) error {
	self, err := os.Open("/proc/self/exe")
	if err != nil {
		return err
	}
	defer self.Close()
	dst := filepath.Join(c.Root, "usr/local/bin/zwieback")
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, self); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// startBus runs the chroot's own dbus-daemon --system and connects to it.
func (d *daemon) startBus() (*dbus.Conn, <-chan struct{}, error) {
	conn, done, err := d.tryBus([]string{"--system"})
	if err == nil || !errors.Is(err, errBusExited) {
		return conn, done, err
	}
	// ChromeOS locks root's securebits, so dbus-daemon's switch to the dbus
	// user ("Failed to drop capabilities") is refused. Run it as root from a
	// copy of system.conf without <user>; the chroot shares everything with
	// the host anyway.
	cfg, cerr := d.rootBusConfig()
	if cerr != nil {
		return nil, nil, fmt.Errorf("%w; and writing a fallback config: %v", err, cerr)
	}
	d.log.Printf("dbus-daemon could not drop privileges; running the chroot bus as root")
	return d.tryBus([]string{"--config-file=" + cfg})
}

var errBusExited = errors.New("dbus-daemon exited during startup (see log)")

var busUser = regexp.MustCompile(`(?s)<user>.*?</user>`)

// rootBusConfig writes system.conf minus <user> next to the original, so its
// relative includes still resolve, and returns its path inside the chroot.
func (d *daemon) rootBusConfig() (string, error) {
	const orig = "/usr/share/dbus-1/system.conf"
	const out = "/usr/share/dbus-1/zwieback-system.conf"
	b, err := os.ReadFile(d.c.Path(orig))
	if err != nil {
		return "", err
	}
	conf := "<!-- Generated by zwieback from system.conf: no <user>, so the bus stays root. -->\n" +
		busUser.ReplaceAllString(string(b), "")
	return out, os.WriteFile(d.c.Path(out), []byte(conf), 0o644)
}

func (d *daemon) tryBus(args []string) (*dbus.Conn, <-chan struct{}, error) {
	sock := filepath.Join(d.c.Root, "run/dbus/system_bus_socket")
	_ = os.Remove(sock)
	if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
		return nil, nil, err
	}
	argv := append([]string{"dbus-daemon"}, args...)
	argv = append(argv, "--nofork", "--nopidfile", "--nosyslog")
	cmd, err := d.c.Command(nil, argv, d.c.UserEnv(chroot.RootUser()))
	if err != nil {
		return nil, nil, err
	}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stdout
	cmd.SysProcAttr.Setsid = true
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("start dbus-daemon: %w", err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		select {
		case <-done:
			return nil, nil, errBusExited
		default:
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			<-done
			return nil, nil, errors.New("dbus-daemon did not create its socket")
		}
		time.Sleep(50 * time.Millisecond)
	}
	d.helpers = append(d.helpers, cmd)
	conn, err := dbus.Connect("unix:path=" + sock)
	if err != nil {
		return nil, nil, fmt.Errorf("connect to chroot bus: %w", err)
	}
	d.log.Printf("chroot system bus up (pid %d)", cmd.Process.Pid)
	return conn, done, nil
}

// startHelpers runs system services that D-Bus would normally activate
// through systemd. Arch's dbus-daemon no longer ships the setuid activation
// helper, so we start what desktops actually need by hand.
func (d *daemon) startHelpers() {
	for _, argv := range [][]string{
		{"/usr/lib/polkit-1/polkitd", "--no-debug"},
	} {
		if _, err := os.Stat(d.c.Path(argv[0])); err != nil {
			continue
		}
		cmd, err := d.c.Command(nil, argv, d.c.UserEnv(chroot.RootUser()))
		if err != nil {
			continue
		}
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stdout
		cmd.SysProcAttr.Setsid = true
		if err := cmd.Start(); err != nil {
			d.log.Printf("start %s: %v", argv[0], err)
			continue
		}
		go cmd.Wait()
		d.helpers = append(d.helpers, cmd)
		d.log.Printf("started %s (pid %d)", filepath.Base(argv[0]), cmd.Process.Pid)
	}
}

// launch starts a Wayland session for slot as the chroot user.
func (d *daemon) launch(argv []string) vt.Launch {
	return func(slot int, s *logind.Session) (*exec.Cmd, error) {
		u := d.user
		rt, err := d.c.EnsureRuntimeDir(u)
		if err != nil {
			return nil, err
		}
		env := d.c.UserEnv(u)
		env = append(env,
			"XDG_RUNTIME_DIR="+rt,
			"XDG_SESSION_ID="+s.ID,
			"XDG_SEAT=seat0",
			"XDG_VTNR="+strconv.Itoa(slot),
			"XDG_SESSION_TYPE=wayland",
			"XDG_SESSION_CLASS=user",
			"LIBSEAT_BACKEND=logind",
		)
		full := argv
		if _, err := d.c.LookPath("dbus-run-session"); err == nil {
			full = append([]string{"dbus-run-session", "--"}, argv...)
		}
		cmd, err := d.c.Command(u, full, env)
		if err != nil {
			return nil, err
		}
		cmd.SysProcAttr.Setsid = true
		if err := os.MkdirAll(paths.LogDir(), 0o755); err != nil {
			return nil, err
		}
		lf, err := os.Create(filepath.Join(paths.LogDir(), fmt.Sprintf("%s-slot%d.log", d.c.Name, slot)))
		if err != nil {
			return nil, err
		}
		defer lf.Close()
		cmd.Stdout, cmd.Stderr = lf, lf
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		if d.meta.PluginsPending && filepath.Base(argv[0]) == "denial-session" {
			go d.applyPlugins(rt, cmd.Process.Pid)
		}
		return cmd, nil
	}
}

// applyPlugins builds and switches to the plugin selection made at create
// time. denial-plugins only does that from inside a running Denial, so wait
// for the session's control socket, then run it as the user.
func (d *daemon) applyPlugins(rt string, sessionPid int) {
	if !d.applying.CompareAndSwap(false, true) {
		return
	}
	defer d.applying.Store(false)
	sock := d.c.Path(rt + "/denial/control.sock")
	deadline := time.Now().Add(5 * time.Minute)
	for {
		if fi, err := os.Stat(sock); err == nil && fi.Mode()&os.ModeSocket != 0 {
			break
		}
		// Only ESRCH means gone: on ChromeOS, SELinux can refuse even
		// signal 0 to a session we started.
		if time.Now().After(deadline) || syscall.Kill(sessionPid, 0) == syscall.ESRCH {
			d.log.Printf("plugins: Denial never came up; will try at the next login")
			return
		}
		select {
		case <-d.ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
	// Let the shell finish starting before we swap it out from under itself.
	select {
	case <-d.ctx.Done():
		return
	case <-time.After(10 * time.Second):
	}

	lf, err := os.OpenFile(filepath.Join(paths.LogDir(), d.c.Name+"-plugins.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		d.log.Printf("plugins: %v", err)
		return
	}
	defer lf.Close()
	env := append(d.c.UserEnv(d.user), "XDG_RUNTIME_DIR="+rt)
	cmd, err := d.c.Command(d.user, []string{"denial-plugins", "apply"}, env)
	if err != nil {
		d.log.Printf("plugins: %v", err)
		return
	}
	cmd.Stdout, cmd.Stderr = lf, lf
	cmd.SysProcAttr.Setsid = true
	d.log.Printf("plugins: building and applying %s (log: %s)", d.meta.Rice, lf.Name())
	if err := cmd.Start(); err != nil {
		d.log.Printf("plugins: %v", err)
		return
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-d.ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		<-done
		return
	}
	if err != nil {
		d.log.Printf("plugins: denial-plugins apply failed: %v; will retry at the next login, or run it yourself in a Denial terminal", err)
		return
	}
	// Reload first: `zwieback gpu` may have changed the file since we started.
	m := d.meta
	if fresh, err := meta.Load(d.meta.Name); err == nil {
		m = fresh
	}
	m.PluginsPending = false
	d.meta.PluginsPending = false
	if err := m.Save(); err != nil {
		d.log.Printf("plugins: saving metadata: %v", err)
	}
	d.log.Printf("plugins: %s applied", d.meta.Rice)
}

func (d *daemon) listen() (net.Listener, error) {
	if err := os.MkdirAll(paths.CtlDir, 0o755); err != nil {
		return nil, err
	}
	_ = os.Remove(paths.Socket)
	ln, err := net.Listen("unix", paths.Socket)
	if err != nil {
		return nil, err
	}
	// Reachable from inside the chroot; serve() checks who's calling.
	if err := os.Chmod(paths.Socket, 0o666); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

func (d *daemon) serve(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go d.handle(c.(*net.UnixConn))
	}
}

func peerUID(c *net.UnixConn) (uint32, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var cerr error
	err = raw.Control(func(fd uintptr) {
		cred, cerr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	})
	if err != nil {
		return 0, err
	}
	if cerr != nil {
		return 0, cerr
	}
	return cred.Uid, nil
}

func (d *daemon) handle(c *net.UnixConn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(60 * time.Second))
	enc := json.NewEncoder(c)
	reply := func(r ctl.Response) { _ = enc.Encode(r) }
	fail := func(err error) { reply(ctl.Response{Error: err.Error()}) }

	uid, err := peerUID(c)
	if err != nil {
		fail(err)
		return
	}
	// Root, or the chroot's own user (from a terminal inside Linux).
	if uid != 0 && uid != d.user.UID {
		fail(fmt.Errorf("uid %d may not control zwieback", uid))
		return
	}
	var req ctl.Request
	if err := json.NewDecoder(c).Decode(&req); err != nil {
		fail(err)
		return
	}
	switch req.Cmd {
	case "status":
		reply(ctl.Response{OK: true, Status: &ctl.Status{
			Version: ctl.Version, Chroot: d.c.Name, Active: d.vt.Active(), Slots: d.vt.Slots(), GPU: d.gpu.String(), Host: describeHost(),
		}})
	case "switch":
		if err := d.vt.Switch(req.Slot); err != nil {
			fail(err)
			return
		}
		reply(ctl.Response{OK: true, Slot: req.Slot})
	case "start":
		argv := req.Argv
		if len(argv) == 0 {
			dist, err := distro.Get(d.meta.Distro)
			if err != nil {
				fail(err)
				return
			}
			argv = dist.DefaultSession()
		}
		if req.User != "" && req.User != d.user.Name {
			fail(fmt.Errorf("sessions run as %s", d.user.Name))
			return
		}
		slot, err := d.vt.Start(req.Slot, d.user.UID, d.user.Name, argv, req.Switch, d.launch(argv))
		if err != nil {
			fail(err)
			return
		}
		reply(ctl.Response{OK: true, Slot: slot})
	case "stop":
		if err := d.vt.Stop(req.Slot, 5*time.Second); err != nil {
			fail(err)
			return
		}
		reply(ctl.Response{OK: true})
	case "shutdown":
		reply(ctl.Response{OK: true})
		select {
		case <-d.shutdown:
		default:
			close(d.shutdown)
		}
	default:
		fail(fmt.Errorf("unknown command %q", req.Cmd))
	}
}

package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kriscrossapplesauce2004/zwieback/internal/chroot"
	"github.com/kriscrossapplesauce2004/zwieback/internal/ctl"
	"github.com/kriscrossapplesauce2004/zwieback/internal/daemon"
	"github.com/kriscrossapplesauce2004/zwieback/internal/host"
	"github.com/kriscrossapplesauce2004/zwieback/internal/meta"
	"github.com/kriscrossapplesauce2004/zwieback/internal/paths"
)

// onHost reports whether we're on ChromeOS's side (vs inside a chroot).
func onHost() bool {
	_, err := os.Stat(paths.ChrootSocketDir + "/zwieback.sock")
	if err == nil {
		if _, err := os.Stat(paths.Socket); err != nil {
			return false
		}
	}
	return true
}

// ensureDaemon starts the daemon for name if none is running.
func ensureDaemon(name string) error {
	if resp, err := ctl.Call(ctl.Request{Cmd: "status"}, 3*time.Second); err == nil {
		st := resp.Status
		if st.Chroot != name {
			return fmt.Errorf("the daemon is running chroot %q; stop it first (sudo zwieback stop --all)", st.Chroot)
		}
		if st.Version == ctl.Version {
			return nil
		}
		old := st.Version
		if old == "" {
			old = "an older version"
		}
		if len(st.Slots) > 0 || !onHost() {
			fmt.Fprintf(os.Stderr, "warning: the running daemon is %s, this is %s; fixes won't apply until `sudo zwieback stop --all`\n", old, ctl.Version)
			return nil
		}
		// Idle daemon from before an update: swap it for this binary.
		fmt.Fprintf(os.Stderr, "Restarting the daemon (%s -> %s)...\n", old, ctl.Version)
		if _, err := ctl.Call(ctl.Request{Cmd: "shutdown"}, 10*time.Second); err != nil {
			return err
		}
		c := chroot.New(name)
		for i := 0; i < 300 && (ctl.DaemonRunning() || c.IsMounted()); i++ {
			time.Sleep(100 * time.Millisecond)
		}
		if ctl.DaemonRunning() || c.IsMounted() {
			return errors.New("the old daemon didn't shut down; try sudo zwieback stop --all")
		}
	}
	if !onHost() {
		return errors.New("zwieback daemon not running; start it from ChromeOS: sudo zwieback start")
	}
	if err := host.RequireRoot(); err != nil {
		return err
	}
	if err := os.MkdirAll(paths.LogDir(), 0o755); err != nil {
		return err
	}
	logPath := filepath.Join(paths.LogDir(), "daemon-"+name+".log")
	lf, err := os.Create(logPath)
	if err != nil {
		return err
	}
	defer lf.Close()
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, "daemon", "-n", name)
	cmd.Stdout, cmd.Stderr = lf, lf
	cmd.Env = os.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	fmt.Fprintf(os.Stderr, "Starting zwieback daemon for %s (log: %s)...\n", name, logPath)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-exited:
			return fmt.Errorf("daemon exited (%v); log:\n%s", err, tail(logPath, 20))
		default:
		}
		if ctl.DaemonRunning() {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("daemon did not come up; log:\n%s", tail(logPath, 20))
}

func tail(path string, n int) string {
	b, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func cmdStart(args []string) error {
	fs := flag.NewFlagSet("start", flag.ExitOnError)
	name := fs.String("n", "", "chroot name")
	slot := fs.Int("s", 0, "slot (2-10; default: first free)")
	noSwitch := fs.Bool("no-switch", false, "start in the background without switching to it")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: zwieback start [-n name] [-s slot] [--no-switch] [-- command args...]")
		fmt.Fprintln(os.Stderr, "  default command: denial-session. Example: zwieback start -s 3 -- sway")
	}
	fs.Parse(args)
	if onHost() {
		c, _, err := pickChroot(*name)
		if err != nil {
			return err
		}
		if err := ensureDaemon(c.Name); err != nil {
			return err
		}
	}
	resp, err := ctl.Call(ctl.Request{Cmd: "start", Slot: *slot, Argv: fs.Args(), Switch: !*noSwitch}, 60*time.Second)
	if err != nil {
		return err
	}
	fmt.Printf("Started in slot %d. Back to ChromeOS: Ctrl+Alt+F1 (inside Linux) or `zwieback switch 1`.\n", resp.Slot)
	return nil
}

func cmdSwitch(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: zwieback switch SLOT   (1 = ChromeOS)")
	}
	n, err := strconv.Atoi(args[0])
	if err != nil {
		return fmt.Errorf("bad slot %q", args[0])
	}
	_, err = ctl.Call(ctl.Request{Cmd: "switch", Slot: n}, 30*time.Second)
	return err
}

func cmdStop(args []string) error {
	fs := flag.NewFlagSet("stop", flag.ExitOnError)
	slot := fs.Int("s", 0, "slot to stop")
	all := fs.Bool("all", false, "stop every session, the daemon, and unmount (kills all chroot processes)")
	fs.Parse(args)
	if *all {
		st, err := ctl.Call(ctl.Request{Cmd: "status"}, 5*time.Second)
		if err != nil && st == nil && onHost() {
			// No daemon: clean up after a crashed one, if anything is left.
			return unmountOrphans()
		}
		if err != nil {
			return err
		}
		if _, err := ctl.Call(ctl.Request{Cmd: "shutdown"}, 10*time.Second); err != nil {
			return err
		}
		if onHost() {
			// The socket goes away first; wait for the unmount to finish too.
			c := chroot.New(st.Status.Chroot)
			for i := 0; i < 300 && (ctl.DaemonRunning() || c.IsMounted()); i++ {
				time.Sleep(100 * time.Millisecond)
			}
			if c.IsMounted() {
				return fmt.Errorf("chroot %s is still mounted; see %s", c.Name, filepath.Join(paths.LogDir(), "daemon-"+c.Name+".log"))
			}
		}
		return nil
	}
	if *slot == 0 {
		return errors.New("say which: -s SLOT or --all")
	}
	_, err := ctl.Call(ctl.Request{Cmd: "stop", Slot: *slot}, 30*time.Second)
	return err
}

func cmdStatus(args []string) error {
	resp, err := ctl.Call(ctl.Request{Cmd: "status"}, 5*time.Second)
	if err != nil {
		if resp != nil {
			return err // the daemon answered and said no
		}
		fmt.Println("daemon: not running")
		return nil
	}
	s := resp.Status
	fmt.Printf("chroot:  %s\nhost:    %s\ngpu:     %s\n", s.Chroot, s.Host, s.GPU)
	mark := func(n int) string {
		if n == s.Active {
			return "*"
		}
		return " "
	}
	fmt.Printf("%s slot 1   ChromeOS\n", mark(1))
	for _, sl := range s.Slots {
		fmt.Printf("%s slot %-3d %s (user %s, pid %d)\n", mark(sl.Slot), sl.Slot, strings.Join(sl.Argv, " "), sl.User, sl.PID)
	}
	return nil
}

func cmdDaemon(args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	name := fs.String("n", "", "chroot name")
	fs.Parse(args)
	if *name == "" {
		return errors.New("daemon needs -n")
	}
	return daemon.Run(*name)
}

// unmountOrphans unmounts chroots left mounted with no daemon running.
func unmountOrphans() error {
	if err := host.RequireRoot(); err != nil {
		return err
	}
	var errs []error
	for _, n := range meta.List() {
		c := chroot.New(n)
		if c.IsMounted() || chroot.HasMountsUnder(c.Root) {
			fmt.Printf("No daemon running; unmounting leftover chroot %s\n", n)
			if err := c.Unmount(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

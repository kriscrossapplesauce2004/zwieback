package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/kriscrossapplesauce2004/zwieback/internal/chroot"
	"github.com/kriscrossapplesauce2004/zwieback/internal/ctl"
	"github.com/kriscrossapplesauce2004/zwieback/internal/host"
	"github.com/kriscrossapplesauce2004/zwieback/internal/meta"
	"github.com/kriscrossapplesauce2004/zwieback/internal/paths"
)

// pickChroot resolves -n, defaulting to the only installed chroot.
func pickChroot(name string) (*chroot.Chroot, *meta.Meta, error) {
	if name == "" {
		name = meta.Default()
		if name == "" {
			return nil, nil, errors.New("more than one (or no) chroot installed; pick one with -n")
		}
	}
	m, err := meta.Load(name)
	if err != nil {
		return nil, nil, fmt.Errorf("no chroot %q (see: zwieback list)", name)
	}
	c := chroot.New(name)
	if !c.Exists() {
		return nil, nil, fmt.Errorf("chroot %q is missing from disk", name)
	}
	return c, m, nil
}

func cmdEnter(args []string) error {
	fs := flag.NewFlagSet("enter", flag.ExitOnError)
	name := fs.String("n", "", "chroot name")
	user := fs.String("u", "", "user to run as (default: the chroot's user; 'root' for root)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: zwieback enter [-n name] [-u user] [-- command args...]")
	}
	fs.Parse(args)
	if err := host.RequireRoot(); err != nil {
		return err
	}
	c, m, err := pickChroot(*name)
	if err != nil {
		return err
	}
	if *user == "" {
		*user = m.User
	}
	if err := c.Mount(); err != nil {
		return err
	}
	u, err := c.LookupUser(*user)
	if err != nil {
		return err
	}
	env := c.UserEnv(u)
	if u.UID != 0 {
		if _, err := c.EnsureRuntimeDir(u); err != nil {
			return err
		}
	}
	argv := fs.Args()
	if len(argv) == 0 {
		argv = []string{u.Shell, "-l"}
	}
	var cred *chroot.User
	if u.UID != 0 {
		cred = u
	}
	cmd, err := c.Command(cred, argv, env)
	if err != nil {
		return err
	}
	if u.UID == 0 {
		cmd.Dir = "/root"
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// Catch (don't Ignore) terminal signals so they don't kill us. Ignored
	// signals survive exec, so Ctrl+C would stop working in the shell too;
	// caught ones are reset to default in the child.
	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, os.Interrupt, syscall.SIGQUIT, syscall.SIGTSTP)
	runErr := cmd.Run()
	signal.Stop(sigs)

	// Leave mounts up if the daemon (or another shell) still uses them.
	if !ctl.DaemonRunning() && len(c.Processes()) == 0 {
		_ = c.Unmount()
	}
	var ee *exec.ExitError
	if errors.As(runErr, &ee) {
		os.Exit(ee.ExitCode())
	}
	return runErr
}

func cmdList(args []string) error {
	for _, n := range meta.List() {
		m, err := meta.Load(n)
		if err != nil {
			continue
		}
		state := "stopped"
		if chroot.New(n).IsMounted() {
			state = "mounted"
		}
		fmt.Printf("%-16s %-6s %-8s user=%-12s %s\n", m.Name, m.Distro, m.Arch, m.User, state)
	}
	return nil
}

func cmdDelete(args []string) error {
	fs := flag.NewFlagSet("delete", flag.ExitOnError)
	name := fs.String("n", "", "chroot name")
	yes := fs.Bool("y", false, "don't ask")
	fs.Parse(args)
	if err := host.RequireRoot(); err != nil {
		return err
	}
	if *name == "" {
		return errors.New("delete needs an explicit -n name")
	}
	c := chroot.New(*name)
	if !c.Exists() {
		return fmt.Errorf("no chroot %q", *name)
	}
	if ctl.DaemonRunning() {
		return errors.New("the zwieback daemon is running; stop it first: sudo zwieback stop --all")
	}
	if !*yes {
		fmt.Printf("Delete chroot %q and EVERYTHING in it (%s)? Type the name to confirm: ", *name, c.Src)
		var a string
		fmt.Scanln(&a)
		if a != *name {
			return errors.New("not confirmed")
		}
	}
	if err := c.Unmount(); err != nil {
		return err
	}
	if chroot.IsMountpoint(c.Root) || chroot.HasMountsUnder(c.Src) || chroot.HasMountsUnder(c.Root) {
		return errors.New("something is still mounted inside the chroot; refusing to delete")
	}
	if err := os.RemoveAll(c.Src); err != nil {
		return err
	}
	os.Remove(c.Root)
	return os.Remove(paths.Meta(*name))
}

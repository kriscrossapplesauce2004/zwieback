package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/kriscrossapplesauce2004/zwieback/internal/chroot"
	"github.com/kriscrossapplesauce2004/zwieback/internal/distro"
	"github.com/kriscrossapplesauce2004/zwieback/internal/host"
	"github.com/kriscrossapplesauce2004/zwieback/internal/meta"
	"github.com/kriscrossapplesauce2004/zwieback/internal/paths"
	"github.com/kriscrossapplesauce2004/zwieback/internal/rootfs"
	"golang.org/x/term"
)

var userRe = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

func cmdCreate(args []string) error {
	fs := flag.NewFlagSet("create", flag.ExitOnError)
	name := fs.String("n", "arch", "chroot name")
	dist := fs.String("d", "arch", "distro ("+strings.Join(distro.Names(), ", ")+")")
	arch := fs.String("a", host.Arch(), "architecture")
	user := fs.String("u", "", "username to create (prompted if empty)")
	pwStdin := fs.Bool("password-stdin", false, "read the user's password from stdin")
	noDesktop := fs.Bool("no-desktop", false, "skip installing the Denial desktop")
	noRice := fs.Bool("no-rice", false, "keep stock Denial instead of the Material You rice")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: zwieback create [-n name] [-u user] [-d distro] [-a arch] [--no-desktop] [--no-rice] [--password-stdin]")
		fs.PrintDefaults()
	}
	fs.Parse(args)
	if err := host.RequireRoot(); err != nil {
		return err
	}
	if !chroot.ValidName(*name) {
		return fmt.Errorf("bad chroot name %q", *name)
	}
	d, err := distro.Get(*dist)
	if err != nil {
		return err
	}
	if !distro.Supports(d, *arch) {
		return fmt.Errorf("%s does not support %s (supports %v)", d.Name(), *arch, d.Arches())
	}
	c := chroot.New(*name)
	if c.Exists() {
		return fmt.Errorf("chroot %q already exists; delete it first with: sudo zwieback delete -n %s", *name, *name)
	}
	if !host.IsChromeOS() {
		fmt.Fprintln(os.Stderr, "warning: this doesn't look like ChromeOS; continuing anyway")
	}

	// Ask everything up front so the user can walk away during the install.
	in := bufio.NewReader(os.Stdin)
	if *user == "" {
		fmt.Print("Username for the new Linux user: ")
		l, _ := in.ReadString('\n')
		*user = strings.TrimSpace(l)
	}
	if !userRe.MatchString(*user) || *user == "root" {
		return fmt.Errorf("bad username %q (lowercase letters, digits, _ and -)", *user)
	}
	var password string
	if *pwStdin {
		l, _ := in.ReadString('\n')
		password = strings.TrimRight(l, "\r\n")
	} else {
		password, err = promptPassword(*user)
		if err != nil {
			return err
		}
	}
	if password == "" || strings.ContainsAny(password, ":\n") {
		return errors.New("password must be non-empty and contain no ':' or newline")
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	fmt.Printf("==> Fetching %s rootfs for %s\n", d.Name(), *arch)
	tb, err := d.Fetch(ctx, *arch, paths.CacheDir(), os.Stdout)
	if err != nil {
		return err
	}

	ok := false
	defer func() {
		if !ok {
			fmt.Fprintln(os.Stderr, "==> Install failed; cleaning up")
			_ = c.Unmount()
			if os.Getenv("ZWIEBACK_KEEP_FAILED") == "" {
				os.RemoveAll(c.Src)
			} else {
				fmt.Fprintf(os.Stderr, "    kept %s for debugging\n", c.Src)
			}
		}
	}()
	if err := os.MkdirAll(c.Src, 0o755); err != nil {
		return err
	}
	if err := c.MountBase(); err != nil {
		return err
	}
	fmt.Println("==> Extracting")
	r, err := rootfs.Open(tb.Path)
	if err != nil {
		return err
	}
	err = rootfs.Extract(r, c.Root, tb.Strip, os.Stdout)
	r.Close()
	if err != nil {
		return err
	}
	if err := c.Mount(); err != nil {
		return err
	}
	var rice *distro.Rice
	if !*noDesktop && !*noRice {
		r := distro.DefaultRice
		rice = &r
	}
	if err := d.Configure(ctx, c, distro.Options{
		Arch: *arch, User: *user, Password: password, Desktop: !*noDesktop, Rice: rice, Log: os.Stdout,
	}); err != nil {
		return err
	}
	m := &meta.Meta{Name: *name, Distro: d.Name(), Arch: *arch, User: *user, Desktop: !*noDesktop, Created: time.Now().UTC()}
	if rice != nil {
		m.Rice, m.PluginsPending = rice.Name, true
	}
	if err := m.Save(); err != nil {
		return err
	}
	ok = true
	if err := c.Unmount(); err != nil {
		fmt.Fprintln(os.Stderr, "warning:", err)
	}
	fmt.Printf("\nDone. Chroot %q is ready.\n", *name)
	fmt.Printf("  Shell:    sudo zwieback enter -n %s\n", *name)
	if !*noDesktop {
		fmt.Printf("  Desktop:  sudo zwieback start -n %s\n", *name)
		if rice != nil {
			fmt.Println("            (the first login builds the rice; give it a few minutes)")
		}
		fmt.Println("  Switch:   Ctrl+Alt+Shift+Back = ChromeOS, Ctrl+Alt+Shift+Forward = Linux (Ctrl+Alt+F1/F2 from inside Linux)")
	}
	return nil
}

func promptPassword(user string) (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", errors.New("no terminal for the password prompt; use --password-stdin")
	}
	for {
		fmt.Printf("Password for %s (needed for sudo and the lock screen): ", user)
		a, err := term.ReadPassword(fd)
		fmt.Println()
		if err != nil {
			return "", err
		}
		fmt.Print("Again: ")
		b, err := term.ReadPassword(fd)
		fmt.Println()
		if err != nil {
			return "", err
		}
		if string(a) == string(b) && len(a) > 0 {
			return string(a), nil
		}
		fmt.Println("Didn't match (or empty). Try again.")
	}
}

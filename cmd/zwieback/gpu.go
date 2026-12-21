package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/kriscrossapplesauce2004/zwieback/internal/ctl"
	"github.com/kriscrossapplesauce2004/zwieback/internal/distro"
	"github.com/kriscrossapplesauce2004/zwieback/internal/gpu"
	"github.com/kriscrossapplesauce2004/zwieback/internal/host"
	"github.com/kriscrossapplesauce2004/zwieback/internal/paths"
)

func cmdGPU(args []string) error {
	fs := flag.NewFlagSet("gpu", flag.ExitOnError)
	name := fs.String("n", "", "chroot name")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, `usage: zwieback gpu [-n name] [auto|mali]

  auto   Mesa on GPUs it supports, software rendering otherwise (default)
  mali   ChromeOS's own Mali driver for the compositor (experimental, ARM
         Chromebooks whose GPU is driven by mali_kbase: MediaTek and some
         Rockchip boards). Apps still render in software.

With no mode, shows the current one and what was detected.
`)
	}
	// Flags may come after the mode too: zwieback gpu mali -n arch.
	var pos []string
	for fs.Parse(args); fs.NArg() > 0; fs.Parse(args) {
		pos, args = append(pos, fs.Arg(0)), fs.Args()[1:]
	}
	if len(pos) > 1 {
		fs.Usage()
		os.Exit(2)
	}
	if err := host.RequireRoot(); err != nil {
		return err
	}
	c, m, err := pickChroot(*name)
	if err != nil {
		return err
	}
	info := gpu.Detect()
	if len(pos) == 0 {
		mode := m.GPU
		if mode == "" {
			mode = "auto"
		}
		fmt.Printf("%s: gpu mode %s\n", m.Name, mode)
		fmt.Printf("detected: %s\n", info)
		if lib, err := gpu.HostMali(); err == nil {
			fmt.Printf("ChromeOS Mali driver: %s (zwieback gpu mali to use it)\n", lib)
		} else {
			fmt.Printf("ChromeOS Mali driver: not usable (%v)\n", err)
		}
		return nil
	}
	mode := pos[0]
	switch mode {
	case "auto":
		m.GPU = ""
	case "mali":
		if !m.Desktop {
			return errors.New("this chroot has no desktop")
		}
		if m.Distro != "arch" {
			return fmt.Errorf("the Mali mode needs an Arch chroot, not %s", m.Distro)
		}
		if _, err := gpu.HostMali(); err != nil {
			return err
		}
		if err := c.Mount(); err != nil {
			return err
		}
		defer func() {
			if !ctl.DaemonRunning() && len(c.Processes()) == 0 {
				_ = c.Unmount()
			}
		}()
		if _, err := os.Stat(c.Path("/usr/lib/libc++.so.1")); err != nil {
			fmt.Println("==> Installing libc++ (ChromeOS's libmali is C++)")
			if err := distro.ArchInstall(c, os.Stdout, "libc++"); err != nil {
				return err
			}
		}
		lib, err := gpu.PrepareMali(c.Root)
		if err != nil {
			return err
		}
		fmt.Printf("==> Using %s from ChromeOS\n", lib)
		m.GPU = "mali"
	default:
		fs.Usage()
		os.Exit(2)
	}
	if err := m.Save(); err != nil {
		return err
	}
	if m.Desktop && info.Card != "" {
		if err := gpu.WriteDenialConf(c.Root, info, m.GPU == "mali"); err != nil {
			return err
		}
	}
	fmt.Printf("%s: gpu mode %s. It applies the next time Denial starts (stop the session, start it again).\n", m.Name, mode)
	if mode == "mali" {
		fmt.Printf("If Denial won't come up, `sudo zwieback gpu auto -n %s` puts software rendering back.\n", m.Name)
		fmt.Printf("Session logs: %s\n", filepath.Join(paths.LogDir(), m.Name+"-slot*.log"))
	}
	return nil
}

// zwieback: twice-baked crouton. Arch Linux chroots on ChromeOS developer
// mode, with a real Wayland desktop on its own "VT".
package main

import (
	"fmt"
	"github.com/kriscrossapplesauce2004/zwieback/internal/ctl"
	"os"
)

var version = "dev"

const usage = `zwieback - twice-baked crouton for ChromeOS developer mode

Chroots:
  create   [-n name] [-u user] [--no-desktop]   install Arch Linux (ARM) + Denial
  enter    [-n name] [-u user] [-- cmd...]      shell (or command) in a chroot
  list                                          list chroots
  delete   -n name                              delete a chroot
  gpu      [-n name] [auto|mali]                show or set GPU mode (mali: ChromeOS's
                                                Mali driver, experimental)

Desktop sessions ("VTs"; slot 1 is ChromeOS):
  start    [-n name] [-s slot] [-- cmd...]      start a Wayland session (default: Denial)
  switch   slot                                 switch to a slot (1 = ChromeOS)
  stop     [-s slot | --all]                    stop a session, or everything
  status                                        show sessions

Hotkeys: Ctrl+Alt+Shift+<top-row key N> jumps to slot N from anywhere
(Back = 1, the next key = 2, ...); inside Linux, Ctrl+Alt+<top-row key N>
does the same.

Run as root (sudo) from the ChromeOS shell. switch/status/stop/start also
work from inside the chroot.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmds := map[string]func([]string) error{
		"create": cmdCreate,
		"enter":  cmdEnter,
		"list":   cmdList,
		"delete": cmdDelete,
		"start":  cmdStart,
		"switch": cmdSwitch,
		"stop":   cmdStop,
		"status": cmdStatus,
		"gpu":    cmdGPU,
		"daemon": cmdDaemon,
		"version": func([]string) error {
			fmt.Println("zwieback", version)
			return nil
		},
	}
	ctl.Version = version
	fn, ok := cmds[os.Args[1]]
	if !ok {
		if os.Args[1] == "-h" || os.Args[1] == "--help" || os.Args[1] == "help" {
			fmt.Print(usage)
			return
		}
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err := fn(os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "zwieback:", err)
		os.Exit(1)
	}
}

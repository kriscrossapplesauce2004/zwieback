# zwieback

*Twice-baked crouton.* Arch Linux on a ChromeOS developer-mode Chromebook, running a real Wayland desktop ([Denial](https://github.com/denialwm/denial)) full screen on its own "virtual terminal", with hotkeys to flip between it and ChromeOS.

zwieback is a spiritual successor to [crouton](https://github.com/dnschneid/crouton), which hasn't seen meaningful updates in years. It is not affiliated with crouton or its authors.

> **Status: early.** The install pipeline and the seat/session machinery are tested end to end on x86_64 and on aarch64 (under qemu): full Arch/ALARM + Denial installs, the Material You rice selection on both arches, plus the real libseat talking to zwieback's fake logind through session start, VT switch-away, switch-back and teardown. The ChromeOS display handoff (taking the screen from Chrome) **has not been run on real hardware yet**. Expect rough edges and please file issues with your board name (`cat /etc/lsb-release`) and `/usr/local/zwieback/logs/`.

## What's different from crouton

| | crouton | zwieback |
|---|---|---|
| Implementation | a pile of shell scripts | one static Go binary, no dependencies |
| Root filesystem | debootstrap | official signed/verified tarballs (Arch, Arch Linux ARM) |
| Graphics | X11 via an `LD_PRELOAD` VT hack, or xiwi (dead) | native Wayland compositor on KMS |
| Seat management | fake VT ioctls | a small fake **systemd-logind** on the chroot's own D-Bus, so any libseat/logind compositor just works |
| Sessions | one X server | up to 9 Linux sessions in "slots", each its own fake VT |
| Distros | Debian/Ubuntu | Arch now; distro support is a plugin interface |

## Requirements

- A Chromebook in **developer mode**.
- x86_64 (Intel/AMD) or aarch64 (MediaTek, Qualcomm) CPU.
- Around 6 GB free on the stateful partition for Arch + Denial.

## Install

In crosh (Ctrl+Alt+T), type `shell`, then:

```sh
curl -fsSL https://raw.githubusercontent.com/kriscrossapplesauce2004/zwieback/main/install.sh | sudo sh
```

That picks the right binary for your CPU (x86_64 or 64-bit ARM), checks it against `SHA256SUMS` and installs it to `/usr/local/bin/zwieback`. Run it again to update. The binaries live on the repo's [`bin`](https://github.com/kriscrossapplesauce2004/zwieback/tree/bin) branch.

Then create your Linux environment. This downloads around 1 GB and asks for a username and password. You need the password for `sudo` and Denial's lock screen.

```sh
sudo zwieback create
```

### The rice

By default you get Denial wearing [denial-material-you](https://github.com/kriscrossapplesauce2004/denial-material-you), a Material You theme that ships as a Denial plugin. `create` adds it to your plugin selection (and drops Denial's stock app launcher, since the rice brings its own). Denial can only build plugins from inside a running session, so the first time you `zwieback start`, the daemon waits for Denial to come up and then runs `denial-plugins apply` for you. That compiles the plugin, which takes a few minutes, and then the desktop switches over on its own. Progress goes to `/usr/local/zwieback/logs/NAME-plugins.log`. If it fails, it tries again at your next login, or you can run `denial-plugins apply` yourself in a Denial terminal.

Want stock Denial instead? `sudo zwieback create --no-rice`. On an existing chroot: `denial-plugins defaults && denial-plugins apply`.

## Use

```sh
sudo zwieback start            # start Denial in slot 2 and switch to it
sudo zwieback enter            # a shell in the chroot (no GUI needed)
zwieback status                # what's running where
```

### Switching: fake VTs

Slot 1 is ChromeOS. Slots 2–10 are Linux sessions.

| From | Do | Goes to |
|---|---|---|
| anywhere | **Ctrl+Alt+Shift+**top-row key N | slot N |
| Linux | **Ctrl+Alt+**top-row key N (no Shift needed, like Ctrl+Alt+F<N> on a PC) | slot N |
| anywhere | `zwieback switch N` (works from a terminal inside Linux too) | slot N |

"Top-row key N" means the Nth key by position: the leftmost (Back) is slot 1, the next one slot 2, and so on. On newer keyboards with no Forward key (steelix and most Chromebooks since 2020) that's Back = 1, Refresh = 2, Fullscreen = 3; zwieback reads each keyboard's real top-row order from the kernel (`function_row_physmap`, the same file Chrome reads). Press the whole combo, then let go: the switch happens on release.

In ChromeOS, Ctrl+Alt without Shift stays Chrome's (Ctrl+Alt+Refresh opens the VT2 developer console), and Ctrl+Alt+Shift+Refresh also makes ChromeOS do its own little window-spin animation as you leave. That's Chrome's shortcut, not a bug, and zwieback can't hide the key from Chrome without breaking ChromeOS's keyboard.

To start another Wayland session in its own slot, run it as a command:

```sh
sudo zwieback enter -u root -- pacman -S sway
sudo zwieback start -s 3 -- sway
```

### Stopping

```sh
zwieback stop -s 2             # end the session in slot 2
sudo zwieback stop --all       # end everything, stop the daemon, unmount
```

`stop --all` kills every process in the chroot, including `enter` shells. If the daemon ever died without cleaning up, `sudo zwieback stop --all` also unmounts leftover chroots.

### All commands

```
create   [-n name] [-u user] [--no-desktop] [--no-rice]
                                              install Arch Linux (ARM) + Denial
enter    [-n name] [-u user] [-- cmd...]      shell (or command) in a chroot
list                                          list chroots
delete   -n name                              delete a chroot
gpu      [-n name] [auto|mali]                show or set the GPU mode (see below)
start    [-n name] [-s slot] [-- cmd...]      start a Wayland session (default: Denial)
switch   slot                                 switch to a slot (1 = ChromeOS)
stop     [-s slot | --all]                    stop a session, or everything
status                                        show sessions
```

`-n` can be left out when you only have one chroot.

## How it works

```
 ChromeOS                                 chroot (/usr/local/zwieback/chroots/NAME)
 ───────                                  ─────────────────────────────────────────
 Chrome ◄─ DisplayService D-Bus ─┐        dbus-daemon --system  (private /run)
 powerd ◄─ HandleUserActivity ───┤          ▲
 /dev/input/* (hotkeys) ─────────┤          │ org.freedesktop.login1
                                 │          │
                           zwieback daemon ─┘◄──── libseat ◄── Denial / sway / …
                           (fake logind + fake VTs)
```

- **Mounts.** The rootfs is bind-mounted with `dev,exec,suid`, whitelisted with the ChromiumOS LSM (symlinks and fifos are otherwise blocked on the stateful partition), and gets `/dev`, `/proc`, `/sys` (with SELinux masked) and ChromeOS's udev database. `/run` and `/tmp` are private, so the chroot runs its own system bus without touching ChromeOS's.
- **Fake logind.** libseat's logind backend needs only a handful of calls (`TakeControl`, `TakeDevice`, `PauseDevice`/`PauseDeviceComplete`, the `Active` property, `Seat.SwitchTo`) plus the `/run/systemd/sessions/*` files that libsystemd reads directly. The zwieback daemon provides exactly those. It keeps its own reference to every DRM and input fd it hands out, so it can drop DRM master and revoke input when switching away.
- **Switching** to Linux asks Chrome to release the display (`org.chromium.DisplayService.ReleaseOwnership`, the call crouton's freon shim used), gives the session DRM master, and exclusively grabs keyboards, mice and touchpads so ChromeOS stops reacting to your typing. The lid switch and power button are never grabbed, so closing the lid still suspends. Switching back revokes everything and asks Chrome to take the display again.
- **Power.** While Linux is on screen, Chrome sees no input, so the daemon pings powerd every 30 seconds to keep the screen from dimming and suspending.
- **GPU.** ARM Chromebooks often have separate display and GPU DRM devices. The daemon detects them and writes `/etc/denial/session.conf`. If there's no GPU Mesa can drive, it falls back to software rendering (see below). Delete the first line of that file to take it over yourself.

## Known issues / caveats

- **Untested on real hardware.** Most likely to break: Chrome's `DisplayService` behaviour on current ChromeOS, and suspend/resume while Linux is on screen. If the screen gets stuck, `zwieback switch 1` from SSH or a Linux terminal, or `sudo zwieback stop --all`.
- **Hotkeys are zwieback's, not the compositor's.** zwieback samples which keys are held, so the compositor's keyboard grab doesn't hide them. Chromebook top rows send Back/Refresh/... media keys rather than F-keys, which compositors don't treat as VT switches, so Denial's own Ctrl+Alt+F<N> only helps with an external keyboard. `zwieback switch 1` from a terminal always works.
- **Some ARM Chromebooks ship a GPU driver Mesa can't use** (ARM's proprietary Mali `kbase` driver instead of panfrost/panthor; MediaTek boards like corsola/steelix are all like this). By default Denial falls back to CPU rendering there: it works, but it's slow, so turn the glass/blur effects down. `sudo zwieback gpu` shows what was detected. For those boards there's an experimental way out, below.

### Experimental: ChromeOS's Mali driver (`zwieback gpu mali`)

ChromeOS already has working userspace for that GPU: `/usr/lib64/libmali.so.*`, the driver Chrome renders with. Its EGL is Chrome's surfaceless flavour (no GBM, no Wayland), but after opening its display Denial only needs contexts and dma-buf images, which it does have. So:

```sh
sudo zwieback gpu mali -n arch   # then stop the session and start it again
sudo zwieback gpu auto -n arch   # back to Mesa/software if Denial won't come up
```

What that does: installs `libc++` in the chroot (libmali is C++), copies the host's libmali to `/usr/local/lib/zwieback-mali/` with its symbol-version table dropped (ChromeOS builds it with `DT_RELR` but without the `GLIBC_ABI_DT_RELR` marker Arch's glibc demands, so it refuses to load it otherwise), and puts a 5-function EGL shim in front of it (`internal/gpu/malishim/egl.c`) that hands Denial's GBM display request libmali's default display. Mesa's GBM still allocates the scanout buffers (dumb buffers on the display device), and libmali imports them. The daemon re-copies the blob each start, so ChromeOS updates are picked up. The blob is never shipped with zwieback; its license doesn't allow it, and every Mali Chromebook already has its own.

Limits: only the compositor and shell get the GPU. Apps still render in software, because this libmali can't do Wayland surfaces (the shim scrubs its library path so apps and Xwayland don't even try). The shim and patcher are tested against the real corsola blob under emulation (it loads, the GBM display maps, every EGL/GLES entry point resolves), but nobody has watched Denial render through it on hardware yet, since that needs `/dev/mali0`.
- **No systemd.** Services that only start through systemd don't run. Arch's polkit now relies on systemd socket activation for its auth helper, so graphical password prompts may not work. `sudo` in a terminal does.
- **The rice build hasn't been watched on real hardware.** This VM has no GPU, so Denial can't start here and `denial-plugins apply` was never run against a live session. The selection step and the daemon's first-login trigger are tested; the compile itself is up to Denial's plugin manager.
- **No audio, clipboard sharing or Downloads folder yet.** v1 is deliberately basic.
- Networks with TLS inspection (schools, offices): set `ZWIEBACK_EXTRA_CA=/path/to/ca.crt` for `create`. Proxy variables (`https_proxy`, …) are passed through.

## Files

| Path | What |
|---|---|
| `/usr/local/zwieback/chroots/NAME` | the chroot's root filesystem |
| `/usr/local/zwieback/logs/` | daemon, per-slot session and plugin build logs |
| `/usr/local/zwieback/cache/` | downloaded rootfs tarballs (safe to delete) |
| `/run/zwieback/` | runtime state and control socket |

## Building

```sh
make test   # go vet + unit tests
make all    # dist/zwieback-x86_64, dist/zwieback-aarch64 (static, CGO off)
make publish VERSION=v0.1.1   # build and force-push dist/ to the bin branch
```

`internal/gpu/malishim/libEGL.so.1` is committed and embedded; rebuild it from `egl.c` with `scripts/build-malishim.sh SYSROOT` (clang, lld and an aarch64 glibc sysroot, such as an Arch Linux ARM chroot).

Distro plugins live in `internal/distro`: implement `Distro` (fetch and verify a rootfs, configure it, name a default session) and `Register` it.

## Credits

crouton (David Schneider and contributors) for years of hard-won ChromeOS knowledge: the LSM whitelist, the SELinux mask, the DisplayService handoff and the powerd keepalive all come from there. Denial is by Doctor Logix.

package distro

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/kriscrossapplesauce2004/zwieback/internal/chroot"
	"github.com/kriscrossapplesauce2004/zwieback/internal/host"
	"github.com/kriscrossapplesauce2004/zwieback/internal/rootfs"
)

// Arch Linux ARM's build key. ALARM serves its images over plain HTTP (its
// HTTPS certificate does not match), so this pinned key is the only thing
// standing between you and a tampered rootfs.
//
//go:embed keys/archlinuxarm.asc
var alarmKey []byte

const (
	alarmFingerprint  = "68B3537F39A313B3E574D06777193F152BDBE6A6"
	alarmURL          = "http://os.archlinuxarm.org/os/ArchLinuxARM-aarch64-latest.tar.gz"
	archBootstrapURL  = "https://geo.mirror.pkgbuild.com/iso/latest/archlinux-bootstrap-x86_64.tar.zst"
	archSumsURL       = "https://archlinux.org/iso/latest/sha256sums.txt"
	archMirror        = "https://geo.mirror.pkgbuild.com/$repo/os/$arch"
	denialKeyURL      = "https://packages.denialwm.org/denial-repo-key.asc"
	denialFingerprint = "AE4108FA5E91E26BE0EE331E0F5B3AD16E023091"
	denialServer      = "https://packages.denialwm.org/arch/$arch"
)

type archLinux struct{}

func init() { Register(archLinux{}) }

func (archLinux) Name() string             { return "arch" }
func (archLinux) Arches() []string         { return []string{"x86_64", "aarch64"} }
func (archLinux) DefaultSession() []string { return []string{"denial-session"} }

func (archLinux) Fetch(ctx context.Context, arch, cacheDir string, log io.Writer) (*Tarball, error) {
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return nil, err
	}
	switch arch {
	case "x86_64":
		dest := filepath.Join(cacheDir, filepath.Base(archBootstrapURL))
		sums, err := rootfs.Get(ctx, archSumsURL)
		if err != nil {
			return nil, err
		}
		want, err := rootfs.ChecksumFor(sums, filepath.Base(archBootstrapURL))
		if err != nil {
			return nil, err
		}
		if rootfs.VerifySHA256(dest, want) != nil {
			fmt.Fprintf(log, "Downloading %s\n", archBootstrapURL)
			if err := rootfs.Download(ctx, archBootstrapURL, dest, log); err != nil {
				return nil, err
			}
			if err := rootfs.VerifySHA256(dest, want); err != nil {
				os.Remove(dest)
				return nil, err
			}
		}
		fmt.Fprintln(log, "Verified sha256 against archlinux.org.")
		return &Tarball{Path: dest, Strip: "root.x86_64"}, nil
	case "aarch64":
		dest := filepath.Join(cacheDir, filepath.Base(alarmURL))
		sig, err := rootfs.Get(ctx, alarmURL+".sig")
		if err != nil {
			return nil, err
		}
		if rootfs.VerifySignature(dest, sig, alarmKey, alarmFingerprint) != nil {
			fmt.Fprintf(log, "Downloading %s\n", alarmURL)
			if err := rootfs.Download(ctx, alarmURL, dest, log); err != nil {
				return nil, err
			}
			if err := rootfs.VerifySignature(dest, sig, alarmKey, alarmFingerprint); err != nil {
				os.Remove(dest)
				return nil, err
			}
		}
		fmt.Fprintf(log, "Verified PGP signature from Arch Linux ARM Build System (%s).\n", alarmFingerprint)
		return &Tarball{Path: dest}, nil
	}
	return nil, fmt.Errorf("arch: unsupported architecture %s", arch)
}

// pacman runs pacman. pacman 7 downloads as an unprivileged sandbox user;
// if the kernel or an emulator refuses that switch, retry without the
// sandbox (package signatures are still checked either way).
func pacman(c *chroot.Chroot, log io.Writer, args ...string) error {
	out, err := c.RunCapture(append([]string{"pacman"}, args...)...)
	if err != nil && strings.Contains(out, "switching to sandbox user") {
		fmt.Fprintln(log, "==> pacman's download sandbox doesn't work on this kernel; retrying with --disable-sandbox")
		return c.Run(append([]string{"pacman", "--disable-sandbox"}, args...)...)
	}
	return err
}

func editFile(path string, fn func(string) string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return os.WriteFile(path, []byte(fn(string(b))), 0o644)
}

var checkSpace = regexp.MustCompile(`(?m)^CheckSpace`)

func (a archLinux) Configure(ctx context.Context, c *chroot.Chroot, o Options) error {
	log := o.Log
	step := func(s string) { fmt.Fprintf(log, "==> %s\n", s) }

	// pacman's CheckSpace can't see the real filesystem from a chroot.
	if err := editFile(c.Path("/etc/pacman.conf"), func(s string) string {
		return checkSpace.ReplaceAllString(s, "#CheckSpace")
	}); err != nil {
		return err
	}
	if o.Arch == "x86_64" {
		// The bootstrap mirrorlist ships fully commented out.
		if err := editFile(c.Path("/etc/pacman.d/mirrorlist"), func(s string) string {
			return "# Added by zwieback\nServer = " + archMirror + "\n\n" + s
		}); err != nil {
			return err
		}
	}

	if ca := os.Getenv("ZWIEBACK_EXTRA_CA"); ca != "" {
		// Networks with TLS inspection (schools, offices) need their CA.
		step("Trusting extra CA " + ca)
		b, err := os.ReadFile(ca)
		if err != nil {
			return err
		}
		if err := os.WriteFile(c.Path("/etc/ca-certificates/trust-source/anchors/zwieback-extra-ca.crt"), b, 0o644); err != nil {
			return err
		}
		if err := c.Run("trust", "extract-compat"); err != nil {
			return err
		}
	}

	step("Initializing pacman keyring")
	if err := c.Run("pacman-key", "--init"); err != nil {
		return err
	}
	keyring := "archlinux"
	if o.Arch == "aarch64" {
		keyring = "archlinuxarm"
	}
	if err := c.Run("pacman-key", "--populate", keyring); err != nil {
		return err
	}

	if o.Arch == "aarch64" {
		step("Removing ALARM's board kernel and default accounts")
		// A chroot uses ChromeOS's kernel. The bundled one just wastes space
		// and runs mkinitcpio on every upgrade.
		_ = c.Run("pacman", "-Rdd", "--noconfirm", "linux-aarch64")
		// ALARM ships alarm/alarm and root/root. No thanks.
		_ = c.Run("userdel", "-r", "alarm")
	}

	step("Updating the system")
	if err := pacman(c, log, "-Syu", "--noconfirm", "--needed", "base", "sudo"); err != nil {
		return err
	}

	step("Setting locale, timezone and hostname")
	if err := editFile(c.Path("/etc/locale.gen"), func(s string) string {
		return strings.Replace(s, "#en_US.UTF-8 UTF-8", "en_US.UTF-8 UTF-8", 1)
	}); err != nil {
		return err
	}
	if err := c.Run("locale-gen"); err != nil {
		return err
	}
	if err := os.WriteFile(c.Path("/etc/locale.conf"), []byte("LANG=en_US.UTF-8\n"), 0o644); err != nil {
		return err
	}
	if tz := host.Timezone(); tz != "" {
		if _, err := os.Stat(c.Path("/usr/share/zoneinfo/" + tz)); err == nil {
			lt := filepath.Join(c.Root, "etc/localtime")
			os.Remove(lt)
			_ = os.Symlink("/usr/share/zoneinfo/"+tz, lt)
		}
	}
	if err := os.WriteFile(c.Path("/etc/hostname"), []byte("zwieback\n"), 0o644); err != nil {
		return err
	}
	if b, _ := os.ReadFile(c.Path("/etc/machine-id")); len(strings.TrimSpace(string(b))) == 0 {
		os.Remove(c.Path("/etc/machine-id"))
		if err := c.Run("systemd-machine-id-setup"); err != nil {
			_ = c.Run("dbus-uuidgen", "--ensure=/etc/machine-id")
		}
	}

	step("Creating user " + o.User)
	if _, err := c.LookupUser(o.User); err != nil {
		if err := c.Run("useradd", "-m", "-G", "wheel,video,input,audio", "-s", "/bin/bash", o.User); err != nil {
			return err
		}
	}
	if err := c.RunInput(o.User+":"+o.Password+"\n", "chpasswd"); err != nil {
		return err
	}
	_ = c.Run("passwd", "-l", "root")
	sudoers := c.Path("/etc/sudoers.d/10-zwieback")
	if err := os.WriteFile(sudoers, []byte("%wheel ALL=(ALL:ALL) ALL\n"), 0o440); err != nil {
		return err
	}

	if o.Desktop {
		if err := a.installDenial(ctx, c, o); err != nil {
			return err
		}
		if o.Rice != nil {
			if err := selectRice(c, o); err != nil {
				return err
			}
		}
	}

	// gpg-agent and dirmngr from pacman-key would pin the mounts.
	_ = c.RunInput("", "gpgconf", "--homedir", "/etc/pacman.d/gnupg", "--kill", "all")
	return nil
}

func (archLinux) installDenial(ctx context.Context, c *chroot.Chroot, o Options) error {
	fmt.Fprintln(o.Log, "==> Adding the Denial repository")
	key, err := rootfs.Get(ctx, denialKeyURL)
	if err != nil {
		return err
	}
	fpr, err := rootfs.KeyFingerprint(key)
	if err != nil {
		return err
	}
	if fpr != denialFingerprint {
		return fmt.Errorf("denial repo key fingerprint is %s, expected %s; refusing", fpr, denialFingerprint)
	}
	keyPath := "/tmp/denial-repo-key.asc"
	if err := os.WriteFile(c.Path(keyPath), key, 0o644); err != nil {
		return err
	}
	if err := c.Run("pacman-key", "--add", keyPath); err != nil {
		return err
	}
	if err := c.Run("pacman-key", "--lsign-key", denialFingerprint); err != nil {
		return err
	}
	if err := editFile(c.Path("/etc/pacman.conf"), func(s string) string {
		if strings.Contains(s, "\n[denial]") {
			return s
		}
		return strings.TrimRight(s, "\n") + "\n\n[denial]\nSigLevel = Required TrustedOnly\nServer = " + denialServer + "\n"
	}); err != nil {
		return err
	}
	if err := pacman(c, o.Log, "-Sy"); err != nil {
		return err
	}

	fmt.Fprintln(o.Log, "==> Installing Denial and GPU drivers")
	// Name our Vulkan drivers explicitly, or pacman --noconfirm picks the
	// first vulkan-driver provider (possibly something useless).
	var vulkan []string
	if o.Arch == "x86_64" {
		vulkan = []string{"vulkan-intel", "vulkan-radeon"}
	} else {
		vulkan = []string{"vulkan-panfrost", "vulkan-freedreno"}
	}
	vulkan = append(vulkan, "vulkan-swrast")
	// denial-plugin-manager rebuilds plugins after Denial updates; diffutils
	// has the cmp that denial-session calls.
	pkgs := []string{"denial", "denial-plugin-manager", "diffutils", "foot", "ttf-dejavu", "noto-fonts", "xdg-user-dirs"}
	for _, p := range vulkan {
		if _, err := c.Output("pacman", "-Si", p); err == nil {
			pkgs = append(pkgs, p)
		}
	}
	return pacman(c, o.Log, append([]string{"-S", "--noconfirm", "--needed"}, pkgs...)...)
}

// ArchInstall installs packages into an existing Arch chroot.
func ArchInstall(c *chroot.Chroot, log io.Writer, pkgs ...string) error {
	return pacman(c, log, append([]string{"-S", "--noconfirm", "--needed"}, pkgs...)...)
}

// selectRice puts the rice in the user's Denial plugin selection. Building
// it needs a running Denial, so the daemon runs `denial-plugins apply` once
// the first session is up.
func selectRice(c *chroot.Chroot, o Options) error {
	r := o.Rice
	fmt.Fprintf(o.Log, "==> Selecting the %s rice\n", r.Name)
	u, err := c.LookupUser(o.User)
	if err != nil {
		return err
	}
	argv := []string{"denial-plugins", "add", r.URL}
	if r.Path != "" {
		argv = append(argv, "--path", r.Path)
	}
	if err := c.RunAs(u, argv...); err != nil {
		return err
	}
	for _, p := range r.Replaces {
		if err := c.RunAs(u, "denial-plugins", "remove", p); err != nil {
			return err
		}
	}
	return nil
}

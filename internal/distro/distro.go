// Package distro is the plugin point for Linux distributions. v1 ships Arch
// Linux (x86_64) and Arch Linux ARM (aarch64); others slot in by
// implementing Distro and calling Register.
package distro

import (
	"context"
	"fmt"
	"io"
	"sort"

	"github.com/kriscrossapplesauce2004/zwieback/internal/chroot"
)

// Tarball is a verified root filesystem archive on disk.
type Tarball struct {
	Path  string
	Strip string // leading directory to strip while extracting
}

// Options configure a fresh chroot.
type Options struct {
	Arch     string
	User     string
	Password string
	// Desktop installs the Denial desktop. Off gives a CLI-only chroot.
	Desktop bool
	// Rice, if set, is a Denial plugin selected for the user's desktop.
	Rice *Rice
	Log  io.Writer
}

// Rice is a Denial plugin distributed through Git, plus the stock plugins it
// takes the place of (Denial refuses two providers of the same feature).
type Rice struct {
	Name     string
	URL      string
	Path     string // package path inside the repository
	Replaces []string
}

// DefaultRice is the desktop zwieback sets up unless told not to.
var DefaultRice = Rice{
	Name:     "denial_material_you",
	URL:      "https://github.com/kriscrossapplesauce2004/denial-material-you",
	Path:     "plugin/denial_material_you",
	Replaces: []string{"denial_launcher"},
}

// Distro knows how to fetch and configure one distribution.
type Distro interface {
	Name() string
	Arches() []string
	// Fetch downloads and verifies the root filesystem for arch.
	Fetch(ctx context.Context, arch, cacheDir string, log io.Writer) (*Tarball, error)
	// Configure turns an extracted, mounted rootfs into a usable system.
	Configure(ctx context.Context, c *chroot.Chroot, o Options) error
	// DefaultSession is the command `zwieback start` runs by default.
	DefaultSession() []string
}

var registry = map[string]Distro{}

// Register adds a distro. Call from an init function.
func Register(d Distro) { registry[d.Name()] = d }

// Get looks up a distro by name.
func Get(name string) (Distro, error) {
	d, ok := registry[name]
	if !ok {
		return nil, fmt.Errorf("unknown distro %q (have: %v)", name, Names())
	}
	return d, nil
}

// Names lists registered distros.
func Names() []string {
	var n []string
	for k := range registry {
		n = append(n, k)
	}
	sort.Strings(n)
	return n
}

// Supports reports whether d can install on arch.
func Supports(d Distro, arch string) bool {
	for _, a := range d.Arches() {
		if a == arch {
			return true
		}
	}
	return false
}

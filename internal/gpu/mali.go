package gpu

import (
	"bytes"
	"debug/elf"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// ChromeOS's own Mali driver, borrowed for the compositor.
//
// ARM Chromebooks with a Mali GPU run the vendor kernel driver (mali_kbase,
// /dev/mali0), which Mesa can't talk to. ChromeOS's userspace for it,
// libmali, sits in /usr/lib64 on every such device. Its EGL is the
// surfaceless kind Chrome uses: no GBM, no Wayland, just contexts and
// dma-buf EGLImages, which is all a smithay compositor like Denial needs
// after opening its display. So the mali mode copies the host's libmali into
// the chroot and puts malishim/libEGL.so.1 (see egl.c) in front of it.
// Apps still render in software; the compositor and shell use the GPU.
//
// The blob is never shipped with zwieback (its license doesn't allow it):
// each device uses its own copy.

// MaliDir is where the mali mode's libraries live inside the chroot.
const MaliDir = "/usr/local/lib/zwieback-mali"

//go:embed malishim/libEGL.so.1
var maliShim []byte

const (
	hostMaliGlob   = "/usr/lib64/libmali.so.0*"
	hostMaliConf   = "/etc/mali_platform.conf"
	hostMaliDevice = "/dev/mali0"
)

// HostMali finds the host's libmali, if this is a Mali Chromebook zwieback
// can borrow it from.
func HostMali() (string, error) {
	if runtime.GOARCH != "arm64" {
		return "", errors.New("the Mali driver mode is for ARM Chromebooks")
	}
	if _, err := os.Stat(hostMaliDevice); err != nil {
		return "", fmt.Errorf("no %s: this Chromebook's GPU isn't driven by mali_kbase", hostMaliDevice)
	}
	ms, _ := filepath.Glob(hostMaliGlob)
	sort.Strings(ms)
	for i := len(ms) - 1; i >= 0; i-- {
		p, err := filepath.EvalSymlinks(ms[i])
		if err != nil {
			continue
		}
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
			return p, nil
		}
	}
	return "", errors.New("ChromeOS's libmali isn't in /usr/lib64")
}

// Dynamic tags glibc uses for symbol versioning.
const (
	dtRELR       = 0x24
	dtVERSYM     = 0x6ffffff0
	dtVERNEED    = 0x6ffffffe
	dtVERNEEDNUM = 0x6fffffff
)

// StripVersionNeeds makes a ChromeOS library loadable by a stock glibc.
//
// ChromeOS links with packed relative relocations (DT_RELR) but without the
// GLIBC_ABI_DT_RELR version need that glibc 2.36+ insists on, so Arch's
// ld.so refuses libmali with "DT_RELR without GLIBC_ABI_DT_RELR dependency".
// glibc only makes that check while processing DT_VERNEED, and there is no
// room in the file to add the missing entry. So drop the library's version
// needs (DT_VERNEED, DT_VERNEEDNUM and DT_VERSYM, which indexes into them):
// its references then bind to the default version of each symbol, which for
// a library built against a recent glibc is the version it was linked
// against. The library's own exports are untouched.
//
// It returns the input unchanged (and false) if there's nothing to fix.
func StripVersionNeeds(b []byte) ([]byte, bool, error) {
	f, err := elf.NewFile(bytes.NewReader(b))
	if err != nil {
		return nil, false, err
	}
	if f.Class != elf.ELFCLASS64 {
		return nil, false, errors.New("not a 64-bit ELF file")
	}
	var dyn *elf.Prog
	for _, p := range f.Progs {
		if p.Type == elf.PT_DYNAMIC {
			dyn = p
		}
	}
	if dyn == nil {
		return nil, false, errors.New("no dynamic section")
	}
	off, size := dyn.Off, dyn.Filesz
	if off+size > uint64(len(b)) || size%16 != 0 {
		return nil, false, errors.New("dynamic section outside the file")
	}
	bo := f.ByteOrder
	type ent struct{ tag, val uint64 }
	var ents []ent
	for o := off; o < off+size; o += 16 {
		e := ent{bo.Uint64(b[o:]), bo.Uint64(b[o+8:])}
		if e.tag == 0 {
			break
		}
		ents = append(ents, e)
	}
	hasRELR, hasNeed := false, false
	for _, e := range ents {
		switch e.tag {
		case dtRELR:
			hasRELR = true
		case dtVERNEED:
			hasNeed = true
		}
	}
	if !hasRELR || !hasNeed {
		return b, false, nil
	}
	out := append([]byte(nil), b...)
	o := off
	put := func(e ent) {
		bo.PutUint64(out[o:], e.tag)
		bo.PutUint64(out[o+8:], e.val)
		o += 16
	}
	for _, e := range ents {
		if e.tag != dtVERSYM && e.tag != dtVERNEED && e.tag != dtVERNEEDNUM {
			put(e)
		}
	}
	for o < off+size {
		put(ent{})
	}
	return out, true, nil
}

// PrepareMali stages the mali mode's libraries in the chroot rooted at root:
// a patched copy of the host's libmali, the EGL shim, and the platform
// config. It needs the chroot's libc++ (libmali is C++), which the caller
// installs. Safe to rerun; after a ChromeOS update it picks up the new blob.
func PrepareMali(root string) (string, error) {
	lib, err := HostMali()
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(root, "usr/lib/libc++.so.1")); err != nil {
		return "", errors.New("libc++ is missing from the chroot (pacman -S libc++)")
	}
	b, err := os.ReadFile(lib)
	if err != nil {
		return "", err
	}
	if f, err := elf.NewFile(bytes.NewReader(b)); err != nil || f.Machine != elf.EM_AARCH64 {
		return "", fmt.Errorf("%s is not a 64-bit ARM library", lib)
	}
	patched, _, err := StripVersionNeeds(b)
	if err != nil {
		return "", fmt.Errorf("%s: %w", lib, err)
	}
	dir := filepath.Join(root, MaliDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if err := writeAtomic(filepath.Join(dir, "libmali.so.0"), patched, 0o644); err != nil {
		return "", err
	}
	if err := writeAtomic(filepath.Join(dir, "libEGL.so.1"), maliShim, 0o644); err != nil {
		return "", err
	}
	// GL entry points live in libmali itself; anything that opens GLES by
	// name gets the same library.
	for _, l := range []string{"libGLESv2.so.2", "libGLESv1_CM.so.1"} {
		p := filepath.Join(dir, l)
		os.Remove(p)
		if err := os.Symlink("libmali.so.0", p); err != nil {
			return "", err
		}
	}
	conf, err := os.ReadFile(hostMaliConf)
	if err != nil {
		conf = nil // optional: board tuning, not needed to render
	}
	if err := writeAtomic(filepath.Join(dir, "mali_platform.conf"), conf, 0o644); err != nil {
		return "", err
	}
	return lib, nil
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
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
	return os.Rename(f.Name(), path)
}

// maliConf is the session.conf body for the mali mode.
func maliConf(i Info) string {
	var b strings.Builder
	b.WriteString("# GPU: ChromeOS's Mali driver (experimental; `zwieback gpu auto` turns it off).\n")
	b.WriteString("# The compositor renders with libmali; Mesa's GBM falls back to dumb\n")
	b.WriteString("# buffers on the display device, which libmali imports as dma-bufs.\n")
	fmt.Fprintf(&b, "DENIAL_DRM_DEVICE=%s\n", i.Card)
	fmt.Fprintf(&b, "DENIAL_RENDER_DEVICE=%s\n", i.Card)
	fmt.Fprintf(&b, "export LD_LIBRARY_PATH=%s\n", MaliDir)
	fmt.Fprintf(&b, "export MALI_PLATFORM_CONFIG=%s/mali_platform.conf\n", MaliDir)
	b.WriteString("export DENIAL_NO_VULKAN=1\n")
	return b.String()
}

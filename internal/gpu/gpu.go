// Package gpu figures out which DRM nodes drive the screen and which can
// render. On ARM Chromebooks those are usually different devices (e.g.
// mediatek-drm for the display, panfrost for the GPU), and some boards ship
// a GPU driver Mesa can't use at all, so Denial has to be told.
package gpu

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Info is what Detect found.
type Info struct {
	Card         string // /dev/dri/cardN used for KMS
	CardDriver   string
	Render       string // /dev/dri/renderDN Mesa should use, if any
	RenderDriver string
	Software     bool // no usable GPU: Mesa software rendering
}

func (i Info) String() string {
	if i.Card == "" {
		return "no display device found"
	}
	s := fmt.Sprintf("display %s (%s)", i.Card, i.CardDriver)
	if i.Software {
		return s + ", no Mesa-capable GPU: software rendering"
	}
	return s + fmt.Sprintf(", render %s (%s)", i.Render, i.RenderDriver)
}

// Kernel DRM drivers with Mesa userspace support.
var mesaDrivers = map[string]bool{
	"i915": true, "xe": true, "amdgpu": true, "radeon": true, "nouveau": true,
	"panfrost": true, "panthor": true, "msm": true, "lima": true, "etnaviv": true,
	"v3d": true, "vc4": true, "virtio_gpu": true, "powervr": true, "asahi": true,
	"vmwgfx": true, "freedreno": true,
}

// Display-less or virtual devices that must never be picked as the screen.
var notDisplay = map[string]bool{"vgem": true, "evdi": true, "udl": true}

func driverOf(node string) string {
	t, err := os.Readlink(filepath.Join("/sys/class/drm", node, "device/driver"))
	if err != nil {
		return ""
	}
	return filepath.Base(t)
}

func deviceOf(node string) string {
	t, _ := filepath.EvalSymlinks(filepath.Join("/sys/class/drm", node, "device"))
	return t
}

// Detect inspects /sys/class/drm.
func Detect() Info {
	var info Info
	ents, _ := os.ReadDir("/sys/class/drm")
	var cards, renders []string
	for _, e := range ents {
		n := e.Name()
		switch {
		case strings.HasPrefix(n, "card") && !strings.Contains(n, "-"):
			cards = append(cards, n)
		case strings.HasPrefix(n, "renderD"):
			renders = append(renders, n)
		}
	}
	sort.Strings(cards)
	sort.Strings(renders)
	best, bestScore := "", -1
	for _, c := range cards {
		drv := driverOf(c)
		if notDisplay[drv] {
			continue
		}
		conns, _ := filepath.Glob(filepath.Join("/sys/class/drm", c+"-*"))
		if len(conns) == 0 {
			continue
		}
		score := 1
		for _, cn := range conns {
			if strings.Contains(cn, "eDP") || strings.Contains(cn, "DSI") || strings.Contains(cn, "LVDS") {
				score = 2 // internal panel: this is the laptop screen
			}
		}
		if score > bestScore {
			best, bestScore = c, score
		}
	}
	if best == "" {
		return info
	}
	info.Card, info.CardDriver = "/dev/dri/"+best, driverOf(best)
	dev := deviceOf(best)
	pick := ""
	for _, r := range renders {
		if mesaDrivers[driverOf(r)] && deviceOf(r) == dev {
			pick = r
		}
	}
	if pick == "" {
		for _, r := range renders {
			if mesaDrivers[driverOf(r)] {
				pick = r
				break
			}
		}
	}
	if pick == "" {
		info.Software = true
		return info
	}
	info.Render, info.RenderDriver = "/dev/dri/"+pick, driverOf(pick)
	return info
}

const marker = "# Managed by zwieback."

// WriteDenialConf writes /etc/denial/session.conf inside the chroot rooted at
// root, unless the user has taken the file over (removed the marker line).
// mali selects ChromeOS's Mali driver (see PrepareMali).
func WriteDenialConf(root string, i Info, mali bool) error {
	p := filepath.Join(root, "etc/denial/session.conf")
	if b, err := os.ReadFile(p); err == nil && !strings.HasPrefix(string(b), marker) {
		return nil
	}
	if i.Card == "" {
		return nil
	}
	var b strings.Builder
	b.WriteString(marker + " Delete this line to stop zwieback rewriting this file.\n")
	fmt.Fprintf(&b, "# Detected: %s\n", i)
	switch {
	case mali:
		b.WriteString(maliConf(i))
	case i.Software:
		fmt.Fprintf(&b, "DENIAL_DRM_DEVICE=%s\n", i.Card)
		b.WriteString("LIBGL_ALWAYS_SOFTWARE=1\n")
	default:
		fmt.Fprintf(&b, "DENIAL_DRM_DEVICE=%s\n", i.Card)
		fmt.Fprintf(&b, "DENIAL_RENDER_DEVICE=%s\n", i.Render)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(b.String()), 0o644)
}

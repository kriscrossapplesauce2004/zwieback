package gpu

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteDenialConf(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "etc/denial/session.conf")
	hw := Info{Card: "/dev/dri/card0", CardDriver: "mediatek-drm", Render: "/dev/dri/renderD128", RenderDriver: "panfrost"}
	if err := WriteDenialConf(root, hw); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), "DENIAL_RENDER_DEVICE=/dev/dri/renderD128") || strings.Contains(string(b), "LIBGL_ALWAYS_SOFTWARE") {
		t.Fatalf("unexpected conf:\n%s", b)
	}
	sw := Info{Card: "/dev/dri/card0", CardDriver: "mediatek-drm", Software: true}
	WriteDenialConf(root, sw)
	b, _ = os.ReadFile(p)
	if !strings.Contains(string(b), "LIBGL_ALWAYS_SOFTWARE=1") {
		t.Fatalf("software conf missing:\n%s", b)
	}
	// User takes the file over: we must not touch it.
	os.WriteFile(p, []byte("DENIAL_DRM_DEVICE=/dev/dri/card1\n"), 0o644)
	WriteDenialConf(root, hw)
	b, _ = os.ReadFile(p)
	if string(b) != "DENIAL_DRM_DEVICE=/dev/dri/card1\n" {
		t.Fatalf("clobbered user conf:\n%s", b)
	}
}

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
	if err := WriteDenialConf(root, hw, false); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), "DENIAL_RENDER_DEVICE=/dev/dri/renderD128") || strings.Contains(string(b), "LIBGL_ALWAYS_SOFTWARE") {
		t.Fatalf("unexpected conf:\n%s", b)
	}
	sw := Info{Card: "/dev/dri/card0", CardDriver: "mediatek-drm", Software: true}
	WriteDenialConf(root, sw, false)
	b, _ = os.ReadFile(p)
	if !strings.Contains(string(b), "LIBGL_ALWAYS_SOFTWARE=1") {
		t.Fatalf("software conf missing:\n%s", b)
	}
	WriteDenialConf(root, sw, true)
	b, _ = os.ReadFile(p)
	for _, want := range []string{
		"DENIAL_DRM_DEVICE=/dev/dri/card0\n",
		"DENIAL_RENDER_DEVICE=/dev/dri/card0\n",
		"export LD_LIBRARY_PATH=" + MaliDir + "\n",
		"export DENIAL_NO_VULKAN=1\n",
	} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("mali conf lacks %q:\n%s", want, b)
		}
	}
	if strings.Contains(string(b), "LIBGL_ALWAYS_SOFTWARE") {
		t.Fatalf("mali conf forces software:\n%s", b)
	}
	// User takes the file over: we must not touch it.
	os.WriteFile(p, []byte("DENIAL_DRM_DEVICE=/dev/dri/card1\n"), 0o644)
	WriteDenialConf(root, hw, false)
	b, _ = os.ReadFile(p)
	if string(b) != "DENIAL_DRM_DEVICE=/dev/dri/card1\n" {
		t.Fatalf("clobbered user conf:\n%s", b)
	}
}

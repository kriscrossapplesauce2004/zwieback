// Package meta stores per-chroot metadata.
package meta

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/kriscrossapplesauce2004/zwieback/internal/paths"
)

// Meta describes an installed chroot.
type Meta struct {
	Name    string `json:"name"`
	Distro  string `json:"distro"`
	Arch    string `json:"arch"`
	User    string `json:"user"`
	Desktop bool   `json:"desktop"`
	// Rice names the Denial plugin selected at create time.
	Rice string `json:"rice,omitempty"`
	// PluginsPending means the selection still has to be built and applied
	// from inside a running Denial session.
	PluginsPending bool `json:"plugins_pending,omitempty"`
	// GPU is the rendering mode: "" picks Mesa (or software), "mali" borrows
	// ChromeOS's Mali driver for the compositor.
	GPU     string    `json:"gpu,omitempty"`
	Created time.Time `json:"created"`
}

// Load reads metadata for name.
func Load(name string) (*Meta, error) {
	b, err := os.ReadFile(paths.Meta(name))
	if err != nil {
		return nil, err
	}
	var m Meta
	return &m, json.Unmarshal(b, &m)
}

// Save writes m.
func (m *Meta) Save() error {
	if err := os.MkdirAll(paths.MetaDir(), 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	// Write, flush and rename, so a hard reboot can't leave a 0-byte file.
	dst := paths.Meta(m.Name)
	f, err := os.CreateTemp(paths.MetaDir(), ".meta-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(0o644); err != nil {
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
	return os.Rename(f.Name(), dst)
}

// List returns all chroot names with metadata.
func List() []string {
	ms, _ := filepath.Glob(filepath.Join(paths.MetaDir(), "*.json"))
	var out []string
	for _, m := range ms {
		out = append(out, strings.TrimSuffix(filepath.Base(m), ".json"))
	}
	sort.Strings(out)
	return out
}

// Default picks the chroot to use when none is named: the only one.
func Default() string {
	l := List()
	if len(l) == 1 {
		return l[0]
	}
	return ""
}

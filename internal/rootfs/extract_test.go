package rootfs

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

type entry struct {
	name, link, body string
	typ              byte
	mode             int64
}

func mkTar(t *testing.T, ents []entry) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range ents {
		h := &tar.Header{Name: e.name, Linkname: e.link, Typeflag: e.typ, Mode: e.mode, Uid: os.Getuid(), Gid: os.Getgid()}
		if e.typ == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg {
			tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	return &buf
}

func TestExtractStripAndModes(t *testing.T) {
	root := t.TempDir()
	buf := mkTar(t, []entry{
		{name: "root.x86_64/", typ: tar.TypeDir, mode: 0o755},
		{name: "root.x86_64/etc/", typ: tar.TypeDir, mode: 0o755},
		{name: "root.x86_64/etc/hostname", typ: tar.TypeReg, mode: 0o644, body: "box\n"},
		{name: "root.x86_64/usr/bin/su", typ: tar.TypeReg, mode: 0o4755, body: "#!"},
		{name: "root.x86_64/bin", typ: tar.TypeSymlink, link: "usr/bin"},
		{name: "root.x86_64/usr/bin/su2", typ: tar.TypeLink, link: "root.x86_64/usr/bin/su"},
		{name: "outside-the-prefix", typ: tar.TypeReg, mode: 0o644, body: "nope"},
	})
	if err := Extract(buf, root, "root.x86_64", nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "etc/hostname")); string(b) != "box\n" {
		t.Fatalf("hostname = %q", b)
	}
	fi, err := os.Stat(filepath.Join(root, "usr/bin/su"))
	if err != nil || fi.Mode()&os.ModeSetuid == 0 {
		t.Fatalf("setuid lost: %v %v", fi.Mode(), err)
	}
	if l, _ := os.Readlink(filepath.Join(root, "bin")); l != "usr/bin" {
		t.Fatalf("symlink = %q", l)
	}
	a, _ := os.Stat(filepath.Join(root, "usr/bin/su"))
	b, _ := os.Stat(filepath.Join(root, "usr/bin/su2"))
	if !os.SameFile(a, b) {
		t.Fatal("hardlink not preserved")
	}
	if _, err := os.Stat(filepath.Join(root, "outside-the-prefix")); err == nil {
		t.Fatal("entry outside strip prefix was extracted")
	}
}

// A symlink pointing outside root, followed by a file "through" it, must land
// inside root, never on the host.
func TestExtractSymlinkEscape(t *testing.T) {
	outside := t.TempDir()
	root := t.TempDir()
	buf := mkTar(t, []entry{
		{name: "evil", typ: tar.TypeSymlink, link: outside},
		{name: "evil/pwned", typ: tar.TypeReg, mode: 0o644, body: "x"},
		{name: "dotdot", typ: tar.TypeSymlink, link: "../../../../../../.."},
		{name: "dotdot/tmp/pwned2", typ: tar.TypeReg, mode: 0o644, body: "x"},
		{name: "../../escape", typ: tar.TypeReg, mode: 0o644, body: "x"},
	})
	if err := Extract(buf, root, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "pwned")); err == nil {
		t.Fatal("wrote through a symlink outside root")
	}
	if _, err := os.Stat("/tmp/pwned2"); err == nil {
		t.Fatal("wrote through a ../ symlink outside root")
	}
	if _, err := os.Stat(filepath.Join(root, "escape")); err != nil {
		t.Fatalf("../ entry should be clamped inside root: %v", err)
	}
}

func TestChecksumFor(t *testing.T) {
	sums := []byte("abc  archlinux-x86_64.iso\n9aae  archlinux-bootstrap-x86_64.tar.zst\n")
	got, err := ChecksumFor(sums, "archlinux-bootstrap-x86_64.tar.zst")
	if err != nil || got != "9aae" {
		t.Fatalf("got %q %v", got, err)
	}
	if _, err := ChecksumFor(sums, "missing"); err == nil {
		t.Fatal("expected error")
	}
}

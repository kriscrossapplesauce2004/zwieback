package rootfs

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	securejoin "github.com/cyphar/filepath-securejoin"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/sys/unix"
)

// Open returns a decompressing reader for a .tar.gz or .tar.zst file.
func Open(path string) (io.ReadCloser, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	br := bufio.NewReaderSize(f, 1<<20)
	magic, _ := br.Peek(4)
	switch {
	case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		gz, err := gzip.NewReader(br)
		if err != nil {
			f.Close()
			return nil, err
		}
		return &stack{Reader: gz, closers: []io.Closer{gz, f}}, nil
	case len(magic) == 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd:
		zr, err := zstd.NewReader(br, zstd.WithDecoderMaxWindow(1<<31))
		if err != nil {
			f.Close()
			return nil, err
		}
		return &stack{Reader: zr, closers: []io.Closer{closerFunc(func() error { zr.Close(); return nil }), f}}, nil
	default:
		return &stack{Reader: br, closers: []io.Closer{f}}, nil
	}
}

type closerFunc func() error

func (c closerFunc) Close() error { return c() }

type stack struct {
	io.Reader
	closers []io.Closer
}

func (s *stack) Close() error {
	for _, c := range s.closers {
		c.Close()
	}
	return nil
}

// Extract unpacks a tar stream into root, preserving ownership, modes,
// setuid bits, device nodes and xattrs (file capabilities). Entries are
// resolved inside root without following symlinks out of it, so a hostile
// or broken tarball cannot write to the host. strip is a leading path
// prefix to remove (e.g. "root.x86_64/").
func Extract(r io.Reader, root, strip string, log io.Writer) error {
	tr := tar.NewReader(r)
	n := 0
	start := time.Now()
	type dirMeta struct {
		path  string
		mtime time.Time
	}
	var dirs []dirMeta
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar: %w", err)
		}
		name := path.Clean("/" + hdr.Name)
		if strip != "" {
			s := path.Clean("/" + strip)
			if name == s {
				continue
			}
			if !strings.HasPrefix(name, s+"/") {
				continue
			}
			name = strings.TrimPrefix(name, s)
		}
		if name == "/" {
			continue
		}
		target, err := resolve(root, name)
		if err != nil {
			return err
		}
		mode := uint32(hdr.Mode & 07777)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if fi, err := os.Lstat(target); err == nil && !fi.IsDir() {
				os.Remove(target)
			}
			if err := os.Mkdir(target, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			dirs = append(dirs, dirMeta{target, hdr.ModTime})
		case tar.TypeReg, tar.TypeRegA:
			if err := replace(target); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY|unix.O_NOFOLLOW, 0o600)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				f.Close()
				return fmt.Errorf("write %s: %w", name, err)
			}
			if err := f.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := replace(target); err != nil {
				return err
			}
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return fmt.Errorf("symlink %s: %w", name, err)
			}
		case tar.TypeLink:
			lname := path.Clean("/" + hdr.Linkname)
			if strip != "" {
				lname = strings.TrimPrefix(lname, path.Clean("/"+strip))
			}
			src, err := resolve(root, lname)
			if err != nil {
				return err
			}
			if err := replace(target); err != nil {
				return err
			}
			if err := os.Link(src, target); err != nil {
				return fmt.Errorf("hardlink %s: %w", name, err)
			}
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			if err := replace(target); err != nil {
				return err
			}
			m := mode
			switch hdr.Typeflag {
			case tar.TypeChar:
				m |= unix.S_IFCHR
			case tar.TypeBlock:
				m |= unix.S_IFBLK
			default:
				m |= unix.S_IFIFO
			}
			dev := int(unix.Mkdev(uint32(hdr.Devmajor), uint32(hdr.Devminor)))
			if err := unix.Mknod(target, m, dev); err != nil {
				return fmt.Errorf("mknod %s: %w", name, err)
			}
		default:
			continue // pax globals, GNU sparse markers, etc.
		}
		if hdr.Typeflag == tar.TypeLink {
			// A hardlink shares its inode with the original, which already
			// has its owner and mode. chown here would strip setuid from it.
			n++
			continue
		}
		if err := os.Lchown(target, hdr.Uid, hdr.Gid); err != nil {
			return fmt.Errorf("chown %s: %w", name, err)
		}
		for k, v := range hdr.PAXRecords {
			if attr, ok := strings.CutPrefix(k, "SCHILY.xattr."); ok {
				// Best effort: security.capability matters, others rarely do.
				_ = unix.Lsetxattr(target, attr, []byte(v), 0)
			}
		}
		if hdr.Typeflag != tar.TypeSymlink {
			// chmod after chown: chown clears setuid/setgid.
			if err := os.Chmod(target, os.FileMode(mode&0o777)|modeBits(mode)); err != nil {
				return fmt.Errorf("chmod %s: %w", name, err)
			}
			if hdr.Typeflag != tar.TypeDir {
				_ = os.Chtimes(target, hdr.ModTime, hdr.ModTime)
			}
		}
		n++
		if log != nil && n%5000 == 0 {
			fmt.Fprintf(log, "\r  extracted %d entries", n)
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Chtimes(dirs[i].path, dirs[i].mtime, dirs[i].mtime)
	}
	if log != nil {
		fmt.Fprintf(log, "\r  extracted %d entries in %s\n", n, time.Since(start).Round(time.Second))
	}
	return nil
}

func modeBits(m uint32) os.FileMode {
	var fm os.FileMode
	if m&unix.S_ISUID != 0 {
		fm |= os.ModeSetuid
	}
	if m&unix.S_ISGID != 0 {
		fm |= os.ModeSetgid
	}
	if m&unix.S_ISVTX != 0 {
		fm |= os.ModeSticky
	}
	return fm
}

// resolve maps an archive path to a host path inside root. Parent
// directories are resolved with symlinks scoped to root; the last component
// is never followed.
func resolve(root, name string) (string, error) {
	dir, base := path.Split(name)
	parent, err := securejoin.SecureJoin(root, dir)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", name, err)
	}
	if base == "" || base == "." || base == ".." {
		return "", fmt.Errorf("bad tar entry %q", name)
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	return filepath.Join(parent, base), nil
}

// replace removes whatever non-directory sits at target.
func replace(target string) error {
	fi, err := os.Lstat(target)
	if err != nil {
		return nil
	}
	if fi.IsDir() {
		return os.RemoveAll(target)
	}
	return os.Remove(target)
}

// Package rootfs downloads, verifies and unpacks distro root filesystems.
package rootfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
)

var client = &http.Client{Timeout: 0}

// Get fetches a small URL into memory.
func Get(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "zwieback")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 16<<20))
}

// Download streams url into dest (via dest+".part"), printing progress to w.
func Download(ctx context.Context, url, dest string, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "zwieback")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	part := dest + ".part"
	f, err := os.Create(part)
	if err != nil {
		return err
	}
	pr := &progress{w: w, total: resp.ContentLength, last: time.Now()}
	_, err = io.Copy(f, io.TeeReader(resp.Body, pr))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	fmt.Fprintln(w)
	if err != nil {
		os.Remove(part)
		return fmt.Errorf("download %s: %w", url, err)
	}
	return os.Rename(part, dest)
}

type progress struct {
	w     io.Writer
	total int64
	done  int64
	last  time.Time
}

func (p *progress) Write(b []byte) (int, error) {
	p.done += int64(len(b))
	if time.Since(p.last) > 500*time.Millisecond || p.done == p.total {
		p.last = time.Now()
		if p.total > 0 {
			fmt.Fprintf(p.w, "\r  %4d / %d MiB (%3d%%)", p.done>>20, p.total>>20, p.done*100/p.total)
		} else {
			fmt.Fprintf(p.w, "\r  %4d MiB", p.done>>20)
		}
	}
	return len(b), nil
}

func fileHash(path string, h interface {
	io.Writer
	Sum([]byte) []byte
}) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// VerifySHA256 checks path against a hex digest.
func VerifySHA256(path, want string) error {
	got, err := fileHash(path, sha256.New())
	if err != nil {
		return err
	}
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("sha256 mismatch for %s: got %s, want %s", path, got, want)
	}
	return nil
}

// VerifyMD5 checks path against a hex digest. MD5 only catches corruption;
// authenticity comes from VerifySignature.
func VerifyMD5(path, want string) error {
	got, err := fileHash(path, md5.New())
	if err != nil {
		return err
	}
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("md5 mismatch for %s: got %s, want %s", path, got, want)
	}
	return nil
}

// ChecksumFor finds the digest for filename in a sha256sums/md5 style file.
func ChecksumFor(sums []byte, filename string) (string, error) {
	for _, line := range strings.Split(string(sums), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == filename {
			return f[0], nil
		}
	}
	return "", fmt.Errorf("no checksum for %s", filename)
}

// KeyFingerprint parses an armored public key and returns the primary key's
// uppercase hex fingerprint. It fails unless there is exactly one key.
func KeyFingerprint(armored []byte) (string, error) {
	ents, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(armored))
	if err != nil {
		return "", fmt.Errorf("parse key: %w", err)
	}
	if len(ents) != 1 {
		return "", fmt.Errorf("expected exactly one key, got %d", len(ents))
	}
	return strings.ToUpper(hex.EncodeToString(ents[0].PrimaryKey.Fingerprint)), nil
}

// VerifySignature checks a detached binary signature over path, made by the
// armored key whose fingerprint must equal wantFpr.
func VerifySignature(path string, sig, armoredKey []byte, wantFpr string) error {
	fpr, err := KeyFingerprint(armoredKey)
	if err != nil {
		return err
	}
	if !strings.EqualFold(fpr, wantFpr) {
		return fmt.Errorf("signing key fingerprint %s, want %s", fpr, wantFpr)
	}
	ring, _ := openpgp.ReadArmoredKeyRing(bytes.NewReader(armoredKey))
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var signer *openpgp.Entity
	if bytes.HasPrefix(bytes.TrimSpace(sig), []byte("-----BEGIN")) {
		signer, err = openpgp.CheckArmoredDetachedSignature(ring, f, bytes.NewReader(sig), nil)
	} else {
		signer, err = openpgp.CheckDetachedSignature(ring, f, bytes.NewReader(sig), nil)
	}
	if err != nil {
		return fmt.Errorf("bad signature on %s: %w", path, err)
	}
	if !strings.EqualFold(hex.EncodeToString(signer.PrimaryKey.Fingerprint), wantFpr) {
		return fmt.Errorf("signed by unexpected key")
	}
	return nil
}

package gpu

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"testing"
)

// fakeLib builds the smallest ELF64 that debug/elf accepts with a
// PT_DYNAMIC holding tags (plus a DT_NULL and some spare slots).
func fakeLib(tags [][2]uint64) []byte {
	le := binary.LittleEndian
	const ehsize, phsize = 64, 56
	dynOff := uint64(ehsize + phsize)
	n := len(tags) + 3
	b := make([]byte, int(dynOff)+16*n)
	copy(b, "\x7fELF")
	b[4], b[5], b[6] = 2, 1, 1 // 64-bit, little endian, version 1
	le.PutUint16(b[16:], uint16(elf.ET_DYN))
	le.PutUint16(b[18:], uint16(elf.EM_AARCH64))
	le.PutUint32(b[20:], 1)
	le.PutUint64(b[32:], ehsize) // phoff
	le.PutUint16(b[52:], ehsize)
	le.PutUint16(b[54:], phsize)
	le.PutUint16(b[56:], 1)
	ph := b[ehsize:]
	le.PutUint32(ph[0:], uint32(elf.PT_DYNAMIC))
	le.PutUint64(ph[8:], dynOff)
	le.PutUint64(ph[16:], dynOff)
	le.PutUint64(ph[24:], dynOff)
	le.PutUint64(ph[32:], uint64(16*n))
	le.PutUint64(ph[40:], uint64(16*n))
	for i, t := range tags {
		le.PutUint64(b[dynOff+uint64(16*i):], t[0])
		le.PutUint64(b[dynOff+uint64(16*i)+8:], t[1])
	}
	return b
}

func dynTags(t *testing.T, b []byte) [][2]uint64 {
	t.Helper()
	le := binary.LittleEndian
	var out [][2]uint64
	for o := 64 + 56; o+16 <= len(b); o += 16 {
		out = append(out, [2]uint64{le.Uint64(b[o:]), le.Uint64(b[o+8:])})
	}
	return out
}

func TestStripVersionNeeds(t *testing.T) {
	in := fakeLib([][2]uint64{
		{1, 0x10}, // DT_NEEDED
		{dtVERSYM, 0x7000},
		{dtRELR, 0x8000},
		{dtVERNEED, 0x7ce0},
		{dtVERNEEDNUM, 3},
		{0x6ffffef5, 0x7db0}, // DT_GNU_HASH
	})
	out, changed, err := StripVersionNeeds(in)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if len(out) != len(in) {
		t.Fatalf("size changed: %d -> %d", len(in), len(out))
	}
	got := dynTags(t, out)
	want := [][2]uint64{{1, 0x10}, {dtRELR, 0x8000}, {0x6ffffef5, 0x7db0}}
	for i, w := range want {
		if got[i] != w {
			t.Fatalf("entry %d = %#x, want %#x (all: %#x)", i, got[i], w, got)
		}
	}
	for _, e := range got[len(want):] {
		if e != [2]uint64{} {
			t.Fatalf("tail not DT_NULL: %#x", got)
		}
	}
	if !bytes.Equal(out[:64+56], in[:64+56]) {
		t.Fatal("headers changed")
	}
	if _, err := elf.NewFile(bytes.NewReader(out)); err != nil {
		t.Fatal(err)
	}
	// Already loadable (no DT_RELR): left alone.
	plain := fakeLib([][2]uint64{{1, 0x10}, {dtVERSYM, 1}, {dtVERNEED, 2}, {dtVERNEEDNUM, 1}})
	if out, changed, err := StripVersionNeeds(plain); err != nil || changed || !bytes.Equal(out, plain) {
		t.Fatalf("plain lib touched: changed=%v err=%v", changed, err)
	}
}

func TestShimEmbedded(t *testing.T) {
	f, err := elf.NewFile(bytes.NewReader(maliShim))
	if err != nil {
		t.Fatal(err)
	}
	if f.Machine != elf.EM_AARCH64 {
		t.Fatalf("shim is %v", f.Machine)
	}
	libs, _ := f.ImportedLibraries()
	found := false
	for _, l := range libs {
		found = found || l == "libmali.so.0"
	}
	if !found {
		t.Fatalf("shim doesn't need libmali.so.0: %v", libs)
	}
	syms, _ := f.DynamicSymbols()
	exp := map[string]bool{}
	for _, s := range syms {
		if s.Section != elf.SHN_UNDEF && elf.ST_BIND(s.Info) == elf.STB_GLOBAL {
			exp[s.Name] = true
		}
	}
	for _, n := range []string{"eglQueryString", "eglGetDisplay", "eglGetPlatformDisplay", "eglGetPlatformDisplayEXT", "eglGetProcAddress"} {
		if !exp[n] {
			t.Fatalf("shim doesn't export %s (exports %v)", n, exp)
		}
	}
	if len(exp) != 5 {
		t.Fatalf("shim exports extra symbols, which would shadow libmali's: %v", exp)
	}
}

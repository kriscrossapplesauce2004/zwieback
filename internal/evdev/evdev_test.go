package evdev

import "testing"

func TestSlotForKey(t *testing.T) {
	cases := map[int]int{KeyF1: 1, KeyF10: 10, KeyBack: 1, KeyForward: 2, KeyRefresh: 3, KeyA: 0}
	for code, want := range cases {
		if got := SlotForKey(code); got != want {
			t.Errorf("SlotForKey(%d) = %d, want %d", code, got, want)
		}
	}
}

func press(c *Combo, codes ...int) int {
	r := 0
	for _, k := range codes {
		if s := c.Feed(k, 1); s != 0 {
			r = s
		}
	}
	return r
}

func release(c *Combo, codes ...int) int {
	r := 0
	for _, k := range codes {
		if s := c.Feed(k, 0); s != 0 {
			r = s
		}
	}
	return r
}

func TestComboFiresOnlyAfterRelease(t *testing.T) {
	var c Combo
	if s := press(&c, KeyLeftCtrl, KeyRightAlt, KeyLeftShift, KeyForward); s != 0 {
		t.Fatalf("fired while keys still down: %d", s)
	}
	if s := c.Feed(KeyForward, 2); s != 0 {
		t.Fatal("autorepeat fired")
	}
	if s := release(&c, KeyForward, KeyLeftShift, KeyRightAlt); s != 0 {
		t.Fatalf("fired with ctrl still down: %d", s)
	}
	if s := release(&c, KeyLeftCtrl); s != 2 {
		t.Fatalf("expected slot 2 after full release, got %d", s)
	}
	if s := press(&c, KeyA); s != 0 || release(&c, KeyA) != 0 {
		t.Fatal("combo fired twice")
	}
}

func TestComboNeedsAllModifiers(t *testing.T) {
	var c Combo
	press(&c, KeyLeftCtrl, KeyLeftAlt, KeyForward) // no shift: ChromeOS's own shortcut
	if s := release(&c, KeyForward, KeyLeftAlt, KeyLeftCtrl); s != 0 {
		t.Fatalf("ctrl+alt without shift fired %d", s)
	}
	press(&c, KeyLeftShift, KeyF1+2)
	if s := release(&c, KeyF1+2, KeyLeftShift); s != 0 {
		t.Fatalf("shift only fired %d", s)
	}
}

// Samples as the poller sees them: modifiers in a sloppy order, the slot key
// tapped, then everything let go one key at a time.
func TestComboFromKeyStateSamples(t *testing.T) {
	press := func(b KeyBits, keys ...int) KeyBits {
		for _, k := range keys {
			b[k/8] |= 1 << (k % 8)
		}
		return b
	}
	release := func(b KeyBits, keys ...int) KeyBits {
		for _, k := range keys {
			b[k/8] &^= 1 << (k % 8)
		}
		return b
	}
	var s [8]KeyBits
	s[1] = press(s[0], KeyLeftAlt)
	s[2] = press(s[1], KeyRightCtrl, KeyLeftShift) // two changes in one sample
	s[3] = press(s[2], KeyF1)
	s[4] = release(s[3], KeyF1)
	s[5] = release(s[4], KeyLeftAlt, KeyRightCtrl)
	s[6] = release(s[5], KeyLeftShift)
	s[7] = s[6]
	var c Combo
	for i := 1; i < len(s); i++ {
		got := c.Diff(&s[i-1], &s[i])
		want := 0
		if i == 6 {
			want = 1
		}
		if got != want {
			t.Fatalf("sample %d: slot %d, want %d", i, got, want)
		}
	}
	// Ctrl+Alt+F1 without Shift does nothing (that one belongs to the compositor).
	var n [5]KeyBits
	n[1] = press(n[0], KeyLeftCtrl, KeyLeftAlt)
	n[2] = press(n[1], KeyF1)
	n[3] = release(n[2], KeyF1)
	n[4] = release(n[3], KeyLeftCtrl, KeyLeftAlt)
	var c2 Combo
	for i := 1; i < len(n); i++ {
		if got := c2.Diff(&n[i-1], &n[i]); got != 0 {
			t.Fatalf("no-shift sample %d fired slot %d", i, got)
		}
	}
}

func TestEviocgkeyNumber(t *testing.T) {
	var b KeyBits
	if got, want := ioc(2, 'E', 0x18, uintptr(len(b))), uintptr(0x80604518); got != want {
		t.Fatalf("EVIOCGKEY(%d) = %#x, want %#x", len(b), got, want)
	}
}

// steelix (corsola): function_row_physmap and the keymap from its device tree.
var steelixPhysmap = "02 32 22 12 34 24 14 29 19 04\n"
var steelixKeymap = map[uint32]int{
	0x02: KeyBack, 0x32: KeyRefresh, 0x22: KeyZoom, 0x12: KeyScale,
	0x34: KeyBrightDown, 0x24: KeyBrightUp, 0x14: 248, /* KEY_MICMUTE */
	0x29: KeyMute, 0x19: KeyVolumeDown, 0x04: KeyVolumeUp,
}

func steelixSlots(t *testing.T) map[int]int {
	t.Helper()
	m := topRowSlots(parsePhysmap(steelixPhysmap), func(sc uint32) (int, bool) {
		k, ok := steelixKeymap[sc]
		return k, ok
	})
	if m == nil {
		t.Fatal("no slots")
	}
	return m
}

func TestTopRowFromPhysmap(t *testing.T) {
	m := steelixSlots(t)
	want := map[int]int{KeyBack: 1, KeyRefresh: 2, KeyZoom: 3, KeyScale: 4, KeyBrightDown: 5,
		KeyBrightUp: 6, 248: 7, KeyMute: 8, KeyVolumeDown: 9, KeyVolumeUp: 10}
	for k, s := range want {
		if m[k] != s {
			t.Fatalf("key %d -> slot %d, want %d (map %v)", k, m[k], s, m)
		}
	}
	if parsePhysmap("zz 02") != nil || parsePhysmap("") != nil {
		t.Fatal("bad physmap parsed")
	}
}

func TestComboUsesKeyboardLayout(t *testing.T) {
	// The bug: on steelix, Refresh is the 2nd key but the classic table says 3.
	c := Combo{Slots: steelixSlots(t)}
	press(&c, KeyLeftCtrl, KeyLeftAlt, KeyLeftShift, KeyRefresh)
	if s := release(&c, KeyRefresh, KeyLeftShift, KeyLeftAlt, KeyLeftCtrl); s != 2 {
		t.Fatalf("ctrl+alt+shift+refresh on steelix = slot %d, want 2", s)
	}
	// An external keyboard's F-keys still work through the fallback.
	press(&c, KeyLeftCtrl, KeyLeftAlt, KeyLeftShift, KeyF1)
	if s := release(&c, KeyF1, KeyLeftShift, KeyLeftAlt, KeyLeftCtrl); s != 1 {
		t.Fatalf("F1 = slot %d, want 1", s)
	}
}

func TestComboNoShiftOnlyWhenAllowed(t *testing.T) {
	linux := false
	c := Combo{Slots: steelixSlots(t), NoShift: func() bool { return linux }}
	press(&c, KeyLeftCtrl, KeyLeftAlt, KeyBack)
	if s := release(&c, KeyBack, KeyLeftAlt, KeyLeftCtrl); s != 0 {
		t.Fatalf("ctrl+alt+back in ChromeOS fired %d", s)
	}
	linux = true
	press(&c, KeyLeftCtrl, KeyLeftAlt, KeyBack)
	if s := release(&c, KeyBack, KeyLeftAlt, KeyLeftCtrl); s != 1 {
		t.Fatalf("ctrl+alt+back in Linux = %d, want 1", s)
	}
}

func TestEviocgkeycodeNumber(t *testing.T) {
	if eviocgkeycode != 0x80084504 {
		t.Fatalf("EVIOCGKEYCODE = %#x", eviocgkeycode)
	}
}

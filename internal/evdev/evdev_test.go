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

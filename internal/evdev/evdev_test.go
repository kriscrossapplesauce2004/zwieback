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

func TestCombo(t *testing.T) {
	var c Combo
	if c.Feed(KeyForward, 1) != 0 {
		t.Fatal("no modifiers should not switch")
	}
	c.Feed(KeyLeftCtrl, 1)
	c.Feed(KeyRightAlt, 1)
	if c.Feed(KeyForward, 1) != 0 {
		t.Fatal("ctrl+alt without shift must not switch (ChromeOS owns that)")
	}
	c.Feed(KeyLeftShift, 1)
	if got := c.Feed(KeyForward, 1); got != 2 {
		t.Fatalf("ctrl+alt+shift+forward = %d, want 2", got)
	}
	if got := c.Feed(KeyForward, 2); got != 0 {
		t.Fatal("autorepeat must not re-trigger")
	}
	c.Feed(KeyLeftShift, 0)
	if c.Feed(KeyBack, 1) != 0 {
		t.Fatal("released shift must not switch")
	}
}

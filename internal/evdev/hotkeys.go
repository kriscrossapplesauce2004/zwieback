package evdev

import (
	"context"
	"log"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Combo tracks Ctrl+Alt+Shift+<top-row> presses. A recognised combo only
// fires once every key has been released: if we switched while keys were
// still down, the new owner would grab the keyboard and ChromeOS would never
// see the key-ups, leaving Ctrl/Alt/Shift stuck when you come back.
//
// Ctrl+Alt+<top-row> without Shift also counts while NoShift says so: the
// daemon allows it while Linux is on screen, like Ctrl+Alt+F<n> on a PC. In
// ChromeOS those are Chrome's own shortcuts (Ctrl+Alt+Refresh opens the VT2
// console), so there it takes Shift.
type Combo struct {
	// Slots maps this keyboard's top-row keys to slots (see TopRow); keys
	// it doesn't list fall back to SlotForKey.
	Slots   map[int]int
	NoShift func() bool
	down    map[int]bool
	pending int
}

func (c *Combo) slotFor(code int) int {
	if s, ok := c.Slots[code]; ok {
		return s
	}
	return SlotForKey(code)
}

func (c *Combo) mods() (ctrl, alt, shift bool) {
	return c.down[KeyLeftCtrl] || c.down[KeyRightCtrl],
		c.down[KeyLeftAlt] || c.down[KeyRightAlt],
		c.down[KeyLeftShift] || c.down[KeyRightShift]
}

// Feed processes one key event (value 1 = press, 0 = release, 2 = repeat)
// and returns the slot to switch to once a combo is complete and released.
func (c *Combo) Feed(code int, value int32) int {
	if c.down == nil {
		c.down = map[int]bool{}
	}
	switch value {
	case 1:
		c.down[code] = true
		if ctrl, alt, shift := c.mods(); ctrl && alt && (shift || c.NoShift != nil && c.NoShift()) {
			if slot := c.slotFor(code); slot > 0 {
				c.pending = slot
			}
		}
	case 0:
		delete(c.down, code)
		if c.pending > 0 && len(c.down) == 0 {
			slot := c.pending
			c.pending = 0
			return slot
		}
	}
	return 0
}

// pollInterval is how often held keys are sampled. A deliberate
// Ctrl+Alt+Shift+key press lasts far longer than this.
const pollInterval = 25 * time.Millisecond

// Diff feeds the keys that changed between two key-state samples into the
// combo, as presses and releases, and returns a slot if one fired.
func (c *Combo) Diff(prev, cur *KeyBits) int {
	slot := 0
	for i := range cur {
		if prev[i] == cur[i] {
			continue
		}
		for b := 0; b < 8; b++ {
			k := i*8 + b
			was, is := prev.Down(k), cur.Down(k)
			if was == is {
				continue
			}
			v := int32(0)
			if is {
				v = 1
			}
			if s := c.Feed(k, v); s > 0 {
				slot = s
			}
		}
	}
	return slot
}

// Listen watches every keyboard for Ctrl+Alt+Shift+<top-row N> and calls fn(N).
// noShift, if set, says when Ctrl+Alt+<top-row N> is enough (see Combo).
// It samples which keys are held (EVIOCGKEY) instead of reading events: while
// Linux is on screen the compositor holds an exclusive grab on the keyboard,
// so an event reader would hear nothing exactly when the hotkey matters.
func Listen(ctx context.Context, fn func(slot int), noShift func() bool, logger *log.Logger) {
	var mu sync.Mutex
	open := map[string]bool{}
	scan := func() {
		ms, _ := filepath.Glob("/dev/input/event*")
		for _, m := range ms {
			mu.Lock()
			if open[m] {
				mu.Unlock()
				continue
			}
			open[m] = true
			mu.Unlock()
			go func(path string) {
				defer func() { mu.Lock(); delete(open, path); mu.Unlock() }()
				watch(ctx, path, fn, noShift, logger)
			}(m)
		}
	}
	scan()
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			scan()
		}
	}
}

func watch(ctx context.Context, path string, fn func(int), noShift func() bool, logger *log.Logger) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return
	}
	defer unix.Close(fd)
	caps, err := ReadCaps(fd)
	if err != nil || !caps.HasKey(KeyLeftCtrl) {
		// Not a keyboard. Park until shutdown so we don't rescan it forever.
		<-ctx.Done()
		return
	}
	combo := Combo{Slots: TopRow(fd, path), NoShift: noShift}
	if combo.Slots == nil && caps.HasKey(KeyRefresh) && !caps.HasKey(KeyForward) {
		// A newer layout whose kernel doesn't publish it: no Forward key,
		// so Refresh and the keys after it sit one place further left.
		combo.Slots = map[int]int{KeyBack: 1, KeyRefresh: 2, KeyZoom: 3, KeyScale: 4}
	}
	if logger != nil {
		if combo.Slots != nil {
			logger.Printf("hotkeys: watching %s (top row from function_row_physmap: %v)", path, combo.Slots)
		} else {
			logger.Printf("hotkeys: watching %s", path)
		}
	}
	var prev, cur KeyBits
	if KeyState(fd, &prev) != nil {
		return
	}
	t := time.NewTicker(pollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := KeyState(fd, &cur); err != nil {
			return // unplugged; the rescan picks it up again if it returns
		}
		if slot := combo.Diff(&prev, &cur); slot > 0 {
			fn(slot)
		}
		prev = cur
	}
}

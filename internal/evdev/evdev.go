// Package evdev has the bits of the Linux input API zwieback needs: device
// classification, exclusive grabs, revocation and a hotkey listener.
package evdev

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// Event types and codes from linux/input-event-codes.h.
const (
	EvKey = 0x01
	EvRel = 0x02
	EvAbs = 0x03
	EvSw  = 0x05

	KeyLeftCtrl   = 29
	KeyLeftShift  = 42
	KeyRightShift = 54
	KeyLeftAlt    = 56
	KeyRightCtrl  = 97
	KeyRightAlt   = 100
	KeyA          = 30
	KeyF1         = 59
	KeyF10        = 68
	KeyMute       = 113
	KeyVolumeDown = 114
	KeyVolumeUp   = 115
	KeyScale      = 120 // ChromeOS "overview" key
	KeyBack       = 158
	KeyForward    = 159
	KeyRefresh    = 173
	KeyBrightDown = 224
	KeyBrightUp   = 225
	KeyZoom       = 372 // ChromeOS "fullscreen" key
	BtnLeft       = 0x110
	BtnToolFinger = 0x145
	BtnTouch      = 0x14a

	SwLid = 0x00

	maxKey = 0x2ff
	maxSw  = 0x10
)

func ioc(dir, typ, nr, size uintptr) uintptr {
	return dir<<30 | size<<16 | typ<<8 | nr
}

var (
	eviocgrab   = ioc(1, 'E', 0x90, 4)
	eviocrevoke = ioc(1, 'E', 0x91, 4)
)

func eviocgbit(ev, size uintptr) uintptr { return ioc(2, 'E', 0x20+ev, size) }

// KeyBits is a bitmap of every key code, as EVIOCGKEY fills it.
type KeyBits [maxKey/8 + 1]byte

// Down reports whether key code k is held.
func (b *KeyBits) Down(k int) bool { return bit(b[:], k) }

// KeyState reads which keys are held on the device behind fd. The kernel
// tracks this per device, not per reader, so it stays accurate while another
// process (the compositor) holds an exclusive EVIOCGRAB, and it takes no
// events away from anyone.
func KeyState(fd int, b *KeyBits) error {
	return ioctlPtr(fd, ioc(2, 'E', 0x18, uintptr(len(b))), unsafe.Pointer(&b[0]))
}

func ioctlPtr(fd int, req uintptr, p unsafe.Pointer) error {
	_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(p))
	if e != 0 {
		return e
	}
	return nil
}

func ioctlInt(fd int, req uintptr, v uintptr) error {
	_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, v)
	if e != 0 {
		return e
	}
	return nil
}

// Grab takes (or releases) an exclusive grab on the open file description.
// While grabbed, only reads through this description see events, so ChromeOS
// stops reacting to keys typed into Linux.
func Grab(fd int, on bool) error {
	v := uintptr(0)
	if on {
		v = 1
	}
	return ioctlInt(fd, eviocgrab, v)
}

// Revoke permanently kills the open file description for everyone holding it.
func Revoke(fd int) error { return ioctlInt(fd, eviocrevoke, 0) }

// Caps are a device's capability bitmaps.
type Caps struct {
	ev  [1]byte
	key [maxKey/8 + 1]byte
	sw  [maxSw/8 + 1]byte
}

// ReadCaps queries fd's capabilities.
func ReadCaps(fd int) (*Caps, error) {
	c := &Caps{}
	if err := ioctlPtr(fd, eviocgbit(0, uintptr(len(c.ev))), unsafe.Pointer(&c.ev[0])); err != nil {
		return nil, err
	}
	_ = ioctlPtr(fd, eviocgbit(EvKey, uintptr(len(c.key))), unsafe.Pointer(&c.key[0]))
	_ = ioctlPtr(fd, eviocgbit(EvSw, uintptr(len(c.sw))), unsafe.Pointer(&c.sw[0]))
	return c, nil
}

func bit(b []byte, n int) bool { return n/8 < len(b) && b[n/8]&(1<<(n%8)) != 0 }

// HasEv reports whether the device emits event type t.
func (c *Caps) HasEv(t int) bool { return bit(c.ev[:], t) }

// HasKey reports whether the device can emit key code k.
func (c *Caps) HasKey(k int) bool { return c.HasEv(EvKey) && bit(c.key[:], k) }

// HasSw reports whether the device has switch s.
func (c *Caps) HasSw(s int) bool { return c.HasEv(EvSw) && bit(c.sw[:], s) }

// IsKeyboard: something with letters or a control key.
func (c *Caps) IsKeyboard() bool { return c.HasKey(KeyA) || c.HasKey(KeyLeftCtrl) }

// ShouldGrab decides whether Linux should take a device exclusively while it
// is on screen. Keyboards, mice, touchpads and touchscreens: yes. Lid and
// tablet-mode switches and power buttons: never, or powerd goes blind and
// closing the lid stops suspending the machine.
func (c *Caps) ShouldGrab() bool {
	if c.HasSw(SwLid) {
		return false
	}
	if c.IsKeyboard() || c.HasEv(EvRel) {
		return true
	}
	return c.HasEv(EvAbs) && (c.HasKey(BtnTouch) || c.HasKey(BtnLeft) || c.HasKey(BtnToolFinger))
}

// SlotForKey maps a top-row key to a slot number (1-based), or 0. Newer
// "Vivaldi" Chromebook keyboards send F1..F10; older ones send media keys.
func SlotForKey(code int) int {
	if code >= KeyF1 && code <= KeyF10 {
		return code - KeyF1 + 1
	}
	switch code {
	case KeyBack:
		return 1
	case KeyForward:
		return 2
	case KeyRefresh:
		return 3
	case KeyZoom:
		return 4
	case KeyScale:
		return 5
	case KeyBrightDown:
		return 6
	case KeyBrightUp:
		return 7
	case KeyMute:
		return 8
	case KeyVolumeDown:
		return 9
	case KeyVolumeUp:
		return 10
	}
	return 0
}

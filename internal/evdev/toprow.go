package evdev

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unsafe"
)

// Newer ChromeOS keyboards ("Vivaldi") don't put the same keys in the same
// places: steelix's top row is Back, Refresh, Fullscreen, Overview,
// Brightness-, Brightness+, Mic mute, Mute, Volume-, Volume+, with no Forward
// key, so Refresh is the 2nd key, not the 3rd. The kernel publishes each
// keyboard's real order as function_row_physmap (the scancode of top-row
// key 1, 2, ...) on the keyboard's parent device, the same file Chrome reads.
// Map those scancodes back to key codes and position N means slot N.

var sysClassInput = "/sys/class/input"

// eviocgkeycode reads the key code a scancode produces.
var eviocgkeycode = ioc(2, 'E', 0x04, 8)

// parsePhysmap parses function_row_physmap: hex scancodes, space separated.
func parsePhysmap(s string) []uint32 {
	var out []uint32
	for _, f := range strings.Fields(s) {
		v, err := strconv.ParseUint(f, 16, 32)
		if err != nil {
			return nil
		}
		out = append(out, uint32(v))
	}
	return out
}

// topRowSlots builds key code -> slot from the top row's scancodes.
func topRowSlots(scancodes []uint32, keycode func(uint32) (int, bool)) map[int]int {
	m := map[int]int{}
	for i, sc := range scancodes {
		if i >= 10 {
			break
		}
		if k, ok := keycode(sc); ok && k > 0 {
			if _, dup := m[k]; !dup {
				m[k] = i + 1
			}
		}
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// TopRow returns the slot map for the keyboard open on fd (device node
// path), or nil if it doesn't publish its layout.
func TopRow(fd int, path string) map[int]int {
	b, err := os.ReadFile(filepath.Join(sysClassInput, filepath.Base(path), "device/device/function_row_physmap"))
	if err != nil {
		return nil
	}
	return topRowSlots(parsePhysmap(string(b)), func(sc uint32) (int, bool) {
		v := [2]uint32{sc, 0}
		if ioctlPtr(fd, eviocgkeycode, unsafe.Pointer(&v)) != nil {
			return 0, false
		}
		return int(v[1]), true
	})
}

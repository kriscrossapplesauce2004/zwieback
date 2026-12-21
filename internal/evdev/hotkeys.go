package evdev

import (
	"context"
	"encoding/binary"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Combo tracks Ctrl+Alt+Shift state and reports slot hotkeys.
type Combo struct{ ctrl, alt, shift [2]bool }

// Feed processes one key event and returns a slot if it completes a
// Ctrl+Alt+Shift+<top-row> press.
func (c *Combo) Feed(code int, value int32) int {
	down := value != 0
	switch code {
	case KeyLeftCtrl:
		c.ctrl[0] = down
	case KeyRightCtrl:
		c.ctrl[1] = down
	case KeyLeftAlt:
		c.alt[0] = down
	case KeyRightAlt:
		c.alt[1] = down
	case KeyLeftShift:
		c.shift[0] = down
	case KeyRightShift:
		c.shift[1] = down
	default:
		if value == 1 && (c.ctrl[0] || c.ctrl[1]) && (c.alt[0] || c.alt[1]) && (c.shift[0] || c.shift[1]) {
			return SlotForKey(code)
		}
	}
	return 0
}

// event is struct input_event on 64-bit Linux.
type event struct {
	Sec, Usec int64
	Type      uint16
	Code      uint16
	Value     int32
}

const eventSize = int(unsafe.Sizeof(event{}))

// Listen watches every keyboard for Ctrl+Alt+Shift+<top-row N> and calls fn(N).
// It reads without grabbing, so ChromeOS keeps working normally. While Linux
// is on screen the keyboards are grabbed by the compositor and we see
// nothing, which is fine: there the compositor's own Ctrl+Alt+F<N> handling
// asks our fake logind to switch.
func Listen(ctx context.Context, fn func(slot int), logger *log.Logger) {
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
				watch(ctx, path, fn, logger)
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

func watch(ctx context.Context, path string, fn func(int), logger *log.Logger) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return
	}
	caps, err := ReadCaps(fd)
	if err != nil || !caps.HasKey(KeyLeftCtrl) {
		unix.Close(fd)
		// Not a keyboard. Park until shutdown so we don't rescan it forever.
		<-ctx.Done()
		return
	}
	f := os.NewFile(uintptr(fd), path) // pollable: ctx cancel unblocks via Close
	defer f.Close()
	go func() { <-ctx.Done(); f.Close() }()
	if logger != nil {
		logger.Printf("hotkeys: watching %s", path)
	}
	var combo Combo
	buf := make([]byte, eventSize*64)
	for {
		n, err := f.Read(buf)
		if err != nil {
			return
		}
		for off := 0; off+eventSize <= n; off += eventSize {
			typ := binary.LittleEndian.Uint16(buf[off+16:])
			code := binary.LittleEndian.Uint16(buf[off+18:])
			val := int32(binary.LittleEndian.Uint32(buf[off+20:]))
			if typ != EvKey {
				continue
			}
			if slot := combo.Feed(int(code), val); slot > 0 {
				fn(slot)
			}
		}
	}
}

// Package chromeos talks to ChromeOS system services on the host D-Bus:
// Chrome's DisplayService (who owns the screen) and powerd (idle tracking).
package chromeos

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/kriscrossapplesauce2004/zwieback/internal/host"
)

// Host is a connection to the ChromeOS system bus. A nil conn (not on
// ChromeOS) turns every call into a logged no-op so the rest of zwieback can
// be tested on plain Linux.
type Host struct {
	conn *dbus.Conn
	log  *log.Logger
}

// Connect opens the host system bus.
func Connect(logger *log.Logger) *Host {
	h := &Host{log: logger}
	if !host.IsChromeOS() && os.Getenv("ZWIEBACK_FORCE_CHROMEOS") == "" {
		logger.Printf("chromeos: not running on ChromeOS; display handoff disabled")
		return h
	}
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		logger.Printf("chromeos: system bus: %v; display handoff disabled", err)
		return h
	}
	h.conn = conn
	return h
}

// Available reports whether we can actually talk to ChromeOS.
func (h *Host) Available() bool { return h.conn != nil }

func (h *Host) call(dest, path, method string, args ...interface{}) error {
	if h.conn == nil {
		return fmt.Errorf("no ChromeOS bus")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return h.conn.Object(dest, dbus.ObjectPath(path)).CallWithContext(ctx, method, 0, args...).Err
}

// ownership asks Chrome to release or retake the display. "Release" and
// "Take" are from Chrome's point of view, as in crouton's freon shim.
// Newer Chrome has DisplayService; older builds had LibCrosService.
func (h *Host) ownership(take bool) error {
	verb := "Release"
	if take {
		verb = "Take"
	}
	if h.conn == nil {
		h.log.Printf("chromeos: (skipped) %sOwnership", verb)
		return nil
	}
	err := h.call("org.chromium.DisplayService", "/org/chromium/DisplayService",
		"org.chromium.DisplayServiceInterface."+verb+"Ownership")
	if err == nil {
		h.log.Printf("chromeos: DisplayService.%sOwnership ok", verb)
		return nil
	}
	err2 := h.call("org.chromium.LibCrosService", "/org/chromium/LibCrosService",
		"org.chromium.LibCrosServiceInterface."+verb+"DisplayOwnership")
	if err2 == nil {
		h.log.Printf("chromeos: LibCrosService.%sDisplayOwnership ok", verb)
		return nil
	}
	return fmt.Errorf("chrome refused to %s the display: %v; %v", verb, err, err2)
}

// ReleaseDisplay makes Chrome drop DRM master so Linux can take it.
func (h *Host) ReleaseDisplay() error { return h.ownership(false) }

// TakeDisplay makes Chrome take the screen back.
func (h *Host) TakeDisplay() error { return h.ownership(true) }

// UserActivity tells powerd someone is using the machine. While Linux has the
// keyboard grabbed, Chrome sees no input and would dim, lock and suspend.
func (h *Host) UserActivity() {
	if h.conn == nil {
		return
	}
	if err := h.call("org.chromium.PowerManager", "/org/chromium/PowerManager",
		"org.chromium.PowerManager.HandleUserActivity", int32(0)); err != nil {
		h.log.Printf("chromeos: HandleUserActivity: %v", err)
	}
}

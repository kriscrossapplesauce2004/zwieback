package logind

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/prop"
	"github.com/kriscrossapplesauce2004/zwieback/internal/evdev"
	"golang.org/x/sys/unix"
)

// Session is one login session, i.e. one Wayland session on one slot.
type Session struct {
	m       *Manager
	ID      string
	Slot    int
	UID     uint32
	User    string
	Path    dbus.ObjectPath
	props   *prop.Properties
	active  bool
	leader  uint32
	typ     string
	created time.Time

	controller string // D-Bus unique name that called TakeControl
	devices    map[uint64]*device
	acks       map[uint64]chan struct{}
}

// IsActive reports whether the session currently owns the seat.
func (s *Session) IsActive() bool {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	return s.active
}

type devKind int

const (
	kindOther devKind = iota
	kindDRM
	kindEvdev
)

const (
	drmMajor   = 226
	inputMajor = 13

	drmIoctlSetMaster  = 0x641e // _IO('d', 0x1e)
	drmIoctlDropMaster = 0x641f // _IO('d', 0x1f)
)

// device is a device node we opened on a session's behalf. We keep our own
// reference to the same open file description the compositor got, which is
// how logind can take DRM master away or revoke input behind its back.
type device struct {
	major, minor uint32
	kind         devKind
	path         string
	fd           int // raw fd: os.File.Fd() would flip O_NONBLOCK for both of us
	revoked      bool
	grab         bool
}

func devKey(major, minor uint32) uint64 { return uint64(major)<<32 | uint64(minor) }

func ioctl(fd int, req uintptr) error {
	_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, 0)
	if e != 0 {
		return e
	}
	return nil
}

// devicePath finds the /dev node for a char device via sysfs.
func devicePath(major, minor uint32) (string, error) {
	b, err := os.ReadFile(fmt.Sprintf("/sys/dev/char/%d:%d/uevent", major, minor))
	if err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(l, "DEVNAME="); ok {
				return filepath.Join("/dev", v), nil
			}
		}
	}
	// Fallback: udev's /dev/char symlinks.
	p := fmt.Sprintf("/dev/char/%d:%d", major, minor)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r, nil
	}
	return "", fmt.Errorf("no device node for %d:%d", major, minor)
}

func (m *Manager) openDevice(major, minor uint32) (*device, error) {
	kind := kindOther
	switch major {
	case drmMajor:
		kind = kindDRM
	case inputMajor:
		kind = kindEvdev
	default:
		if !m.AllowAnyDevice {
			return nil, fmt.Errorf("device %d:%d is not a DRM or input device", major, minor)
		}
	}
	path, err := devicePath(major, minor)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFCHR || unix.Major(st.Rdev) != major || unix.Minor(st.Rdev) != minor {
		return nil, fmt.Errorf("%s is not char device %d:%d", path, major, minor)
	}
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	d := &device{major: major, minor: minor, kind: kind, path: path, fd: fd}
	if kind == kindEvdev {
		if caps, err := evdev.ReadCaps(fd); err == nil {
			d.grab = caps.ShouldGrab()
		}
	}
	return d, nil
}

// resume makes the device usable by the session again.
func (d *device) resume() error {
	switch d.kind {
	case kindDRM:
		// Chrome (or frecon) lets go of the display asynchronously after
		// ReleaseOwnership, so the first try can land while it's still
		// master. Give it a moment.
		var err error
		for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if err = ioctl(d.fd, drmIoctlSetMaster); err != unix.EBUSY || time.Now().After(deadline) {
				return err
			}
		}
	case kindEvdev:
		if d.revoked {
			// A revoked fd is dead for good; hand out a fresh one.
			fd, err := unix.Open(d.path, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
			if err != nil {
				return err
			}
			unix.Close(d.fd)
			d.fd = fd
			d.revoked = false
		}
		if d.grab {
			// Keep ChromeOS from also acting on what you type in Linux.
			return evdev.Grab(d.fd, true)
		}
	}
	return nil
}

// pause takes the device away from the session.
func (d *device) pause() {
	switch d.kind {
	case kindDRM:
		_ = ioctl(d.fd, drmIoctlDropMaster)
	case kindEvdev:
		if !d.revoked {
			_ = evdev.Revoke(d.fd) // also ends any grab
			d.revoked = true
		}
	}
}

func (d *device) close() {
	d.pause()
	unix.Close(d.fd)
}

// ---- org.freedesktop.login1.Session ----

type sessionObj struct{ s *Session }

var (
	errNotInControl = dbus.NewError("org.freedesktop.login1.NotInControl", []interface{}{"You are not in control of this session"})
	errTaken        = dbus.NewError("org.freedesktop.login1.DeviceIsTaken", []interface{}{"Device already taken"})
	errNotTaken     = dbus.NewError("org.freedesktop.login1.DeviceNotTaken", []interface{}{"Device not taken"})
)

func (o *sessionObj) TakeControl(sender dbus.Sender, force bool) *dbus.Error {
	s := o.s
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	if s.controller != "" && s.controller != string(sender) && !force {
		return dbus.NewError("org.freedesktop.login1.ControllerTaken", []interface{}{"Session already has a controller"})
	}
	s.controller = string(sender)
	s.m.logf("session %s: controller is %s", s.ID, sender)
	go s.m.watchController(s, string(sender))
	return nil
}

func (o *sessionObj) ReleaseControl(sender dbus.Sender) *dbus.Error {
	s := o.s
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	if s.controller != string(sender) {
		return errNotInControl
	}
	s.releaseAllLocked()
	return nil
}

func (s *Session) releaseAllLocked() {
	for k, d := range s.devices {
		d.close()
		delete(s.devices, k)
	}
	s.controller = ""
}

// watchController drops the session's devices if its controller vanishes
// from the bus (the compositor crashed), like logind does.
func (m *Manager) watchController(s *Session, name string) {
	ch := make(chan *dbus.Signal, 8)
	m.conn.Signal(ch)
	defer m.conn.RemoveSignal(ch)
	rule := fmt.Sprintf("type='signal',sender='org.freedesktop.DBus',interface='org.freedesktop.DBus',member='NameOwnerChanged',arg0='%s'", name)
	if call := m.conn.BusObject().Call("org.freedesktop.DBus.AddMatch", 0, rule); call.Err != nil {
		return
	}
	defer m.conn.BusObject().Call("org.freedesktop.DBus.RemoveMatch", 0, rule)
	for sig := range ch {
		if sig.Name != "org.freedesktop.DBus.NameOwnerChanged" || len(sig.Body) < 3 {
			continue
		}
		if n, _ := sig.Body[0].(string); n != name {
			continue
		}
		if newOwner, _ := sig.Body[2].(string); newOwner == "" {
			m.mu.Lock()
			if s.controller == name {
				m.logf("session %s: controller %s left the bus; releasing devices", s.ID, name)
				s.releaseAllLocked()
			}
			m.mu.Unlock()
			return
		}
	}
}

func (o *sessionObj) TakeDevice(sender dbus.Sender, major, minor uint32) (dbus.UnixFD, bool, *dbus.Error) {
	s := o.s
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	if s.controller != string(sender) {
		return -1, false, errNotInControl
	}
	k := devKey(major, minor)
	if old, ok := s.devices[k]; ok {
		if !old.revoked {
			return -1, false, errTaken
		}
		// libinput re-opening after a pause, before releasing the dead fd.
		unix.Close(old.fd)
		delete(s.devices, k)
	}
	d, err := s.m.openDevice(major, minor)
	if err != nil {
		s.m.logf("session %s: TakeDevice(%d,%d): %v", s.ID, major, minor, err)
		return -1, false, dbus.MakeFailedError(err)
	}
	if s.active {
		if err := d.resume(); err != nil {
			s.m.logf("session %s: activate %s: %v", s.ID, d.path, err)
		}
	} else {
		d.pause()
	}
	s.devices[k] = d
	s.m.logf("session %s: took %s (active=%v grab=%v)", s.ID, d.path, s.active, d.grab)
	return dbus.UnixFD(d.fd), !s.active, nil
}

func (o *sessionObj) ReleaseDevice(sender dbus.Sender, major, minor uint32) *dbus.Error {
	s := o.s
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	if s.controller != string(sender) {
		return errNotInControl
	}
	k := devKey(major, minor)
	d, ok := s.devices[k]
	if !ok {
		return errNotTaken
	}
	d.close()
	delete(s.devices, k)
	if ch, ok := s.acks[k]; ok {
		close(ch)
		delete(s.acks, k)
	}
	return nil
}

func (o *sessionObj) PauseDeviceComplete(sender dbus.Sender, major, minor uint32) *dbus.Error {
	s := o.s
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	if s.controller != string(sender) {
		return errNotInControl
	}
	k := devKey(major, minor)
	if ch, ok := s.acks[k]; ok {
		close(ch)
		delete(s.acks, k)
	}
	return nil
}

func (o *sessionObj) SetType(sender dbus.Sender, typ string) *dbus.Error {
	s := o.s
	s.m.mu.Lock()
	if s.controller != string(sender) {
		s.m.mu.Unlock()
		return errNotInControl
	}
	s.typ = typ
	s.m.writeStateFilesLocked()
	s.m.mu.Unlock()
	setProp(s.props, sessionIface, "Type", typ)
	return nil
}

func (o *sessionObj) Activate() *dbus.Error {
	o.s.m.requestSwitch(o.s.Slot)
	return nil
}

func (o *sessionObj) Lock() *dbus.Error {
	return dbusErr(o.s.m.conn.Emit(o.s.Path, sessionIface+".Lock"))
}

func (o *sessionObj) Unlock() *dbus.Error {
	return dbusErr(o.s.m.conn.Emit(o.s.Path, sessionIface+".Unlock"))
}

func (o *sessionObj) SetIdleHint(idle bool) *dbus.Error {
	setProp(o.s.props, sessionIface, "IdleHint", idle)
	return nil
}

func (o *sessionObj) SetLockedHint(locked bool) *dbus.Error {
	setProp(o.s.props, sessionIface, "LockedHint", locked)
	return nil
}

func (o *sessionObj) Terminate() *dbus.Error {
	return dbus.NewError("org.freedesktop.DBus.Error.NotSupported", []interface{}{"use `zwieback stop`"})
}

func (o *sessionObj) Kill(who string, signal int32) *dbus.Error {
	return o.Terminate()
}

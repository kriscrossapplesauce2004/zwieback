// Package logind is a tiny fake systemd-logind. It implements exactly the
// slice of org.freedesktop.login1 that libseat's logind backend (and so
// Smithay compositors like Denial, sway, etc.) needs to run on a seat:
//
//   - Manager.GetSession / GetSeat / ListSessions / Inhibit
//   - Session.TakeControl / TakeDevice / ReleaseDevice / PauseDeviceComplete
//   - Session.Active (with PropertiesChanged), PauseDevice / ResumeDevice
//   - Seat.SwitchTo, which is how a compositor's Ctrl+Alt+F<n> switches "VTs"
//
// It also writes the /run/systemd/{sessions,seats,users} files that
// libsystemd's sd_session_* functions read directly from disk.
//
// ChromeOS has no kernel VTs, so a real logind (or seatd) cannot switch
// between ChromeOS and Linux. This one can, because switching is whatever
// the VT manager tells it: pause the devices of one session (drop DRM
// master, revoke input), resume another's.
package logind

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"
	"github.com/godbus/dbus/v5/prop"
	"golang.org/x/sys/unix"
)

const (
	busName      = "org.freedesktop.login1"
	managerPath  = dbus.ObjectPath("/org/freedesktop/login1")
	managerIface = "org.freedesktop.login1.Manager"
	sessionIface = "org.freedesktop.login1.Session"
	seatIface    = "org.freedesktop.login1.Seat"
	seatID       = "seat0"
	seatPath     = dbus.ObjectPath("/org/freedesktop/login1/seat/seat0")
)

// ObjRef is a D-Bus (so) pair: an id and its object path.
type ObjRef struct {
	ID   string
	Path dbus.ObjectPath
}

// UserRef is a D-Bus (uo) pair.
type UserRef struct {
	UID  uint32
	Path dbus.ObjectPath
}

// SessionEntry is one row of ListSessions: (susso).
type SessionEntry struct {
	ID   string
	UID  uint32
	User string
	Seat string
	Path dbus.ObjectPath
}

// Manager is the fake logind.
type Manager struct {
	mu       sync.Mutex
	conn     *dbus.Conn
	root     string // chroot root on the host, for /run/systemd files
	sessions map[string]*Session
	active   *Session
	seatProp *prop.Properties
	log      *log.Logger

	// OnSwitch is called (in its own goroutine) when a client asks to switch
	// to a VT/slot, e.g. a compositor handling Ctrl+Alt+F1.
	OnSwitch func(slot int)
	// AllowAnyDevice lets TakeDevice open any char device. Tests only.
	AllowAnyDevice bool
}

// New exports the manager and seat0 on conn and claims org.freedesktop.login1.
func New(conn *dbus.Conn, chrootRoot string, logger *log.Logger) (*Manager, error) {
	m := &Manager{conn: conn, root: chrootRoot, sessions: map[string]*Session{}, log: logger}
	if err := conn.Export(&managerObj{m}, managerPath, managerIface); err != nil {
		return nil, err
	}
	mp, err := prop.Export(conn, managerPath, prop.Map{managerIface: {
		"IdleHint":             {Value: false, Emit: prop.EmitFalse},
		"BlockInhibited":       {Value: "", Emit: prop.EmitFalse},
		"DelayInhibited":       {Value: "", Emit: prop.EmitFalse},
		"InhibitDelayMaxUSec":  {Value: uint64(5_000_000), Emit: prop.EmitFalse},
		"PreparingForSleep":    {Value: false, Emit: prop.EmitFalse},
		"PreparingForShutdown": {Value: false, Emit: prop.EmitFalse},
		"Docked":               {Value: false, Emit: prop.EmitFalse},
		"LidClosed":            {Value: false, Emit: prop.EmitFalse},
		"OnExternalPower":      {Value: true, Emit: prop.EmitFalse},
		"HandleLidSwitch":      {Value: "ignore", Emit: prop.EmitFalse},
		"NAutoVTs":             {Value: uint32(0), Emit: prop.EmitFalse},
	}})
	if err != nil {
		return nil, err
	}
	m.exportIntrospection(managerPath, managerIface, &managerObj{m}, mp,
		[]introspect.Signal{{Name: "SessionNew", Args: []introspect.Arg{{Name: "id", Type: "s"}, {Name: "path", Type: "o"}}},
			{Name: "SessionRemoved", Args: []introspect.Arg{{Name: "id", Type: "s"}, {Name: "path", Type: "o"}}},
			{Name: "PrepareForSleep", Args: []introspect.Arg{{Name: "start", Type: "b"}}}})

	if err := conn.Export(&seatObj{m}, seatPath, seatIface); err != nil {
		return nil, err
	}
	m.seatProp, err = prop.Export(conn, seatPath, prop.Map{seatIface: {
		"Id":            {Value: seatID, Emit: prop.EmitFalse},
		"ActiveSession": {Value: ObjRef{"", "/"}, Emit: prop.EmitTrue},
		"CanGraphical":  {Value: true, Emit: prop.EmitFalse},
		"CanTTY":        {Value: false, Emit: prop.EmitFalse},
		"Sessions":      {Value: []ObjRef{}, Emit: prop.EmitTrue},
		"IdleHint":      {Value: false, Emit: prop.EmitFalse},
	}})
	if err != nil {
		return nil, err
	}
	m.exportIntrospection(seatPath, seatIface, &seatObj{m}, m.seatProp, nil)

	reply, err := conn.RequestName(busName, dbus.NameFlagDoNotQueue)
	if err != nil {
		return nil, fmt.Errorf("request %s: %w", busName, err)
	}
	if reply != dbus.RequestNameReplyPrimaryOwner {
		return nil, fmt.Errorf("%s is already owned on the chroot bus", busName)
	}
	for _, d := range []string{"sessions", "seats", "users"} {
		if err := os.MkdirAll(m.runPath(d), 0o755); err != nil {
			return nil, err
		}
	}
	m.writeStateFiles()
	return m, nil
}

func (m *Manager) exportIntrospection(path dbus.ObjectPath, iface string, obj interface{}, p *prop.Properties, sigs []introspect.Signal) {
	ifaces := []introspect.Interface{
		introspect.IntrospectData,
		prop.IntrospectData,
		{Name: iface, Methods: introspect.Methods(obj), Properties: p.Introspection(iface), Signals: sigs},
	}
	node := &introspect.Node{Name: string(path), Interfaces: ifaces}
	_ = m.conn.Export(introspect.NewIntrospectable(node), path, "org.freedesktop.DBus.Introspectable")
}

func (m *Manager) logf(f string, a ...interface{}) {
	if m.log != nil {
		m.log.Printf("logind: "+f, a...)
	}
}

func (m *Manager) runPath(p ...string) string {
	return filepath.Join(append([]string{m.root, "run/systemd"}, p...)...)
}

// NewSession creates an inactive session for slot (its "VT number").
func (m *Manager) NewSession(slot int, uid uint32, user string) (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := fmt.Sprintf("c%d", slot)
	if _, ok := m.sessions[id]; ok {
		return nil, fmt.Errorf("session %s exists", id)
	}
	s := &Session{
		m: m, ID: id, Slot: slot, UID: uid, User: user,
		Path:    dbus.ObjectPath("/org/freedesktop/login1/session/" + id),
		devices: map[uint64]*device{},
		acks:    map[uint64]chan struct{}{},
		typ:     "wayland",
		created: time.Now(),
	}
	userPath := dbus.ObjectPath(fmt.Sprintf("/org/freedesktop/login1/user/_%d", uid))
	if err := m.conn.Export(&sessionObj{s}, s.Path, sessionIface); err != nil {
		return nil, err
	}
	var err error
	s.props, err = prop.Export(m.conn, s.Path, prop.Map{sessionIface: {
		"Id":                 {Value: id, Emit: prop.EmitFalse},
		"User":               {Value: UserRef{uid, userPath}, Emit: prop.EmitFalse},
		"Name":               {Value: user, Emit: prop.EmitFalse},
		"Timestamp":          {Value: uint64(s.created.UnixMicro()), Emit: prop.EmitFalse},
		"TimestampMonotonic": {Value: uint64(0), Emit: prop.EmitFalse},
		"VTNr":               {Value: uint32(slot), Emit: prop.EmitFalse},
		"Seat":               {Value: ObjRef{seatID, seatPath}, Emit: prop.EmitFalse},
		"TTY":                {Value: "", Emit: prop.EmitFalse},
		"Display":            {Value: "", Emit: prop.EmitFalse},
		"Remote":             {Value: false, Emit: prop.EmitFalse},
		"RemoteHost":         {Value: "", Emit: prop.EmitFalse},
		"RemoteUser":         {Value: "", Emit: prop.EmitFalse},
		"Service":            {Value: "zwieback", Emit: prop.EmitFalse},
		"Desktop":            {Value: "", Emit: prop.EmitFalse},
		"Scope":              {Value: "", Emit: prop.EmitFalse},
		"Leader":             {Value: uint32(0), Emit: prop.EmitTrue},
		"Audit":              {Value: uint32(0), Emit: prop.EmitFalse},
		"Type":               {Value: "wayland", Emit: prop.EmitTrue},
		"Class":              {Value: "user", Emit: prop.EmitFalse},
		"Active":             {Value: false, Emit: prop.EmitTrue},
		"State":              {Value: "online", Emit: prop.EmitTrue},
		"IdleHint":           {Value: false, Emit: prop.EmitTrue},
		"IdleSinceHint":      {Value: uint64(0), Emit: prop.EmitTrue},
		"LockedHint":         {Value: false, Emit: prop.EmitTrue},
		"CanIdle":            {Value: true, Emit: prop.EmitFalse},
		"CanLock":            {Value: true, Emit: prop.EmitFalse},
	}})
	if err != nil {
		m.conn.Export(nil, s.Path, sessionIface)
		return nil, err
	}
	m.exportIntrospection(s.Path, sessionIface, &sessionObj{s}, s.props, []introspect.Signal{
		{Name: "PauseDevice", Args: []introspect.Arg{{Name: "major", Type: "u"}, {Name: "minor", Type: "u"}, {Name: "type", Type: "s"}}},
		{Name: "ResumeDevice", Args: []introspect.Arg{{Name: "major", Type: "u"}, {Name: "minor", Type: "u"}, {Name: "fd", Type: "h"}}},
		{Name: "Lock"}, {Name: "Unlock"},
	})
	m.sessions[id] = s
	m.updateSeatLocked()
	m.writeStateFilesLocked()
	_ = m.conn.Emit(managerPath, managerIface+".SessionNew", id, s.Path)
	m.logf("session %s created for %s (slot %d)", id, user, slot)
	return s, nil
}

// SetLeader records the session's main process.
func (m *Manager) SetLeader(s *Session, pid int) {
	m.mu.Lock()
	s.leader = uint32(pid)
	m.mu.Unlock()
	setProp(s.props, sessionIface, "Leader", uint32(pid))
	m.writeStateFiles()
}

// RemoveSession releases everything the session holds and unexports it.
func (m *Manager) RemoveSession(s *Session) {
	m.mu.Lock()
	for k, d := range s.devices {
		d.close()
		delete(s.devices, k)
	}
	if m.active == s {
		m.active = nil
	}
	delete(m.sessions, s.ID)
	m.updateSeatLocked()
	m.writeStateFilesLocked()
	m.mu.Unlock()
	_ = os.Remove(m.runPath("sessions", s.ID))
	_ = m.conn.Emit(managerPath, managerIface+".SessionRemoved", s.ID, s.Path)
	m.conn.Export(nil, s.Path, sessionIface)
	m.conn.Export(nil, s.Path, "org.freedesktop.DBus.Properties")
	m.conn.Export(nil, s.Path, "org.freedesktop.DBus.Introspectable")
	m.logf("session %s removed", s.ID)
}

// Activate gives the session the seat: DRM master, fresh grabbed input.
// The caller must have deactivated whoever had it (and made ChromeOS let go).
func (m *Manager) Activate(s *Session) {
	m.mu.Lock()
	if m.active != nil && m.active != s {
		m.mu.Unlock()
		m.Deactivate(m.active)
		m.mu.Lock()
	}
	m.active = s
	s.active = true
	keys := sortedKeys(s.devices)
	for _, k := range keys {
		d := s.devices[k]
		if err := d.resume(); err != nil {
			m.logf("resume %s: %v", d.path, err)
			continue
		}
		_ = m.conn.Emit(s.Path, sessionIface+".ResumeDevice", d.major, d.minor, dbus.UnixFD(d.fd))
	}
	m.updateSeatLocked()
	m.writeStateFilesLocked()
	m.mu.Unlock()
	setProp(s.props, sessionIface, "Active", true)
	setProp(s.props, sessionIface, "State", "active")
	m.logf("session %s active", s.ID)
}

// Deactivate takes the seat away: input is revoked immediately ("force"),
// DRM devices get a polite "pause" and up to a second to acknowledge before
// master is dropped regardless.
func (m *Manager) Deactivate(s *Session) {
	m.mu.Lock()
	if !s.active {
		m.mu.Unlock()
		return
	}
	var waits []chan struct{}
	for _, k := range sortedKeys(s.devices) {
		d := s.devices[k]
		if d.kind != kindEvdev {
			ch := make(chan struct{})
			s.acks[k] = ch
			waits = append(waits, ch)
			_ = m.conn.Emit(s.Path, sessionIface+".PauseDevice", d.major, d.minor, "pause")
		} else {
			d.pause()
			_ = m.conn.Emit(s.Path, sessionIface+".PauseDevice", d.major, d.minor, "force")
		}
	}
	m.mu.Unlock()

	// libseat answers PauseDeviceComplete from inside its signal handler, so
	// the lock must be free while we wait.
	deadline := time.After(time.Second)
wait:
	for _, ch := range waits {
		select {
		case <-ch:
		case <-deadline:
			m.logf("session %s: pause not acknowledged in time; forcing", s.ID)
			break wait
		}
	}

	m.mu.Lock()
	for k, d := range s.devices {
		delete(s.acks, k)
		if d.kind != kindEvdev {
			d.pause()
		}
	}
	s.active = false
	if m.active == s {
		m.active = nil
	}
	m.updateSeatLocked()
	m.writeStateFilesLocked()
	m.mu.Unlock()
	setProp(s.props, sessionIface, "Active", false)
	setProp(s.props, sessionIface, "State", "online")
	m.logf("session %s inactive", s.ID)
}

// Active returns the active session, if any.
func (m *Manager) Active() *Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active
}

func (m *Manager) requestSwitch(slot int) {
	if m.OnSwitch != nil {
		go m.OnSwitch(slot)
	}
}

func (m *Manager) sessionByID(id string) (*Session, *dbus.Error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id == "" || id == "auto" || id == "self" {
		if m.active != nil {
			return m.active, nil
		}
		for _, s := range m.sessions {
			return s, nil
		}
	}
	if s, ok := m.sessions[id]; ok {
		return s, nil
	}
	return nil, dbus.NewError("org.freedesktop.login1.NoSuchSession", []interface{}{"No session '" + id + "' known"})
}

func (m *Manager) updateSeatLocked() {
	var refs []ObjRef
	for _, id := range sortedIDs(m.sessions) {
		refs = append(refs, ObjRef{id, m.sessions[id].Path})
	}
	if refs == nil {
		refs = []ObjRef{}
	}
	active := ObjRef{"", "/"}
	if m.active != nil {
		active = ObjRef{m.active.ID, m.active.Path}
	}
	// prop.SetMust emits signals; do it off-lock to avoid re-entrancy.
	go func() {
		setProp(m.seatProp, seatIface, "Sessions", refs)
		setProp(m.seatProp, seatIface, "ActiveSession", active)
	}()
}

func (m *Manager) writeStateFiles() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.writeStateFilesLocked()
}

// writeStateFilesLocked mirrors logind's on-disk state, which libsystemd
// reads directly: sd_session_is_active() and sd_session_get_seat() are what
// libseat checks before it ever talks D-Bus.
func (m *Manager) writeStateFilesLocked() {
	b2i := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	byUID := map[uint32][]*Session{}
	for _, id := range sortedIDs(m.sessions) {
		s := m.sessions[id]
		byUID[s.UID] = append(byUID[s.UID], s)
		state := "online"
		if s.active {
			state = "active"
		}
		content := fmt.Sprintf("# zwieback fake logind\nUID=%d\nUSER=%s\nACTIVE=%d\nIS_DISPLAY=1\nSTATE=%s\nREMOTE=0\nTYPE=%s\nORIGINAL_TYPE=%s\nCLASS=user\nSEAT=%s\nVTNR=%d\nLEADER=%d\nSERVICE=zwieback\nREALTIME=%d\n",
			s.UID, s.User, b2i(s.active), state, s.typ, s.typ, seatID, s.Slot, s.leader, s.created.UnixMicro())
		atomicWrite(m.runPath("sessions", s.ID), content)
	}
	var ids []string
	for _, id := range sortedIDs(m.sessions) {
		ids = append(ids, id)
	}
	seat := "# zwieback fake logind\nIS_SEAT0=1\nCAN_MULTI_SESSION=1\nCAN_TTY=0\nCAN_GRAPHICAL=1\n"
	if m.active != nil {
		seat += fmt.Sprintf("ACTIVE=%s\nACTIVE_UID=%d\n", m.active.ID, m.active.UID)
	}
	seat += "SESSIONS=" + strings.Join(ids, " ") + "\n"
	atomicWrite(m.runPath("seats", seatID), seat)
	for uid, ss := range byUID {
		var sids []string
		display := ss[0].ID
		state := "online"
		for _, s := range ss {
			sids = append(sids, s.ID)
			if s.active {
				display = s.ID
				state = "active"
			}
		}
		atomicWrite(m.runPath("users", fmt.Sprint(uid)), fmt.Sprintf(
			"# zwieback fake logind\nNAME=%s\nSTATE=%s\nRUNTIME=/run/user/%d\nDISPLAY=%s\nSESSIONS=%s\nSEATS=%s\nACTIVE_SESSIONS=%s\n",
			ss[0].User, state, uid, display, strings.Join(sids, " "), seatID, display))
	}
}

// setProp updates a property and emits PropertiesChanged. godbus's SetMust
// panics if emitting fails (e.g. the bus went away during shutdown), which
// would kill the daemon before it unmounts the chroot.
func setProp(p *prop.Properties, iface, name string, v interface{}) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("logind: set %s.%s: %v", iface, name, r)
		}
	}()
	p.SetMust(iface, name, v)
}

func atomicWrite(path, content string) {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err == nil {
		_ = os.Rename(tmp, path)
	}
}

func sortedIDs(m map[string]*Session) []string {
	var ids []string
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func sortedKeys(m map[uint64]*device) []uint64 {
	var ks []uint64
	for k := range m {
		ks = append(ks, k)
	}
	sort.Slice(ks, func(i, j int) bool { return ks[i] < ks[j] })
	return ks
}

// ---- org.freedesktop.login1.Manager ----

type managerObj struct{ m *Manager }

func (o *managerObj) GetSession(id string) (dbus.ObjectPath, *dbus.Error) {
	s, err := o.m.sessionByID(id)
	if err != nil {
		return "", err
	}
	return s.Path, nil
}

func (o *managerObj) GetSessionByPID(pid uint32) (dbus.ObjectPath, *dbus.Error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	// Walk the process tree up to a session leader.
	for p := pid; p > 1; {
		for _, s := range o.m.sessions {
			if s.leader == p {
				return s.Path, nil
			}
		}
		pp, ok := parentPID(p)
		if !ok {
			break
		}
		p = pp
	}
	return "", dbus.NewError("org.freedesktop.login1.NoSessionForPID", []interface{}{fmt.Sprintf("PID %d does not belong to any known session", pid)})
}

func (o *managerObj) GetSeat(id string) (dbus.ObjectPath, *dbus.Error) {
	if id == seatID || id == "" || id == "auto" || id == "self" {
		return seatPath, nil
	}
	return "", dbus.NewError("org.freedesktop.login1.NoSuchSeat", []interface{}{"No seat '" + id + "' known"})
}

func (o *managerObj) GetUser(uid uint32) (dbus.ObjectPath, *dbus.Error) {
	return "", dbus.NewError("org.freedesktop.login1.NoSuchUser", []interface{}{"users are not tracked by zwieback"})
}

func (o *managerObj) ListSessions() ([]SessionEntry, *dbus.Error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	out := []SessionEntry{}
	for _, id := range sortedIDs(o.m.sessions) {
		s := o.m.sessions[id]
		out = append(out, SessionEntry{s.ID, s.UID, s.User, seatID, s.Path})
	}
	return out, nil
}

func (o *managerObj) ListSeats() ([]ObjRef, *dbus.Error) {
	return []ObjRef{{seatID, seatPath}}, nil
}

func (o *managerObj) ActivateSession(id string) *dbus.Error {
	s, err := o.m.sessionByID(id)
	if err != nil {
		return err
	}
	o.m.requestSwitch(s.Slot)
	return nil
}

func (o *managerObj) ActivateSessionOnSeat(id, seat string) *dbus.Error {
	return o.ActivateSession(id)
}

func (o *managerObj) LockSession(id string) *dbus.Error {
	s, err := o.m.sessionByID(id)
	if err != nil {
		return err
	}
	return dbusErr(o.m.conn.Emit(s.Path, sessionIface+".Lock"))
}

func (o *managerObj) UnlockSession(id string) *dbus.Error {
	s, err := o.m.sessionByID(id)
	if err != nil {
		return err
	}
	return dbusErr(o.m.conn.Emit(s.Path, sessionIface+".Unlock"))
}

// Inhibit hands out an inhibitor fd. ChromeOS's powerd owns power policy;
// we accept the lock so callers are happy and drop it when they close it.
func (o *managerObj) Inhibit(what, who, why, mode string) (dbus.UnixFD, *dbus.Error) {
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		return -1, dbusErr(err)
	}
	go func() {
		// Keep the write end long enough for the reply to carry it.
		time.Sleep(5 * time.Second)
		unix.Close(p[1])
		buf := make([]byte, 1)
		for {
			if n, err := unix.Read(p[0], buf); n <= 0 || err != nil {
				break
			}
		}
		unix.Close(p[0])
	}()
	return dbus.UnixFD(p[1]), nil
}

func (o *managerObj) CanSuspend() (string, *dbus.Error)     { return "na", nil }
func (o *managerObj) CanHibernate() (string, *dbus.Error)   { return "na", nil }
func (o *managerObj) CanPowerOff() (string, *dbus.Error)    { return "na", nil }
func (o *managerObj) CanReboot() (string, *dbus.Error)      { return "na", nil }
func (o *managerObj) CanHybridSleep() (string, *dbus.Error) { return "na", nil }

// ---- org.freedesktop.login1.Seat ----

type seatObj struct{ m *Manager }

func (o *seatObj) SwitchTo(vt uint32) *dbus.Error {
	o.m.logf("SwitchTo(%d) requested", vt)
	o.m.requestSwitch(int(vt))
	return nil
}

func (o *seatObj) SwitchToNext() *dbus.Error     { return o.step(+1) }
func (o *seatObj) SwitchToPrevious() *dbus.Error { return o.step(-1) }

func (o *seatObj) step(dir int) *dbus.Error {
	o.m.mu.Lock()
	cur := 1
	if o.m.active != nil {
		cur = o.m.active.Slot
	}
	slots := []int{1}
	for _, s := range o.m.sessions {
		slots = append(slots, s.Slot)
	}
	o.m.mu.Unlock()
	sort.Ints(slots)
	for i, s := range slots {
		if s == cur {
			o.m.requestSwitch(slots[(i+dir+len(slots))%len(slots)])
			return nil
		}
	}
	return nil
}

func (o *seatObj) ActivateSession(id string) *dbus.Error {
	return (&managerObj{o.m}).ActivateSession(id)
}

func dbusErr(err error) *dbus.Error {
	if err == nil {
		return nil
	}
	return dbus.MakeFailedError(err)
}

func parentPID(pid uint32) (uint32, bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, false
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, false
	}
	var state string
	var ppid uint32
	if _, err := fmt.Sscanf(s[i+1:], " %s %d", &state, &ppid); err != nil {
		return 0, false
	}
	return ppid, true
}

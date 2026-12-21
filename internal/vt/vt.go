// Package vt fakes virtual terminals on a machine that has none. Slot 1 is
// ChromeOS; slots 2 and up each hold one Wayland session. Switching between
// slots moves DRM master and input between Chrome and our fake-logind
// sessions.
package vt

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/kriscrossapplesauce2004/zwieback/internal/chromeos"
	"github.com/kriscrossapplesauce2004/zwieback/internal/ctl"
	"github.com/kriscrossapplesauce2004/zwieback/internal/logind"
)

// ChromeOS is the slot ChromeOS lives in.
const ChromeOS = 1

// MaxSlot is the highest slot (one per top-row key).
const MaxSlot = 10

// Launch starts a session's process. It must return a started command.
type Launch func(slot int, s *logind.Session) (*exec.Cmd, error)

type slot struct {
	n    int
	sess *logind.Session
	cmd  *exec.Cmd
	argv []string
	user string
	done chan struct{}
}

// Manager owns the slot table and does the switching.
type Manager struct {
	mu     sync.Mutex
	active int
	slots  map[int]*slot
	lg     *logind.Manager
	cros   *chromeos.Host
	log    *log.Logger
	stopKA context.CancelFunc
}

// New creates the manager and hooks logind's SwitchTo requests into it.
func New(lg *logind.Manager, cros *chromeos.Host, logger *log.Logger) *Manager {
	m := &Manager{active: ChromeOS, slots: map[int]*slot{}, lg: lg, cros: cros, log: logger}
	lg.OnSwitch = func(n int) {
		if err := m.Switch(n); err != nil {
			logger.Printf("vt: switch to %d: %v", n, err)
		}
	}
	return m
}

// Active returns the slot on screen.
func (m *Manager) Active() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active
}

// Slots describes running sessions.
func (m *Manager) Slots() []ctl.SlotInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []ctl.SlotInfo
	for _, s := range m.slots {
		pid := 0
		if s.cmd.Process != nil {
			pid = s.cmd.Process.Pid
		}
		out = append(out, ctl.SlotInfo{Slot: s.n, User: s.user, PID: pid, Argv: s.argv})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slot < out[j].Slot })
	return out
}

// Switch puts slot n on screen.
func (m *Manager) Switch(n int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.switchLocked(n)
}

func (m *Manager) switchLocked(n int) error {
	if n == m.active {
		return nil
	}
	if n < ChromeOS || n > MaxSlot {
		return fmt.Errorf("no slot %d (1 = ChromeOS, 2-%d = Linux)", n, MaxSlot)
	}
	target := m.slots[n]
	if n != ChromeOS && target == nil {
		return fmt.Errorf("nothing running in slot %d (start one: zwieback start -s %d)", n, n)
	}
	m.log.Printf("vt: switching %d -> %d", m.active, n)
	// Let go of the current owner first: only one DRM master at a time.
	if m.active == ChromeOS {
		if err := m.cros.ReleaseDisplay(); err != nil {
			return err
		}
	} else if cur := m.slots[m.active]; cur != nil {
		m.lg.Deactivate(cur.sess)
	}
	if n == ChromeOS {
		m.keepAwake(false)
		if err := m.cros.TakeDisplay(); err != nil {
			m.log.Printf("vt: %v", err)
		}
	} else {
		m.lg.Activate(target.sess)
		m.keepAwake(true)
	}
	m.active = n
	return nil
}

// keepAwake pings powerd while Linux is on screen, since Chrome can't see
// your typing then. Lid-close still suspends: the lid switch is never
// grabbed.
func (m *Manager) keepAwake(on bool) {
	if m.stopKA != nil {
		m.stopKA()
		m.stopKA = nil
	}
	if !on || !m.cros.Available() {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.stopKA = cancel
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		m.cros.UserActivity()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				m.cros.UserActivity()
			}
		}
	}()
}

// Start creates a session in slot n (0 = first free) and launches it. With
// switchTo it is put on screen before its process starts, so the compositor
// finds an active session and can take DRM master right away.
func (m *Manager) Start(n int, uid uint32, user string, argv []string, switchTo bool, launch Launch) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n == 0 {
		for i := 2; i <= MaxSlot; i++ {
			if m.slots[i] == nil {
				n = i
				break
			}
		}
		if n == 0 {
			return 0, errors.New("all slots are busy")
		}
	}
	if n <= ChromeOS || n > MaxSlot {
		return 0, fmt.Errorf("slot must be 2-%d (1 is ChromeOS)", MaxSlot)
	}
	if m.slots[n] != nil {
		return 0, fmt.Errorf("slot %d is already running %v", n, m.slots[n].argv)
	}
	sess, err := m.lg.NewSession(n, uid, user)
	if err != nil {
		return 0, err
	}
	prev := m.active
	if switchTo {
		// Inline switchLocked, minus the "slot must exist" check.
		if prev == ChromeOS {
			if err := m.cros.ReleaseDisplay(); err != nil {
				m.lg.RemoveSession(sess)
				return 0, err
			}
		} else if cur := m.slots[prev]; cur != nil {
			m.lg.Deactivate(cur.sess)
		}
		m.lg.Activate(sess)
		m.keepAwake(true)
		m.active = n
	}
	cmd, err := launch(n, sess)
	if err != nil {
		m.lg.RemoveSession(sess)
		if m.active == n {
			m.active = 0 // nothing owns the seat right now
			if prev != ChromeOS && m.slots[prev] != nil {
				m.lg.Activate(m.slots[prev].sess)
				m.active = prev
			} else {
				m.keepAwake(false)
				_ = m.cros.TakeDisplay()
				m.active = ChromeOS
			}
		}
		return 0, err
	}
	m.lg.SetLeader(sess, cmd.Process.Pid)
	s := &slot{n: n, sess: sess, cmd: cmd, argv: argv, user: user, done: make(chan struct{})}
	m.slots[n] = s
	go m.reap(s)
	m.log.Printf("vt: slot %d started %v as %s (pid %d)", n, argv, user, cmd.Process.Pid)
	return n, nil
}

func (m *Manager) reap(s *slot) {
	err := s.cmd.Wait()
	m.log.Printf("vt: slot %d exited: %v", s.n, err)
	m.mu.Lock()
	defer m.mu.Unlock()
	// Kill stragglers left in the session's process group.
	_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGTERM)
	wasActive := m.active == s.n
	delete(m.slots, s.n)
	m.lg.RemoveSession(s.sess) // closes our fds: DRM master is gone
	if wasActive {
		m.keepAwake(false)
		if err := m.cros.TakeDisplay(); err != nil {
			m.log.Printf("vt: %v", err)
		}
		m.active = ChromeOS
	}
	close(s.done)
}

// Stop terminates the session in slot n.
func (m *Manager) Stop(n int, grace time.Duration) error {
	m.mu.Lock()
	s := m.slots[n]
	m.mu.Unlock()
	if s == nil {
		return fmt.Errorf("nothing running in slot %d", n)
	}
	pg := -s.cmd.Process.Pid
	_ = syscall.Kill(pg, syscall.SIGTERM)
	select {
	case <-s.done:
		return nil
	case <-time.After(grace):
	}
	_ = syscall.Kill(pg, syscall.SIGKILL)
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		return fmt.Errorf("slot %d did not exit", n)
	}
	return nil
}

// StopAll returns to ChromeOS and stops every session.
func (m *Manager) StopAll(grace time.Duration) {
	if err := m.Switch(ChromeOS); err != nil {
		m.log.Printf("vt: %v", err)
	}
	m.mu.Lock()
	var ns []int
	for n := range m.slots {
		ns = append(ns, n)
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, n := range ns {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if err := m.Stop(n, grace); err != nil {
				m.log.Printf("vt: %v", err)
			}
		}(n)
	}
	wg.Wait()
}

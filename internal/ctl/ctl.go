// Package ctl is the wire protocol between the zwieback CLI and daemon: one
// JSON request and one JSON response per connection over a unix socket.
package ctl

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/kriscrossapplesauce2004/zwieback/internal/paths"
)

// Request is sent by the CLI.
type Request struct {
	Cmd    string   `json:"cmd"` // start, switch, stop, status, shutdown
	Slot   int      `json:"slot,omitempty"`
	Argv   []string `json:"argv,omitempty"`
	User   string   `json:"user,omitempty"`
	Switch bool     `json:"switch,omitempty"` // start: switch to it once running
}

// Response is sent by the daemon.
type Response struct {
	OK     bool    `json:"ok"`
	Error  string  `json:"error,omitempty"`
	Slot   int     `json:"slot,omitempty"`
	Status *Status `json:"status,omitempty"`
}

// Status describes the daemon's state.
// Version is this binary's version, set by main. The daemon reports it so a
// newer CLI can tell when the running daemon is stale.
var Version = "dev"

type Status struct {
	Version string     `json:"version,omitempty"`
	Chroot  string     `json:"chroot"`
	Active  int        `json:"active"`
	Slots   []SlotInfo `json:"slots"`
	GPU     string     `json:"gpu"`
	Host    string     `json:"host"`
}

// SlotInfo describes one running session.
type SlotInfo struct {
	Slot int      `json:"slot"`
	User string   `json:"user"`
	PID  int      `json:"pid"`
	Argv []string `json:"argv"`
}

// SocketPath returns the control socket path, which differs inside a chroot.
func SocketPath() string {
	if _, err := os.Stat(paths.Socket); err == nil {
		return paths.Socket
	}
	inChroot := paths.ChrootSocketDir + "/zwieback.sock"
	if _, err := os.Stat(inChroot); err == nil {
		return inChroot
	}
	return paths.Socket
}

// Call sends req to the daemon.
func Call(req Request, timeout time.Duration) (*Response, error) {
	c, err := net.DialTimeout("unix", SocketPath(), 2*time.Second)
	if err != nil {
		return nil, fmt.Errorf("zwieback daemon not running (%w)", err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(timeout))
	if err := json.NewEncoder(c).Encode(req); err != nil {
		return nil, err
	}
	var resp Response
	if err := json.NewDecoder(c).Decode(&resp); err != nil {
		return nil, fmt.Errorf("daemon reply: %w", err)
	}
	if !resp.OK {
		return &resp, fmt.Errorf("%s", resp.Error)
	}
	return &resp, nil
}

// DaemonRunning reports whether a daemon answers on the socket.
func DaemonRunning() bool {
	_, err := Call(Request{Cmd: "status"}, 2*time.Second)
	return err == nil
}

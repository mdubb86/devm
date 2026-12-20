// Package helper is the daemon-side client for the devm root
// helper (cmd/devm-helper).
//
// The helper runs as root, provisions lo0 aliases at boot, and serves
// bind requests over a UDS. Clients call BindTCP with an IP in the
// identity's pool (see identity.Config.PoolStart/PoolEnd) and a port;
// the helper binds the socket and returns the FD via SCM_RIGHTS. This
// lets the user-mode devm daemon bind low ports (:22, :80, :443) on
// per-project loopback IPs without holding root itself.
package helper

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/mdubb86/devm/internal/helper/helperwire"
	"github.com/mdubb86/devm/internal/identity"
)

// Client dials one specific helper UDS. Constructed per-identity
// (NewClient(cfg)) so a prod daemon dials the prod helper socket and
// an e2e daemon dials the e2e helper socket — never the other's.
type Client struct {
	socketPath string
}

// NewClient builds a Client bound to cfg's helper socket
// (cfg.HelperSocketPath).
func NewClient(cfg identity.Config) *Client {
	return &Client{socketPath: cfg.HelperSocketPath}
}

// addrInUseError is BindTCP's error when another socket already holds
// ip:port: it reads as the helper's own message and matches
// syscall.EADDRINUSE under errors.Is.
type addrInUseError struct{ msg string }

func (e *addrInUseError) Error() string { return "helper: " + e.msg }

func (e *addrInUseError) Is(target error) bool { return target == syscall.EADDRINUSE }

// TCPInUse reports whether another socket holds ip:port: it asks the
// helper to bind it, the same bind a softnet makes for the address,
// and closes the socket again when the bind succeeds. Any failure
// other than the address being in use is returned as an error.
func (c *Client) TCPInUse(ip string, port int) (bool, error) {
	ln, err := c.BindTCP(ip, port)
	if errors.Is(err, syscall.EADDRINUSE) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if err := ln.Close(); err != nil {
		return false, fmt.Errorf("close the probe socket on %s:%d: %w", ip, port, err)
	}
	return false, nil
}

// BindTCP requests the helper to bind a TCP listening socket on
// ip:port and returns it as a net.Listener. ip must be in the
// identity's pool (see identity.Config.PoolStart/PoolEnd).
func (c *Client) BindTCP(ip string, port int) (net.Listener, error) {
	refuseInstalledHelperInTests(c.socketPath)
	return bindTCPViaSock(c.socketPath, ip, port)
}

// refuseInstalledHelperInTests panics when a test binary is about to ask
// an installed root helper (prod's or the e2e slot's) for a bind: a
// unit test that forgot its mock would otherwise make root bind a live
// pool IP's port, racing a real project's softnet for it. A panic, not
// an error, because callers log and carry on past bind errors.
func refuseInstalledHelperInTests(socketPath string) {
	if !testing.Testing() {
		return
	}
	if socketPath == identity.Prod.HelperSocketPath || socketPath == identity.E2E.HelperSocketPath {
		panic(fmt.Sprintf("helper: a unit test dialed the installed root helper at %s; point cfg.HelperSocketPath at a mock helper or stub the caller", socketPath))
	}
}

// bindTCPViaSock is the seam BindTCP uses in tests to point at a mock
// helper socket.
func bindTCPViaSock(sockPath, ip string, port int) (net.Listener, error) {
	uc, err := net.Dial("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("dial helper: %w", err)
	}
	defer uc.Close()
	unixConn := uc.(*net.UnixConn)

	req, _ := json.Marshal(helperwire.Request{Op: "bind", IP: ip, Port: port, Proto: "tcp"})
	// The helper reads requests with bufio.ReadBytes('\n'); without the
	// trailing newline it blocks forever waiting for a delimiter.
	if _, err := unixConn.Write(append(req, '\n')); err != nil {
		return nil, fmt.Errorf("write request: %w", err)
	}

	buf := make([]byte, 4096)
	oob := make([]byte, 4096)
	n, oobn, _, _, err := unixConn.ReadMsgUnix(buf, oob)
	if err != nil {
		return nil, fmt.Errorf("read reply: %w", err)
	}

	var resp helperwire.Reply
	if err := json.Unmarshal(buf[:n], &resp); err != nil {
		return nil, fmt.Errorf("decode reply: %w", err)
	}
	if resp.InUse {
		return nil, &addrInUseError{msg: resp.Error}
	}
	if !resp.OK {
		return nil, fmt.Errorf("helper: %s", resp.Error)
	}

	msgs, err := syscall.ParseSocketControlMessage(oob[:oobn])
	if err != nil || len(msgs) == 0 {
		return nil, fmt.Errorf("parse SCM: %w", err)
	}
	fds, err := syscall.ParseUnixRights(&msgs[0])
	if err != nil || len(fds) == 0 {
		return nil, fmt.Errorf("parse FDs: %w", err)
	}
	f := os.NewFile(uintptr(fds[0]), fmt.Sprintf("helper:%s:%d", ip, port))
	ln, err := net.FileListener(f)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("file listener: %w", err)
	}
	// net.FileListener dup'd the FD; close ours.
	f.Close()
	return ln, nil
}

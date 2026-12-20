package helper

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// shortTempDir returns a fresh temp directory whose path does not embed
// the test name. t.TempDir() nests under a directory named for the
// calling test, and this package's longer test names push UDS socket
// paths past macOS's ~104-byte UNIX_PATH_MAX (sockaddr_un.sun_path),
// causing "bind: invalid argument". os.MkdirTemp keeps the path short.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "helper")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// mockHelper starts a UDS listener that mimics the helper:
// reads one JSON request, binds a real TCP socket on the requested
// address, sends back the FD via SCM_RIGHTS.
func mockHelper(t *testing.T) string {
	t.Helper()
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "helper.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		uc := conn.(*net.UnixConn)
		buf := make([]byte, 4096)
		n, _ := uc.Read(buf)
		var req struct {
			Op   string `json:"op"`
			IP   string `json:"ip"`
			Port int    `json:"port"`
		}
		_ = json.Unmarshal(buf[:n], &req)
		// Bind a real TCP socket for the test; use port 0 to get an
		// ephemeral one — the test doesn't verify the exact port, only
		// that we get a working listener back.
		fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
		require.NoError(t, err)
		addr := &syscall.SockaddrInet4{Port: 0}
		copy(addr.Addr[:], []byte{127, 0, 0, 1})
		require.NoError(t, syscall.Bind(fd, addr))
		require.NoError(t, syscall.Listen(fd, 8))
		resp := []byte(`{"ok":true}`)
		oob := syscall.UnixRights(fd)
		_, _, _ = uc.WriteMsgUnix(resp, oob, nil)
		// Wait for the client to close the unix socket before closing
		// our fd copy. On macOS, closing the sender's fd before the
		// client's recvmsg has consumed the SCM_RIGHTS message leaves
		// the dup'd fd in a broken state where its first Accept returns
		// a connection whose Read sees EOF with no data. Reading-to-EOF
		// here (returns when the client closes) serializes the close.
		_, _ = uc.Read(make([]byte, 1))
		syscall.Close(fd)
	}()
	t.Cleanup(func() {
		ln.Close()
		os.Remove(sock)
	})
	return sock
}

// mockHelperNewlineDelimited is a copy of mockHelper whose read side uses
// bufio.NewReader(uc).ReadBytes('\n'), matching the real helper's
// protocol (cmd/devm-helper reads with br.ReadBytes('\n')). This
// proves the client terminates its request with a newline as the real
// helper requires.
func mockHelperNewlineDelimited(t *testing.T) string {
	t.Helper()
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "helper.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		uc := conn.(*net.UnixConn)
		line, err := bufio.NewReader(uc).ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct {
			Op   string `json:"op"`
			IP   string `json:"ip"`
			Port int    `json:"port"`
		}
		_ = json.Unmarshal(line, &req)
		fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
		require.NoError(t, err)
		addr := &syscall.SockaddrInet4{Port: 0}
		copy(addr.Addr[:], []byte{127, 0, 0, 1})
		require.NoError(t, syscall.Bind(fd, addr))
		require.NoError(t, syscall.Listen(fd, 8))
		resp := []byte(`{"ok":true}`)
		oob := syscall.UnixRights(fd)
		_, _, _ = uc.WriteMsgUnix(resp, oob, nil)
		// Serialize the close with the client's recvmsg — see the
		// comment in mockHelper for the macOS SCM_RIGHTS race details.
		_, _ = uc.Read(make([]byte, 1))
		syscall.Close(fd)
	}()
	t.Cleanup(func() {
		ln.Close()
		os.Remove(sock)
	})
	return sock
}

func TestBindTCPViaSock_ReturnsWorkingListener(t *testing.T) {
	sock := mockHelper(t)
	ln, err := bindTCPViaSock(sock, "127.0.0.1", 0)
	require.NoError(t, err)
	defer ln.Close()

	addr := ln.Addr().(*net.TCPAddr)
	assert.NotZero(t, addr.Port, "expected ephemeral port assigned")

	// Sanity check: accept a real connection through the FD-passed listener.
	go func() {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write([]byte("ok"))
		// CloseWrite (not Close) so the server-side Read below is
		// guaranteed to see "ok" before the FIN. Plain Close raced
		// occasionally on macOS: the peer's Read returned 0/EOF
		// before the 2 bytes were delivered.
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	c, err := ln.Accept()
	require.NoError(t, err)
	defer c.Close()
	buf := make([]byte, 2)
	_, err = io.ReadFull(c, buf)
	require.NoError(t, err, "reading 'ok' from accepted conn")
	assert.Equal(t, "ok", string(buf))
}

// TestBindTCPViaSock_NewlineDelimitedHelper_ReturnsWorkingListener proves
// bindTCPViaSock terminates its request with '\n', matching the real
// helper's bufio.ReadBytes('\n') read loop. Without the trailing
// newline this test hangs until the helper's read times out/blocks.
func TestBindTCPViaSock_NewlineDelimitedHelper_ReturnsWorkingListener(t *testing.T) {
	sock := mockHelperNewlineDelimited(t)
	ln, err := bindTCPViaSock(sock, "127.0.0.1", 0)
	require.NoError(t, err)
	defer ln.Close()

	addr := ln.Addr().(*net.TCPAddr)
	assert.NotZero(t, addr.Port, "expected ephemeral port assigned")

	go func() {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write([]byte("ok"))
		// CloseWrite (not Close) so the server-side Read below is
		// guaranteed to see "ok" before the FIN. Plain Close raced
		// occasionally on macOS: the peer's Read returned 0/EOF
		// before the 2 bytes were delivered.
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	c, err := ln.Accept()
	require.NoError(t, err)
	defer c.Close()
	buf := make([]byte, 2)
	_, err = io.ReadFull(c, buf)
	require.NoError(t, err, "reading 'ok' from accepted conn")
	assert.Equal(t, "ok", string(buf))
}

func TestBindTCPViaSock_HelperErrorSurfaces(t *testing.T) {
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "helper.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// Read the client's request before writing the reply. The real
		// helper reads first; a mock that writes+closes immediately can
		// close the socket before the client's write lands, and the
		// client then surfaces "broken pipe" on write rather than the
		// intended error string in the reply.
		_, _ = bufio.NewReader(conn).ReadBytes('\n')
		_, _ = conn.Write([]byte(`{"ok":false,"error":"ip not in devm pool"}`))
	}()
	defer ln.Close()
	defer os.Remove(sock)

	_, err = bindTCPViaSock(sock, "10.0.0.1", 80)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not in devm pool")
}

// replyingHelper is a helper socket that reads one request and answers
// with reply, passing no FD.
func replyingHelper(t *testing.T, reply string) string {
	t.Helper()
	sock := filepath.Join(shortTempDir(t), "helper.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = bufio.NewReader(conn).ReadBytes('\n')
		_, _ = conn.Write([]byte(reply))
	}()
	t.Cleanup(func() {
		ln.Close()
		os.Remove(sock)
	})
	return sock
}

func TestTCPInUse_AddressHeldIsInUse(t *testing.T) {
	c := &Client{socketPath: replyingHelper(t, `{"ok":false,"error":"bind 127.42.0.21:22: address already in use","in_use":true}`)}
	inUse, err := c.TCPInUse("127.42.0.21", 22)
	require.NoError(t, err)
	assert.True(t, inUse)
}

func TestTCPInUse_BindSucceedsIsFree(t *testing.T) {
	c := &Client{socketPath: mockHelper(t)}
	inUse, err := c.TCPInUse("127.42.0.21", 22)
	require.NoError(t, err)
	assert.False(t, inUse)
}

// Any other failure is an error, never a free address.
func TestTCPInUse_OtherFailureIsAnError(t *testing.T) {
	c := &Client{socketPath: replyingHelper(t, `{"ok":false,"error":"bind 127.42.0.21:22: permission denied"}`)}
	_, err := c.TCPInUse("127.42.0.21", 22)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "permission denied")

	c = &Client{socketPath: filepath.Join(shortTempDir(t), "absent.sock")}
	_, err = c.TCPInUse("127.42.0.21", 22)
	require.Error(t, err)
}

// A unit test that reaches an installed root helper fails before
// anything is dialed.
func TestBindTCP_RefusesTheInstalledHelpersInTests(t *testing.T) {
	for _, cfg := range []identity.Config{identity.Prod, identity.E2E} {
		assert.PanicsWithValue(t,
			"helper: a unit test dialed the installed root helper at "+cfg.HelperSocketPath+"; point cfg.HelperSocketPath at a mock helper or stub the caller",
			func() { _, _ = NewClient(cfg).BindTCP("127.42.0.21", 22) })
	}
}

// BindTCP's in-use error reads as the helper's message, once, and is
// syscall.EADDRINUSE.
func TestBindTCP_InUseErrorReadsOnce(t *testing.T) {
	sock := replyingHelper(t, `{"ok":false,"error":"bind 127.42.0.21:22: address already in use","in_use":true}`)
	_, err := bindTCPViaSock(sock, "127.42.0.21", 22)
	require.Error(t, err)
	assert.Equal(t, "helper: bind 127.42.0.21:22: address already in use", err.Error())
	assert.ErrorIs(t, err, syscall.EADDRINUSE)
}

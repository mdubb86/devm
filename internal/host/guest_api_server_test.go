package host

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serveGuestAPITest serves h with the guest API's server and the given
// timeouts on a loopback listener, and returns its address.
func serveGuestAPITest(t *testing.T, h http.Handler, timeouts guestAPITimeouts) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := newGuestAPIServer(context.Background(), h, timeouts)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String()
}

// closedWithin reports whether the server closes conn within d.
func closedWithin(t *testing.T, conn net.Conn, d time.Duration) bool {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(d)))
	_, err := io.Copy(io.Discard, conn)
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		return false
	}
	return true
}

var shortGuestAPITimeouts = guestAPITimeouts{read: 300 * time.Millisecond, write: 300 * time.Millisecond, idle: 300 * time.Millisecond}

// A guest that sends a request slowly, or never finishes it, does not
// keep a connection and its handler goroutine.
func TestGuestAPIServer_DropsASlowRequest(t *testing.T) {
	addr := serveGuestAPITest(t, http.NotFoundHandler(), shortGuestAPITimeouts)
	for name, partial := range map[string]string{
		"header": "POST /propose HTTP/1.1\r\nHost: x\r\n",
		"body":   "POST /propose HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n{",
	} {
		t.Run(name, func(t *testing.T) {
			conn, err := net.Dial("tcp", addr)
			require.NoError(t, err)
			defer conn.Close()
			_, err = conn.Write([]byte(partial))
			require.NoError(t, err)
			assert.True(t, closedWithin(t, conn, 5*time.Second), "the server closes a request that never completes")
		})
	}
}

// A guest that never reads its response does not hold the handler: the
// write fails at the write deadline and the handler returns.
func TestGuestAPIServer_EndsAWriteTheGuestDoesNotRead(t *testing.T) {
	done := make(chan error, 1)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, 1<<20)
		var err error
		for i := 0; i < 256 && err == nil; i++ {
			_, err = w.Write(chunk)
		}
		done <- err
	})
	addr := serveGuestAPITest(t, h, shortGuestAPITimeouts)
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write([]byte("GET /recipes/asset/get HTTP/1.1\r\nHost: x\r\n\r\n"))
	require.NoError(t, err)

	select {
	case err := <-done:
		assert.Error(t, err, "the write to a guest that does not read fails")
	case <-time.After(10 * time.Second):
		t.Fatal("the handler is still writing to a guest that does not read")
	}
}

// An idle keep-alive connection is closed.
func TestGuestAPIServer_ClosesAnIdleConnection(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") })
	addr := serveGuestAPITest(t, h, shortGuestAPITimeouts)
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write([]byte("GET /pop HTTP/1.1\r\nHost: x\r\n\r\n"))
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	assert.True(t, closedWithin(t, conn, 5*time.Second), "the server closes an idle connection")
}

// A handler that works longer than every timeout (a snapshot the guest
// asked for) still answers: the timeouts bound the guest's reading and
// writing, not the host's work.
func TestGuestAPIServer_ALongRequestStillAnswers(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(1500 * time.Millisecond):
		case <-r.Context().Done():
			http.Error(w, "cancelled", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, strings.Repeat("x", 64<<10))
	})
	addr := serveGuestAPITest(t, h, shortGuestAPITimeouts)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Post("http://"+addr+"/snapshot/create", "application/json", strings.NewReader("{}"))
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Len(t, body, 64<<10)
}

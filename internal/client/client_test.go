package client

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeDaemon serves h on a fresh unix socket, standing in for the
// daemon, and returns a Client for it.
func fakeDaemon(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "client-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return NewWithSocket(sock)
}

// healthyDaemon answers /health and /version as a running daemon of
// version test-version does.
func healthyDaemon(t *testing.T) *Client {
	t.Helper()
	return fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
		case "/version":
			_, _ = w.Write([]byte(`{"version":"test-version","commit":"c","date":"d"}`))
		default:
			http.NotFound(w, r)
		}
	})
}

func TestClient_Health_ReturnsNoErrorWhenServerReachable(t *testing.T) {
	require.NoError(t, healthyDaemon(t).Health(context.Background()))
}

func TestClient_BuildInfo_ReturnsServerBuild(t *testing.T) {
	b, err := healthyDaemon(t).BuildInfo(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "test-version", b.Version)
	assert.Equal(t, "c", b.Commit)
	assert.Equal(t, "d", b.Date)
}

func TestClient_Available_TrueWhenServerUp(t *testing.T) {
	assert.True(t, healthyDaemon(t).Available(context.Background()))
}

func TestClient_Available_FalseWhenNoServer(t *testing.T) {
	dir := t.TempDir()
	c := NewWithSocket(filepath.Join(dir, "nonexistent.sock"))
	assert.False(t, c.Available(context.Background()))
}

// A call to a socket that does not exist says the daemon is not
// running, and nothing of the dial.
func TestClient_DaemonDown_NoSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "devm.sock")
	_, err := NewWithSocket(sock).ProjectsBusy(context.Background())
	var down *DaemonDownError
	require.ErrorAs(t, err, &down)
	assert.Equal(t, "the devm daemon is not running (nothing answers on "+sock+"); start it with `devm service start`", err.Error())
}

// A socket left behind with nothing listening on it is the daemon not
// running too.
func TestClient_DaemonDown_NothingListening(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sapi-down-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	require.NoError(t, err)
	ln.SetUnlinkOnClose(false)
	require.NoError(t, ln.Close())
	require.FileExists(t, sock)

	_, err = NewWithSocket(sock).ProjectsBusy(context.Background())
	var down *DaemonDownError
	require.ErrorAs(t, err, &down)
	assert.Equal(t, "the devm daemon is not running (nothing answers on "+sock+"); start it with `devm service start`", err.Error())
}

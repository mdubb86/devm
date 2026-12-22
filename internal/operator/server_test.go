package operator

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/wire"
)

// newTestServer returns a Server bound to a temp socket plus a cleanup func.
// Uses /tmp directly to stay within macOS's 104-byte sun_path limit.
func newTestServer(t *testing.T) (*Server, func()) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sapi-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s.sock")
	srv := NewServer(socket, wire.Build{Version: "test-version"}, nil)

	ln, err := srv.Listen()
	require.NoError(t, err)
	return srv, srv.ServeForTest(t, ln)
}

func dialSocket(t *testing.T, socket string) *http.Client {
	t.Helper()
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socket)
			},
		},
		Timeout: 2 * time.Second,
	}
}

func TestServer_HealthReturns200(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()

	c := dialSocket(t, srv.socketPath)
	resp, err := c.Get("http://localhost/health")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 200, resp.StatusCode)
}

func TestServer_VersionReturnsBuildVersion(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()

	c := dialSocket(t, srv.socketPath)
	resp, err := c.Get("http://localhost/version")
	require.NoError(t, err)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	assert.Equal(t, 200, resp.StatusCode)
	assert.Contains(t, string(body), "test-version")
}

func TestServer_SocketIs0600(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()

	info, err := os.Stat(srv.socketPath)
	require.NoError(t, err)
	// On macOS the perms after chmod are 0600.
	assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
}

// TestServerRoutes_AreTheOneList pins every route the CLI socket
// serves: NewServer registers exactly these, and each one is served.
func TestServerRoutes_AreTheOneList(t *testing.T) {
	srv := NewServer(filepath.Join(t.TempDir(), "s.sock"), wire.Build{}, nil)
	want := []string{
		"/env/ssh-auth-sock",
		"/handshake",
		"/health",
		"/project/approve",
		"/project/approve/review",
		"/project/attach",
		"/project/busy",
		"/project/denials",
		"/project/egress-status",
		"/project/passthrough/approve",
		"/project/passthrough/close",
		"/project/passthrough/deny",
		"/project/passthrough/open",
		"/project/passthrough/pending",
		"/project/propose",
		"/project/reconcile",
		"/project/resolve",
		"/project/run",
		"/project/secret/delete",
		"/project/secret/get",
		"/project/secret/list",
		"/project/secret/set",
		"/project/snapshot/clear",
		"/project/snapshot/create",
		"/project/snapshot/list",
		"/project/snapshot/prune",
		"/project/snapshot/restore",
		"/project/snapshot/show",
		"/project/start",
		"/project/start/cancel",
		"/project/status",
		"/project/stop",
		"/project/stop/cancel",
		"/project/stop/preview",
		"/project/validate",
		"/project/vm-status",
		"/project/volumes",
		"/project/volumes/rm",
		"/purge",
		"/purge/plan",
		"/recipes/asset/get",
		"/recipes/asset/ls",
		"/recipes/get",
		"/recipes/list",
		"/recipes/search",
		"/recipes/status",
		"/recipes/sync",
		"/routes",
		"/status/all",
		"/version",
	}
	got := append([]string(nil), srv.patterns...)
	sort.Strings(got)
	assert.Equal(t, want, got)
	for _, p := range want {
		_, matched := srv.mux.Handler(httptest.NewRequest(http.MethodGet, p, nil))
		assert.Equal(t, p, matched, "%s is not served", p)
	}
}

// TestServer_ListenAcceptsConnectsBeforeServing pins the readiness
// contract tests and callers rely on: once Listen returns, a connect
// succeeds even before the server serves. Waiting for the socket file
// instead races bind against listen and gets ECONNREFUSED under load.
func TestServer_ListenAcceptsConnectsBeforeServing(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sapi-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	srv := NewServer(filepath.Join(dir, "s.sock"), wire.Build{}, nil)

	ln, err := srv.Listen()
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })

	conn, err := net.Dial("unix", filepath.Join(dir, "s.sock"))
	require.NoError(t, err)
	conn.Close()
}

// serve with no grace returns only once the requests in flight at
// shutdown have finished: a caller that tears down what handlers use
// (a test's HOME) after it returns must not pull it from under a
// handler still running.
func TestServer_ServeWithNoGraceWaitsForRequestsInFlight(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sapi-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s.sock")
	srv := NewServer(socket, wire.Build{}, nil)
	started, release := make(chan struct{}), make(chan struct{})
	srv.mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusOK)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := srv.Listen()
	require.NoError(t, err)
	served := make(chan error, 1)
	go func() { served <- srv.serve(ctx, ln, nil) }()
	go func() {
		resp, err := dialSocket(t, socket).Get("http://localhost/slow")
		if err == nil {
			resp.Body.Close()
		}
	}()
	<-started

	cancel()
	select {
	case <-served:
		t.Fatal("serve returned while a request was still being handled")
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return once the request finished")
	}
}

// fakeT is the part of a test ServeForTest uses, recording what it
// reports instead of failing the real test.
type fakeT struct {
	mu       sync.Mutex
	cleanups []func()
	errs     []string
}

func (f *fakeT) Helper() {}

func (f *fakeT) Cleanup(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleanups = append(f.cleanups, fn)
}

func (f *fakeT) Errorf(format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs = append(f.errs, fmt.Sprintf(format, args...))
}

// end runs the registered cleanups, last first, as a test's end does.
func (f *fakeT) end() {
	for i := len(f.cleanups) - 1; i >= 0; i-- {
		f.cleanups[i]()
	}
}

// serveSlow serves srv for ft with a /slow handler that runs for d, and
// returns once the handler has started, with a flag set when it ends.
func serveSlow(t *testing.T, ft *fakeT, d time.Duration) (*Server, *atomic.Bool) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sapi-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	srv := NewServer(filepath.Join(dir, "s.sock"), wire.Build{}, nil)
	started := make(chan struct{})
	var finished atomic.Bool
	srv.mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		close(started)
		time.Sleep(d)
		finished.Store(true)
	})
	ln, err := srv.Listen()
	require.NoError(t, err)
	srv.ServeForTest(ft, ln)
	go func() {
		resp, err := (&http.Client{Transport: dialSocket(t, srv.socketPath).Transport}).Get("http://localhost/slow")
		if err == nil {
			resp.Body.Close()
		}
	}()
	<-started
	return srv, &finished
}

// A test server waits, at the test's end, for a handler that finishes
// within TestHandlerWait, so it never outlives the test (and the HOME
// the test set).
func TestServeForTest_WaitsForAHandlerThatFinishesInTime(t *testing.T) {
	ft := &fakeT{}
	_, finished := serveSlow(t, ft, time.Second)
	ft.end()
	assert.True(t, finished.Load(), "the test ended while a handler was still running")
	assert.Empty(t, ft.errs)
}

// A handler still running TestHandlerWait after the test's end fails
// the test, naming the handler, and does not hang the package.
func TestServeForTest_FailsTheTestNamingAHandlerStillRunning(t *testing.T) {
	ft := &fakeT{}
	serveSlow(t, ft, TestHandlerWait+2*time.Second)
	start := time.Now()
	ft.end()
	assert.Less(t, time.Since(start), TestHandlerWait+time.Second, "the test's end waited out the handler")
	require.Len(t, ft.errs, 1)
	assert.Contains(t, ft.errs[0], "/slow")
}

// The daemon's server waits ShutdownGrace for the requests in flight,
// then logs each one it abandons.
func TestServer_ListenAndServeLogsARequestItAbandonsAtTheGrace(t *testing.T) {
	errs := captureDaemonErrors(t)
	dir, err := os.MkdirTemp("/tmp", "sapi-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	srv := NewServer(filepath.Join(dir, "s.sock"), wire.Build{}, nil)
	started, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	srv.mux.HandleFunc("/stuck", func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	})
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- srv.listenAndServe(ctx) }()
	go func() {
		// listenAndServe binds the socket itself: retry until it accepts.
		for {
			resp, err := dialSocket(t, srv.socketPath).Get("http://localhost/stuck")
			if err == nil {
				resp.Body.Close()
				return
			}
			select {
			case <-started:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	<-started

	cancel()
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(ShutdownGrace + 5*time.Second):
		t.Fatal("listenAndServe did not return at the grace")
	}
	assert.Contains(t, errs.String(), "requests still running")
	assert.Contains(t, errs.String(), "/stuck")
}

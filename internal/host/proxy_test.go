package host

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/devmca"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/wire"
)

// setGuestOriginListenersForTest stashes a guest-origin listener pair
// directly into perProj, standing in for what StartGuestOriginListeners
// used to do via the now-inlined recordGuestOriginListeners. White-box
// (package host) so it can reach perProj/mu directly — tests use
// it to construct partial/pre-existing perProj states StartGuestOriginListeners
// itself wouldn't leave behind on a fresh call.
func setGuestOriginListenersForTest(p *ProxyServer, projectID string, httpLn, httpsLn net.Listener, httpSrv, httpsSrv *http.Server, httpPort, httpsPort int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pl := p.perProj[projectID]
	pl.guestHTTP = httpLn
	pl.guestHTTPS = httpsLn
	pl.guestHTTPSrv = httpSrv
	pl.guestHTTPSSrv = httpsSrv
	pl.guestHTTPPort = httpPort
	pl.guestHTTPSPort = httpsPort
	p.perProj[projectID] = pl
}

// TestStartGuestOriginListeners_ConcurrentCallsBindOnce pins that
// concurrent StartGuestOriginListeners calls for one project bind one
// pair. It binds real ephemeral loopback listeners, so a racing caller
// that binds its own pair returns its own (different) port numbers:
// concurrent callers returning more than one distinct port pair is the
// signal that more than one pair was actually bound.
func TestStartGuestOriginListeners_ConcurrentCallsBindOnce(t *testing.T) {
	_, guestCA := newTestCAs(t, identity.Prod)
	proxy := NewProxyServer(identity.Prod, route.New(identity.Prod.TLD), guestCA)
	t.Cleanup(func() { proxy.StopProjectListeners("proj-y") })

	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := make(map[string]int)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			httpPort, httpsPort, err := proxy.StartGuestOriginListeners("proj-y", "127.0.0.1")
			require.NoError(t, err)
			mu.Lock()
			seen[fmt.Sprintf("%d/%d", httpPort, httpsPort)]++
			mu.Unlock()
		}()
	}
	wg.Wait()

	assert.Len(t, seen, 1,
		"concurrent StartGuestOriginListeners must all observe the same bound pair, got %v", seen)
}

// TestStopProjectListeners_ClosesGuestListenerWithoutServer covers F10:
// perProj stores the guest-origin pair's raw net.Listeners alongside
// their *http.Servers. When a listener is recorded but no server ever
// was (the partial-failure shape this guards against — a listener
// bound successfully but its *http.Server goroutine never got
// recorded), StopProjectListeners must close the raw listener directly
// instead of leaking its fd.
func TestStopProjectListeners_ClosesGuestListenerWithoutServer(t *testing.T) {
	_, guestCA := newTestCAs(t, identity.Prod)
	proxy := NewProxyServer(identity.Prod, route.New(identity.Prod.TLD), guestCA)

	httpLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	httpsLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	// No *http.Server for either — simulates the fallback path.
	setGuestOriginListenersForTest(proxy, "p1", httpLn, httpsLn, nil, nil, 0, 0)

	proxy.StopProjectListeners("p1")

	_, err = net.Listen("tcp", httpLn.Addr().String())
	assert.NoError(t, err, "guest-origin HTTP listener must be closed by StopProjectListeners")
	_, err = net.Listen("tcp", httpsLn.Addr().String())
	assert.NoError(t, err, "guest-origin HTTPS listener must be closed by StopProjectListeners")
}

// TestStartGuestOriginListeners_IdempotentOnRetry pins the task-5
// review's Important fix: a retried startVM (e.g. after a CLI
// timeout) must not rebind a fresh guest-origin pair over a live one —
// that would orphan the previous *http.Server goroutines and fds,
// since nothing else ever closes a pair no longer reachable through
// perProj.
func TestStartGuestOriginListeners_IdempotentOnRetry(t *testing.T) {
	_, guestCA := newTestCAs(t, identity.Prod)
	proxy := NewProxyServer(identity.Prod, route.New(identity.Prod.TLD), guestCA)
	t.Cleanup(func() { proxy.StopProjectListeners("p1") })

	httpPort1, httpsPort1, err := proxy.StartGuestOriginListeners("p1", "127.0.0.1")
	require.NoError(t, err)
	require.NotZero(t, httpPort1)
	require.NotZero(t, httpsPort1)

	httpPort2, httpsPort2, err := proxy.StartGuestOriginListeners("p1", "127.0.0.1")
	require.NoError(t, err)
	assert.Equal(t, httpPort1, httpPort2, "retry must return the already-bound port, not rebind fresh")
	assert.Equal(t, httpsPort1, httpsPort2, "retry must return the already-bound port, not rebind fresh")
}

// TestStopProjectListeners_ClearsRebindStatus proves a torn-down
// project's rebind history doesn't leak forever in rebindStatus —
// otherwise a later /status read could report a stale RebindOK for a
// project that no longer exists (carried-Minor from Task 1's review).
func TestStopProjectListeners_ClearsRebindStatus(t *testing.T) {
	_, guestCA := newTestCAs(t, identity.Prod)
	proxy := NewProxyServer(identity.Prod, route.New(identity.Prod.TLD), guestCA)

	proxy.RecordRebindStatus("p1", wire.RebindStatus{State: wire.RebindOK, Attempts: 1})
	_, ok := proxy.RebindStatus("p1")
	require.True(t, ok, "sanity: rebind status must be recorded before StopProjectListeners")

	proxy.StopProjectListeners("p1")

	_, ok = proxy.RebindStatus("p1")
	assert.False(t, ok, "StopProjectListeners must clear the recorded rebind status")
}

// TestStopProjectListeners_ClearsRebindStatus_WithLiveListeners covers
// the populated-perProj case the empty-perProj test above doesn't
// reach: a project that actually bound listeners must have both its
// listeners torn down AND its rebind status cleared by
// StopProjectListeners, and a second StopProjectListeners call must be
// a safe no-op (idempotent, no panic).
func TestStopProjectListeners_ClearsRebindStatus_WithLiveListeners(t *testing.T) {
	_, guestCA := newTestCAs(t, identity.Prod)
	proxy := NewProxyServer(identity.Prod, route.New(identity.Prod.TLD), guestCA)

	_, _, err := proxy.StartGuestOriginListeners("p1", "127.0.0.1")
	require.NoError(t, err)

	proxy.RecordRebindStatus("p1", wire.RebindStatus{State: wire.RebindOK, Attempts: 1})
	_, ok := proxy.RebindStatus("p1")
	require.True(t, ok, "sanity: rebind status must be recorded before StopProjectListeners")

	proxy.StopProjectListeners("p1")

	_, ok = proxy.RebindStatus("p1")
	assert.False(t, ok, "StopProjectListeners must clear the recorded rebind status even when listeners existed")

	_, ok = proxy.takeProjectListeners("p1")
	assert.False(t, ok, "StopProjectListeners must have torn down the live listeners")

	assert.NotPanics(t, func() { proxy.StopProjectListeners("p1") },
		"StopProjectListeners must be idempotent-safe on an already-stopped project")
}

// TestStopProjectListeners_PreservesBindLockMutex pins that StopProjectListeners
// does NOT delete the project's entry from bindLocks — the mutex is the
// rendezvous that serializes Start* calls for THIS project, and dropping
// it while a slow Start* still holds it lets the next Start* create a
// fresh mutex, defeating the mutual exclusion that Task 1's fix put in
// place. Concrete regression: a Stop between a rebind goroutine's slow
// StartGuestOriginListeners and a user's startVM would leave both
// binding the guest-origin pair in parallel. Test asserts pointer
// identity so a re-added delete is caught even without racing.
func TestStopProjectListeners_PreservesBindLockMutex(t *testing.T) {
	_, guestCA := newTestCAs(t, identity.Prod)
	proxy := NewProxyServer(identity.Prod, route.New(identity.Prod.TLD), guestCA)

	unlock := proxy.lockProjectBind("p1")
	unlock()

	proxy.bindLocksMu.Lock()
	before := proxy.bindLocks["p1"]
	proxy.bindLocksMu.Unlock()
	require.NotNil(t, before, "sanity: lockProjectBind should have inserted p1's mutex")

	proxy.StopProjectListeners("p1")

	proxy.bindLocksMu.Lock()
	after := proxy.bindLocks["p1"]
	proxy.bindLocksMu.Unlock()
	assert.Same(t, before, after,
		"StopProjectListeners must preserve the per-project bind mutex: dropping it lets a concurrent Start* create a fresh mutex and stop excluding an in-flight Start* — the exact leak Task 1 closed")
}

func TestProxyServer_StartLANListener_BindsAndServes(t *testing.T) {
	proxy := NewProxyServer(identity.Prod, route.New(identity.Prod.TLD), nil)
	// Ephemeral port to avoid collisions in test env.
	port := freeTCPPort(t)
	require.NoError(t, proxy.StartLANListener(context.Background(), port))
	t.Cleanup(func() { proxy.StopLANListener() })

	// Second call is a no-op.
	require.NoError(t, proxy.StartLANListener(context.Background(), port))

	// Actually bound?
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 500*time.Millisecond)
	require.NoError(t, err, "LAN listener should be reachable")
	conn.Close()
}

func TestProxyServer_StopLANListener_ReleasesPort(t *testing.T) {
	proxy := NewProxyServer(identity.Prod, route.New(identity.Prod.TLD), nil)
	port := freeTCPPort(t)
	require.NoError(t, proxy.StartLANListener(context.Background(), port))
	proxy.StopLANListener()

	// After Stop the port should be reusable — but on Linux the closed
	// socket lingers briefly in TIME_WAIT. Retry the rebind for up to
	// a couple seconds. macOS releases immediately; Linux takes ~1s
	// under the CI runner's TCP stack. Failing this assertion after
	// the retry window means Stop genuinely leaked the listener.
	deadline := time.Now().Add(3 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			ln.Close()
			return
		}
		lastErr = err
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("port %d not released after Stop within 3s: %v", port, lastErr)
}

func TestProxyServer_ServeLAN_ReturnsNoRouteFor502(t *testing.T) {
	routes := route.New(identity.Prod.TLD)
	proxy := NewProxyServer(identity.Prod, routes, nil)
	port := freeTCPPort(t)
	require.NoError(t, proxy.StartLANListener(context.Background(), port))
	t.Cleanup(func() { proxy.StopLANListener() })

	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", port))
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

// newTestCAs builds a browser CA and a guest CA whose files live under
// a throwaway HOME, then puts the test's own HOME back so tests that
// pointed HOME somewhere for other state keep reading it.
func newTestCAs(t *testing.T, cfg identity.Config) (browser, guest *devmca.CA) {
	t.Helper()
	prevHome, hadHome := os.LookupEnv("HOME")
	t.Setenv("HOME", t.TempDir())
	browser, err := devmca.LoadOrGenerateBrowser(cfg)
	require.NoError(t, err)
	guest, err = devmca.LoadOrGenerateGuest(cfg)
	require.NoError(t, err)
	if hadHome {
		require.NoError(t, os.Setenv("HOME", prevHome))
	} else {
		require.NoError(t, os.Unsetenv("HOME"))
	}
	return browser, guest
}

// tlsLeafIssuer handshakes with addr as a client offering sni, verifies
// the served chain against root, and returns the leaf's issuer CN.
func tlsLeafIssuer(t *testing.T, addr, sni string, root *devmca.CA) (string, error) {
	t.Helper()
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(root.RootPEM()))
	conn, err := tls.Dial("tcp", addr, &tls.Config{ServerName: sni, RootCAs: pool})
	if err != nil {
		return "", err
	}
	defer conn.Close()
	return conn.ConnectionState().PeerCertificates[0].Issuer.CommonName, nil
}

// TestProxyServer_GuestOriginSignsWithTheGuestCA pins the CA the
// guest-origin listener signs with: the guest CA, the only root a
// guest trusts, never the browser CA the Mac keychain trusts.
func TestProxyServer_GuestOriginSignsWithTheGuestCA(t *testing.T) {
	cfg := identity.Prod
	browserCA, guestCA := newTestCAs(t, cfg)

	proxy := NewProxyServer(cfg, route.New(cfg.TLD), guestCA)
	_, guestHTTPSPort, err := proxy.StartGuestOriginListeners("projA", "127.0.0.1")
	require.NoError(t, err)
	t.Cleanup(func() { proxy.StopProjectListeners("projA") })

	guestAddr := fmt.Sprintf("127.0.0.1:%d", guestHTTPSPort)
	sni := "app.projA." + cfg.TLD
	var unknownRoot x509.UnknownAuthorityError

	issuer, err := tlsLeafIssuer(t, guestAddr, sni, guestCA)
	require.NoError(t, err, "guest-origin leaf must chain to the guest root")
	assert.Equal(t, cfg.GuestCACommonName(), issuer)
	_, err = tlsLeafIssuer(t, guestAddr, sni, browserCA)
	assert.ErrorAs(t, err, &unknownRoot, "guest-origin leaf must not chain to the browser root")
}

// StopAll, run at shutdown, closes every listener of every project,
// the ssh-jump pair included.
func TestStopAll_ClosesEveryListener(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "stopall"
	cfg := identity.Prod
	_, guestCA := newTestCAs(t, cfg)
	proxy := NewProxyServer(cfg, route.New(cfg.TLD), guestCA)
	_, _, err := proxy.StartGuestOriginListeners(project, "127.0.0.1")
	require.NoError(t, err)
	_, _, err = proxy.StartSSHJumpListeners(project, cfg.RuntimeDir(), nil)
	require.NoError(t, err)
	open := openProjectListeners(t, proxy, project)
	require.Len(t, open, 4, "every host listener kind is bound before StopAll")

	proxy.StopAll()

	assertListenersClosed(t, open)
}

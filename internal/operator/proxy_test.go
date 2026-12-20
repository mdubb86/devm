package operator

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/devmca"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/porttest"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/wire"
)

// fakeBinder stands in for the privileged helper: every BindTCP binds
// 127.0.0.1:0, whatever ip and port were asked for, and remembers the
// listener under "ip:port" so a test can dial what the proxy serves.
type fakeBinder struct {
	mu        sync.Mutex
	calls     int
	binds     int
	failsLeft int
	failErr   error
	byAddr    map[string]net.Listener
	// called, when set, receives once per BindTCP call, before it
	// returns.
	called chan struct{}
}

func newFakeBinder() *fakeBinder {
	return &fakeBinder{byAddr: map[string]net.Listener{}}
}

func (b *fakeBinder) BindTCP(ip string, port int) (net.Listener, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls++
	if b.called != nil {
		b.called <- struct{}{}
	}
	if b.failsLeft > 0 {
		b.failsLeft--
		return nil, b.failErr
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	b.binds++
	b.byAddr[fmt.Sprintf("%s:%d", ip, port)] = ln
	return ln, nil
}

func (b *fakeBinder) callCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

func (b *fakeBinder) bindCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.binds
}

// addr is the real address behind the listener bound for ip:port.
func (b *fakeBinder) addr(t *testing.T, ip string, port int) string {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	ln, ok := b.byAddr[fmt.Sprintf("%s:%d", ip, port)]
	require.True(t, ok, "nothing bound for %s:%d", ip, port)
	return ln.Addr().String()
}

func newTestOperatorProxy(t *testing.T, routes *route.Routes, binder listenerBinder) *operatorProxy {
	t.Helper()
	browserCA, _ := newTestCAs(t, identity.Prod)
	p := newOperatorProxy(browserCA, binder, func() *route.Routes { return routes })
	t.Cleanup(p.stopAll)
	return p
}

func getVia(t *testing.T, addr, host string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/", nil)
	require.NoError(t, err)
	req.Host = host
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

func TestOperatorProxy_EnsureServesTheProjectsRoutes(t *testing.T) {
	backPort, cleanup := startBackend(t, "p's backend")
	defer cleanup()
	routes := route.New(identity.Prod.TLD)
	require.NoError(t, routes.Apply("p", []route.Route{
		{Hostname: "app.p.test", BackendHost: "127.0.0.1", BackendPort: backPort, Project: "p"},
	}))
	binder := newFakeBinder()
	p := newTestOperatorProxy(t, routes, binder)

	require.NoError(t, p.ensure("p", "127.42.0.60"))

	status, body := getVia(t, binder.addr(t, "127.42.0.60", 80), "app.p.test")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "p's backend", body)
	ip, ok := p.bound("p")
	assert.True(t, ok)
	assert.Equal(t, "127.42.0.60", ip)
}

func TestOperatorProxy_RouteOfAnotherProjectIsNotServed(t *testing.T) {
	backPort, cleanup := startBackend(t, "q's backend")
	defer cleanup()
	routes := route.New(identity.Prod.TLD)
	require.NoError(t, routes.Apply("q", []route.Route{
		{Hostname: "app.q.test", BackendHost: "127.0.0.1", BackendPort: backPort, Project: "q"},
	}))
	binder := newFakeBinder()
	p := newTestOperatorProxy(t, routes, binder)

	require.NoError(t, p.ensure("p", "127.42.0.60"))

	status, body := getVia(t, binder.addr(t, "127.42.0.60", 80), "app.q.test")
	assert.Equal(t, http.StatusBadGateway, status)
	assert.Contains(t, body, "devm: no route configured for app.q.test")
	assert.NotContains(t, body, "q's backend")
}

func TestOperatorProxy_EnsureIsIdempotent(t *testing.T) {
	binder := newFakeBinder()
	p := newTestOperatorProxy(t, route.New(identity.Prod.TLD), binder)

	require.NoError(t, p.ensure("p", "127.42.0.60"))
	require.NoError(t, p.ensure("p", "127.42.0.60"))

	assert.Equal(t, 2, binder.bindCount())
}

func TestOperatorProxy_EnsureOnANewIPClosesTheOld(t *testing.T) {
	binder := newFakeBinder()
	p := newTestOperatorProxy(t, route.New(identity.Prod.TLD), binder)

	require.NoError(t, p.ensure("p", "127.42.0.60"))
	oldHTTP := binder.addr(t, "127.42.0.60", 80)
	oldHTTPS := binder.addr(t, "127.42.0.60", 443)

	require.NoError(t, p.ensure("p", "127.42.0.61"))

	for _, addr := range []string{oldHTTP, oldHTTPS} {
		_, err := net.DialTimeout("tcp", addr, time.Second)
		assert.Error(t, err, "old listener %s still accepts", addr)
	}
	assert.Equal(t, 4, binder.bindCount())
	ip, ok := p.bound("p")
	assert.True(t, ok)
	assert.Equal(t, "127.42.0.61", ip)
}

func TestOperatorProxy_ConcurrentEnsureBindsOnce(t *testing.T) {
	binder := newFakeBinder()
	p := newTestOperatorProxy(t, route.New(identity.Prod.TLD), binder)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, p.ensure("p", "127.42.0.60"))
		}()
	}
	wg.Wait()

	assert.Equal(t, 2, binder.bindCount())
}

func TestOperatorProxy_CloseThenEnsureRebinds(t *testing.T) {
	binder := newFakeBinder()
	p := newTestOperatorProxy(t, route.New(identity.Prod.TLD), binder)

	require.NoError(t, p.ensure("p", "127.42.0.60"))
	first := binder.addr(t, "127.42.0.60", 80)
	p.close("p")

	_, ok := p.bound("p")
	assert.False(t, ok)
	_, err := net.DialTimeout("tcp", first, time.Second)
	assert.Error(t, err, "closed listener still accepts")

	require.NoError(t, p.ensure("p", "127.42.0.60"))
	assert.Equal(t, 4, binder.bindCount())
	status, body := getVia(t, binder.addr(t, "127.42.0.60", 80), "nothing.p.test")
	assert.Equal(t, http.StatusBadGateway, status)
	assert.Contains(t, body, "no route configured for nothing.p.test")
}

func shortenOperatorRebindBackoff(t *testing.T) {
	t.Helper()
	orig := operatorRebindBackoff
	t.Cleanup(func() { operatorRebindBackoff = orig })
	operatorRebindBackoff = []time.Duration{0, time.Millisecond, time.Millisecond}
}

func TestOperatorProxy_RebindRetriesThenRecordsFailed(t *testing.T) {
	shortenOperatorRebindBackoff(t)
	errs := captureDaemonErrors(t)
	binder := newFakeBinder()
	binder.failsLeft = 3
	binder.failErr = errors.New("helper socket refused")
	p := newTestOperatorProxy(t, route.New(identity.Prod.TLD), binder)

	<-p.rebind(context.Background(), "p", "127.42.0.60")

	s, ok := p.rebindStatus("p")
	require.True(t, ok)
	assert.Equal(t, wire.RebindFailed, s.State)
	assert.Equal(t, 3, s.Attempts)
	assert.Contains(t, s.LastError, "helper socket refused")
	assert.Equal(t, 3, binder.callCount(), "one bind attempt per retry")
	assert.Equal(t, 0, binder.bindCount())
	assert.Contains(t, errs.String(), "helper socket refused")
	_, bound := p.bound("p")
	assert.False(t, bound)
}

// Each project's rebind records carry that project, though rebinds
// start from the operator's lifetime context.
func TestOperatorProxy_RebindRecordsCarryTheProject(t *testing.T) {
	shortenOperatorRebindBackoff(t)
	records := captureRecords(t)
	binder := newFakeBinder()
	binder.failsLeft = 6
	binder.failErr = errors.New("helper socket refused")
	p := newTestOperatorProxy(t, route.New(identity.Prod.TLD), binder)

	<-p.rebind(context.Background(), "alpha", "127.42.0.60")
	<-p.rebind(context.Background(), "beta", "127.42.0.61")

	recs := records()
	assert.Equal(t, []string{"alpha"}, projectsOf(t, recs, "proxy rebind: project alpha FAILED"))
	assert.Equal(t, []string{"beta"}, projectsOf(t, recs, "proxy rebind: project beta FAILED"))
}

// A close during a rebind's backoff ends the rebind: the project's
// address may already be back in the pool, so the rebind must neither
// bind it nor record a status over the one close cleared.
func TestOperatorProxy_CloseDuringRebindEndsIt(t *testing.T) {
	orig := operatorRebindBackoff
	t.Cleanup(func() { operatorRebindBackoff = orig })
	// The close below runs as soon as the first attempt releases the
	// bind lock; the second attempt waits this long first.
	operatorRebindBackoff = []time.Duration{0, 500 * time.Millisecond}
	binder := newFakeBinder()
	binder.failsLeft = 1
	binder.failErr = errors.New("helper not up yet")
	binder.called = make(chan struct{}, 8)
	p := newTestOperatorProxy(t, route.New(identity.Prod.TLD), binder)

	done := make(chan struct{})
	go func() {
		defer close(done)
		<-p.rebind(context.Background(), "p", "127.42.0.60")
	}()
	<-binder.called
	p.close("p")
	<-done

	assert.Equal(t, 1, binder.callCount(), "the rebind bound after close")
	_, bound := p.bound("p")
	assert.False(t, bound)
	_, ok := p.rebindStatus("p")
	assert.False(t, ok, "the rebind recorded a status after close")
}

func TestOperatorProxy_RebindCanceledRecordsFailed(t *testing.T) {
	orig := operatorRebindBackoff
	t.Cleanup(func() { operatorRebindBackoff = orig })
	operatorRebindBackoff = []time.Duration{0, time.Hour}
	captureDaemonErrors(t)
	binder := newFakeBinder()
	binder.failsLeft = 1
	binder.failErr = errors.New("helper not up yet")
	p := newTestOperatorProxy(t, route.New(identity.Prod.TLD), binder)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		<-p.rebind(ctx, "p", "127.42.0.60")
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("rebind did not return on a canceled context")
	}

	s, ok := p.rebindStatus("p")
	require.True(t, ok)
	assert.Equal(t, wire.RebindFailed, s.State)
	assert.Equal(t, 1, s.Attempts)
	assert.Equal(t, "context canceled", s.LastError)
	assert.Equal(t, 1, binder.callCount())
}

func TestOperatorProxy_RebindRecordsOK(t *testing.T) {
	shortenOperatorRebindBackoff(t)
	binder := newFakeBinder()
	binder.failsLeft = 1
	binder.failErr = errors.New("helper not up yet")
	p := newTestOperatorProxy(t, route.New(identity.Prod.TLD), binder)

	<-p.rebind(context.Background(), "p", "127.42.0.60")

	s, ok := p.rebindStatus("p")
	require.True(t, ok)
	assert.Equal(t, wire.RebindOK, s.State)
	assert.Equal(t, 2, s.Attempts)
	ip, bound := p.bound("p")
	assert.True(t, bound)
	assert.Equal(t, "127.42.0.60", ip)

	p.close("p")
	_, ok = p.rebindStatus("p")
	assert.False(t, ok, "close must clear the project's rebind status")
}

func TestOperatorProxy_HTTPSUsesTheBrowserCA(t *testing.T) {
	binder := newFakeBinder()
	browserCA, guestCA := newTestCAs(t, identity.Prod)
	p := newOperatorProxy(browserCA, binder, func() *route.Routes { return route.New(identity.Prod.TLD) })
	t.Cleanup(p.stopAll)

	require.NoError(t, p.ensure("p", "127.42.0.60"))
	addr := binder.addr(t, "127.42.0.60", 443)

	browserPool := x509.NewCertPool()
	require.True(t, browserPool.AppendCertsFromPEM(browserCA.RootPEM()))
	conn, err := tls.Dial("tcp", addr, &tls.Config{ServerName: "p." + identity.Prod.TLD, RootCAs: browserPool})
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	guestPool := x509.NewCertPool()
	require.True(t, guestPool.AppendCertsFromPEM(guestCA.RootPEM()))
	_, err = tls.Dial("tcp", addr, &tls.Config{ServerName: "p." + identity.Prod.TLD, RootCAs: guestPool})
	assert.Error(t, err, "the browser listener must not verify against the guest CA")
}

func TestOperatorProxy_RequestWithoutAProjectIsRefused(t *testing.T) {
	errs := captureDaemonErrors(t)
	p := newTestOperatorProxy(t, route.New(identity.Prod.TLD), newFakeBinder())

	req := httptest.NewRequest(http.MethodGet, "http://app.p.test/", nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Contains(t, rec.Body.String(), "no route configured for app.p.test")
	assert.Contains(t, errs.String(), "listener with no project")
}

// closeHookBinder is a fakeBinder whose listeners call its onClose hook,
// when one is set, with the address they were bound for as they close.
type closeHookBinder struct {
	*fakeBinder
	mu      sync.Mutex
	onClose func(ip string)
}

func newCloseHookBinder() *closeHookBinder {
	return &closeHookBinder{fakeBinder: newFakeBinder()}
}

func (b *closeHookBinder) setOnClose(fn func(ip string)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.onClose = fn
}

func (b *closeHookBinder) BindTCP(ip string, port int) (net.Listener, error) {
	ln, err := b.fakeBinder.BindTCP(ip, port)
	if err != nil {
		return nil, err
	}
	return &hookedListener{Listener: ln, onClose: func() {
		b.mu.Lock()
		fn := b.onClose
		b.mu.Unlock()
		if fn != nil {
			fn(ip)
		}
	}}, nil
}

type hookedListener struct {
	net.Listener
	once    sync.Once
	onClose func()
}

func (l *hookedListener) Close() error {
	l.once.Do(l.onClose)
	return l.Listener.Close()
}

// A start's bind that succeeds replaces the failure an earlier rebind
// recorded: status reads must not report a bound project as unbound.
func TestOperatorProxy_BindNowSuccessReplacesAFailedRebind(t *testing.T) {
	shortenOperatorRebindBackoff(t)
	captureDaemonErrors(t)
	binder := newFakeBinder()
	binder.failsLeft = 3
	binder.failErr = errors.New("helper socket refused")
	p := newTestOperatorProxy(t, route.New(identity.Prod.TLD), binder)
	<-p.rebind(context.Background(), "p", "127.42.0.60")
	s, ok := p.rebindStatus("p")
	require.True(t, ok)
	require.Equal(t, wire.RebindFailed, s.State)

	p.bindNow("start", "p", "127.42.0.60")

	s, ok = p.rebindStatus("p")
	require.True(t, ok)
	assert.Equal(t, wire.RebindOK, s.State)
	_, bound := p.bound("p")
	assert.True(t, bound)
}

// A start's bind that arrives after the daemon stopped the proxy is the
// expected shutdown case: an info line, no daemon error, and no status.
func TestOperatorProxy_BindNowAfterStopAllRecordsNothing(t *testing.T) {
	errs := captureDaemonErrors(t)
	binder := newFakeBinder()
	p := newTestOperatorProxy(t, route.New(identity.Prod.TLD), binder)
	p.stopAll()
	logged := captureLog(t)

	p.bindNow("start", "p", "127.42.0.60")

	_, ok := p.rebindStatus("p")
	assert.False(t, ok, "a bind refused at shutdown recorded a status")
	assert.Empty(t, errs.String())
	assert.Contains(t, logged.String(), "start: p: browser listeners not bound on 127.42.0.60: the browser proxy is stopped")
	assert.Zero(t, binder.callCount())
}

// A close drops a request still in flight rather than waiting for it:
// its callers hold locks the address rule and every start wait on.
func TestOperatorProxy_CloseDoesNotWaitForARequestInFlight(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-release
	}))
	defer backend.Close()
	defer close(release)
	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(backend.URL, "http://"))
	require.NoError(t, err)
	backPort, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	routes := route.New(identity.Prod.TLD)
	require.NoError(t, routes.Apply("p", []route.Route{
		{Hostname: "app.p.test", BackendHost: "127.0.0.1", BackendPort: backPort, Project: "p"},
	}))
	binder := newFakeBinder()
	p := newTestOperatorProxy(t, routes, binder)
	require.NoError(t, p.ensure("p", "127.42.0.60"))
	errs := captureDaemonErrors(t)
	req, err := http.NewRequest(http.MethodGet, "http://"+binder.addr(t, "127.42.0.60", 80)+"/", nil)
	require.NoError(t, err)
	req.Host = "app.p.test"

	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	<-entered

	p.close("p")

	assert.Empty(t, errs.String(), "closing waited on the request in flight")
	_, bound := p.bound("p")
	assert.False(t, bound)
}

// At shutdown stopAll ends a rebind waiting out its backoff for a
// project with nothing bound yet, and the proxy binds nothing after it.
func TestOperatorProxy_StopAllEndsAPendingRebind(t *testing.T) {
	orig := operatorRebindBackoff
	t.Cleanup(func() { operatorRebindBackoff = orig })
	operatorRebindBackoff = []time.Duration{0, 300 * time.Millisecond}
	binder := newFakeBinder()
	binder.failsLeft = 1
	binder.failErr = errors.New("helper not up yet")
	binder.called = make(chan struct{}, 8)
	p := newTestOperatorProxy(t, route.New(identity.Prod.TLD), binder)

	done := p.rebind(context.Background(), "p", "127.42.0.60")
	<-binder.called
	p.stopAll()
	<-done

	assert.Equal(t, 1, binder.callCount(), "the rebind bound after stopAll")
	_, bound := p.bound("p")
	assert.False(t, bound)
	_, pending := p.rebindStatus("p")
	assert.False(t, pending, "stopAll left the rebind's status behind")
	assert.ErrorIs(t, p.ensure("q", "127.42.0.61"), errOperatorProxyStopped)
	<-p.rebind(context.Background(), "q", "127.42.0.61")
	assert.Equal(t, 1, binder.callCount(), "a bind after stopAll reached the helper")
	_, ok := p.rebindStatus("q")
	assert.False(t, ok)
}

// The daemon's proxy binds through its own identity's helper socket: an
// e2e daemon must never bind through prod's helper.
func TestOperatorProxy_BindsThroughTheIdentitysHelper(t *testing.T) {
	dir, err := os.MkdirTemp("", "opx")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	cfg := identity.Config{Name: "test-browser-helper", HelperSocketPath: startMockHelperAt(t, filepath.Join(dir, "helper.sock"))}
	browserCA, _ := newTestCAs(t, identity.Prod)
	p := newBrowserProxy(cfg, browserCA, func() *route.Routes { return route.New(identity.Prod.TLD) })
	t.Cleanup(p.stopAll)

	require.NoError(t, p.ensure("p", "127.0.0.1"), "the proxy must dial cfg.HelperSocketPath")
}

// gatedBinder holds each bind for gatedIP until release is closed,
// sending on entered when one arrives; other addresses bind at once.
type gatedBinder struct {
	*fakeBinder
	gatedIP string
	entered chan struct{}
	release chan struct{}
}

func (b *gatedBinder) BindTCP(ip string, port int) (net.Listener, error) {
	if ip == b.gatedIP {
		b.entered <- struct{}{}
		<-b.release
	}
	return b.fakeBinder.BindTCP(ip, port)
}

// One project's slow bind does not hold up another's: the bind lock is
// per project.
func TestOperatorProxy_DifferentProjectsDontBlockEachOther(t *testing.T) {
	binder := &gatedBinder{fakeBinder: newFakeBinder(), gatedIP: "127.42.0.60", entered: make(chan struct{}, 2), release: make(chan struct{})}
	p := newTestOperatorProxy(t, route.New(identity.Prod.TLD), binder)
	aDone := make(chan error, 1)
	go func() { aDone <- p.ensure("a", "127.42.0.60") }()
	<-binder.entered

	bDone := make(chan error, 1)
	go func() { bDone <- p.ensure("b", "127.42.0.61") }()
	select {
	case err := <-bDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("b's bind waited on a's")
	}
	select {
	case <-aDone:
		t.Fatal("a's bind returned before its helper call did")
	default:
	}

	close(binder.release)
	<-binder.entered
	require.NoError(t, <-aDone)
}

// startMockHelperAt serves a stand-in for the root devm-helper at
// sockPath: for each connection it reads one request line, binds an
// ephemeral loopback TCP socket and hands its fd back over SCM_RIGHTS.
func startMockHelperAt(t *testing.T, sockPath string) string {
	t.Helper()
	ln, err := net.Listen("unix", sockPath)
	require.NoError(t, err)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				uc := c.(*net.UnixConn)
				if _, err := bufio.NewReader(uc).ReadBytes('\n'); err != nil {
					return
				}
				fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
				if err != nil {
					return
				}
				defer syscall.Close(fd)
				addr := &syscall.SockaddrInet4{Port: 0}
				copy(addr.Addr[:], []byte{127, 0, 0, 1})
				if err := syscall.Bind(fd, addr); err != nil {
					return
				}
				if err := syscall.Listen(fd, 8); err != nil {
					return
				}
				resp, _ := json.Marshal(struct {
					OK bool `json:"ok"`
				}{OK: true})
				_, _, _ = uc.WriteMsgUnix(resp, syscall.UnixRights(fd), nil)
				// As cmd/devm-helper does: closing fd before the client
				// has received it breaks the client's first Accept on
				// macOS, so wait for the client to close its end.
				_, _ = uc.Read(make([]byte, 1))
			}(conn)
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		os.Remove(sockPath)
	})
	return sockPath
}

// startBackend boots a tiny HTTP server on a random port that
// returns `msg` for every GET. Used by the proxy tests to verify
// end-to-end traffic.
func startBackend(t *testing.T, msg string) (port int, cleanup func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(msg))
	}))
	// httptest URL shape: http://127.0.0.1:PORT
	url := strings.TrimPrefix(srv.URL, "http://")
	_, portStr, err := net.SplitHostPort(url)
	require.NoError(t, err)
	p, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	return p, srv.Close
}

// withProject stamps project into the request context exactly as an
// operatorProxy listener's ConnContext does on an accepted connection,
// so a test can exercise ServeHTTP without binding a listener.
func withProject(r *http.Request, project string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), operatorProjectKey{}, project))
}

func TestOperatorProxy_RoutesByHostWithinProject(t *testing.T) {
	backPort, cleanup := startBackend(t, "hello from backend")
	defer cleanup()

	routes := route.New(identity.Prod.TLD)
	require.NoError(t, routes.Apply("p1", []route.Route{
		{Hostname: "app.test", BackendHost: "127.0.0.1", BackendPort: backPort, Project: "p1"},
	}))
	proxy := newTestOperatorProxy(t, routes, newFakeBinder())

	req := httptest.NewRequest(http.MethodGet, "http://app.test/", nil)
	req.Host = "app.test"
	req = withProject(req, "p1")
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)

	resp := rec.Result()
	body, _ := io.ReadAll(resp.Body)
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "hello from backend", string(body))
}

// A route with no BackendHost is a daemon bug: the proxy refuses it
// with an error to the client and a daemon error, and dials nothing.
func TestOperatorProxy_RouteWithoutBackendHostIsRefused(t *testing.T) {
	backPort, cleanup := startBackend(t, "hello from backend")
	defer cleanup()

	routes := route.New(identity.Prod.TLD)
	require.NoError(t, routes.Apply("p1", []route.Route{
		{Hostname: "app.test", BackendPort: backPort, Project: "p1"},
	}))
	proxy := newTestOperatorProxy(t, routes, newFakeBinder())
	errs := captureDaemonErrors(t)

	req := httptest.NewRequest(http.MethodGet, "http://app.test/", nil)
	req.Host = "app.test"
	req = withProject(req, "p1")
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)

	resp := rec.Result()
	body, _ := io.ReadAll(resp.Body)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Contains(t, string(body), "the route for app.test has no backend to dial")
	assert.NotContains(t, string(body), "hello from backend")
	assert.Contains(t, errs.String(), "route app.test of project p1 has no backend host")
}

func TestOperatorProxy_BackendUnreachable502WithDiagnostic(t *testing.T) {
	routes := route.New(identity.Prod.TLD)
	require.NoError(t, routes.Apply("p1", []route.Route{
		{Hostname: "down.test", BackendHost: "127.0.0.1", BackendPort: porttest.Free(t), Project: "p1"},
	}))
	proxy := newTestOperatorProxy(t, routes, newFakeBinder())

	req := httptest.NewRequest(http.MethodGet, "http://down.test/", nil)
	req.Host = "down.test"
	req = withProject(req, "p1")
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)

	resp := rec.Result()
	body, _ := io.ReadAll(resp.Body)
	assert.Equal(t, 502, resp.StatusCode)
	assert.Contains(t, string(body), "no service listening at down.test")
}

func TestOperatorProxy_BackendHostExplicitLocalhost(t *testing.T) {
	backPort, cleanup := startBackend(t, "from backend")
	defer cleanup()

	routes := route.New(identity.Prod.TLD)
	require.NoError(t, routes.Apply("p1", []route.Route{
		{Hostname: "app.test", BackendHost: "127.0.0.1", BackendPort: backPort, Project: "p1"},
	}))
	proxy := newTestOperatorProxy(t, routes, newFakeBinder())

	req := httptest.NewRequest(http.MethodGet, "http://app.test/", nil)
	req.Host = "app.test"
	req = withProject(req, "p1")
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)

	resp := rec.Result()
	body, _ := io.ReadAll(resp.Body)
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "from backend", string(body))
}

// TestOperatorProxy_ServeHTTPLogsEveryOutcome pins per-branch logging in
// ServeHTTP. Silent RSTs and 502-no-route mysteries have wasted enough
// diagnostic time already — every code path must leave a breadcrumb.
func TestOperatorProxy_ServeHTTPLogsEveryOutcome(t *testing.T) {
	t.Run("no-route", func(t *testing.T) {
		routes := route.New(identity.Prod.TLD)
		proxy := newTestOperatorProxy(t, routes, newFakeBinder())
		buf := captureLog(t)

		req := httptest.NewRequest(http.MethodGet, "http://unknown.test/x", nil)
		req.Host = "unknown.test"
		req = withProject(req, "px")
		proxy.ServeHTTP(httptest.NewRecorder(), req)

		got := buf.String()
		assert.Contains(t, got, "no-route")
		assert.Contains(t, got, "project=px")
		assert.Contains(t, got, "host=unknown.test")
		assert.Contains(t, got, "path=/x")
	})

	t.Run("dispatched", func(t *testing.T) {
		backPort, cleanup := startBackend(t, "ok")
		defer cleanup()
		routes := route.New(identity.Prod.TLD)
		require.NoError(t, routes.Apply("py", []route.Route{
			{Hostname: "a.test", BackendHost: "127.0.0.1", BackendPort: backPort, Project: "py"},
		}))
		proxy := newTestOperatorProxy(t, routes, newFakeBinder())
		buf := captureLog(t)

		req := httptest.NewRequest(http.MethodGet, "http://a.test/hello", nil)
		req.Host = "a.test"
		req = withProject(req, "py")
		proxy.ServeHTTP(httptest.NewRecorder(), req)

		got := buf.String()
		assert.Contains(t, got, "py")
		assert.Contains(t, got, "a.test/hello")
		assert.Contains(t, got, fmt.Sprintf(":%d", backPort))
	})

	t.Run("backend-down", func(t *testing.T) {
		routes := route.New(identity.Prod.TLD)
		require.NoError(t, routes.Apply("pz", []route.Route{
			{Hostname: "down.test", BackendHost: "127.0.0.1", BackendPort: 59991, Project: "pz"},
		}))
		proxy := newTestOperatorProxy(t, routes, newFakeBinder())
		buf := captureLog(t)

		req := httptest.NewRequest(http.MethodGet, "http://down.test/", nil)
		req.Host = "down.test"
		req = withProject(req, "pz")
		proxy.ServeHTTP(httptest.NewRecorder(), req)

		got := buf.String()
		assert.Contains(t, got, "backend-down")
		assert.Contains(t, got, "host=down.test")
		assert.Contains(t, got, ":59991")
	})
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

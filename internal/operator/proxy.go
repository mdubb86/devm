package operator

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/devmca"
	"github.com/mdubb86/devm/internal/helper"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/wire"
)

// listenerBinder binds a TCP listener on a privileged port. The
// privileged helper (*helper.Client) is the production binder.
type listenerBinder interface {
	BindTCP(ip string, port int) (net.Listener, error)
}

// operatorRebindBackoff is the wait before each browser-listener
// rebind attempt; the first attempt runs at once. A var so tests can
// shorten it.
var operatorRebindBackoff = []time.Duration{0, 500 * time.Millisecond, 1500 * time.Millisecond}

// operatorProxy is the operator's browser proxy: one :80 and one :443
// listener per project on that project's address, serving the
// operator's routes copy. Each listener belongs to the project it was
// bound for, so a request is only ever answered from that project's
// routes.
type operatorProxy struct {
	browserCA *devmca.CA
	binder    listenerBinder
	routes    func() *route.Routes

	mu      sync.Mutex
	perProj map[string]browserListeners
	// stopped is set by stopAll; nothing binds afterwards.
	stopped bool

	// bindLocks serialises each project's check+bind+record, and its
	// close, without serialising one project behind another's slow
	// helper round-trip. An entry is never deleted, not even on close:
	// a rebind still holding the old mutex while a close deletes it
	// and a start creates a fresh one would let the rebind and the
	// start bind the same project's listeners in parallel, leaking
	// one pair. One mutex per project name ever bound is trivial
	// memory; the mutual exclusion is not.
	bindLocksMu sync.Mutex
	bindLocks   map[string]*sync.Mutex

	// closes counts each project's closes, guarded by mu and changed
	// only under the project's bind lock. A rebind remembers the count
	// it started under and gives up once it moves, so a rebind waiting
	// out a backoff never binds, or records a status, after a close.
	closes map[string]uint64

	// rebindMu is separate from mu so a status read never waits on a
	// project's listener work. When both are held, mu is taken first.
	rebindMu       sync.Mutex
	rebindStatuses map[string]wire.RebindStatus
}

// browserListeners is one project's bound :80/:443 pair and the
// servers on them.
type browserListeners struct {
	ip string
	// httpAddr and httpsAddr are the addresses the :80 and :443
	// listeners accept on.
	httpAddr  string
	httpsAddr string
	httpSrv   *http.Server
	httpsSrv  *http.Server
	// httpLn and httpsLn are the sockets the servers serve. Server.Close
	// closes only a listener whose Serve has started, so closing the
	// project closes these itself.
	httpLn  net.Listener
	httpsLn net.Listener
}

// errOperatorProxyStopped is a bind refused because the daemon is
// shutting the proxy down.
var errOperatorProxyStopped = errors.New("the browser proxy is stopped")

// newBrowserProxy is the daemon's operatorProxy, binding through the
// helper of cfg's identity: an e2e daemon binds through the e2e helper,
// never prod's.
func newBrowserProxy(cfg identity.Config, browserCA *devmca.CA, routes func() *route.Routes) *operatorProxy {
	return newOperatorProxy(browserCA, helper.NewClient(cfg), routes)
}

// operatorProjectKey is the request-context key holding the project a
// browser listener was bound for.
type operatorProjectKey struct{}

func newOperatorProxy(browserCA *devmca.CA, binder listenerBinder, routes func() *route.Routes) *operatorProxy {
	return &operatorProxy{
		browserCA:      browserCA,
		binder:         binder,
		routes:         routes,
		perProj:        make(map[string]browserListeners),
		bindLocks:      make(map[string]*sync.Mutex),
		closes:         make(map[string]uint64),
		rebindStatuses: make(map[string]wire.RebindStatus),
	}
}

func (p *operatorProxy) lockProjectBind(project string) func() {
	p.bindLocksMu.Lock()
	m, ok := p.bindLocks[project]
	if !ok {
		m = &sync.Mutex{}
		p.bindLocks[project] = m
	}
	p.bindLocksMu.Unlock()
	m.Lock()
	return m.Unlock
}

// ensure binds :80 and :443 on ip for project and serves them. A
// project already bound on ip is left as it is; one bound on another
// address has those listeners closed first.
func (p *operatorProxy) ensure(project, ip string) error {
	unlock := p.lockProjectBind(project)
	defer unlock()
	return p.ensureLocked(project, ip)
}

// bindNow is ensure for a start or a move that has just given project
// ip, recording its outcome as the project's rebind status: a success
// replaces a failure an earlier rebind left. A failure is logged under
// category; the start or move stands, as the browser listeners are
// convenience, not the project's boundary. The outcome is recorded
// under the bind lock, so a close cannot land between the bind and its
// record and be followed by a status for a project no longer bound.
// A bind refused because the daemon is shutting the proxy down is
// expected and records nothing.
func (p *operatorProxy) bindNow(category, project, ip string) {
	ctx := daemonlog.WithProject(context.Background(), project)
	unlock := p.lockProjectBind(project)
	defer unlock()
	err := p.ensureLocked(project, ip)
	switch {
	case errors.Is(err, errOperatorProxyStopped):
		daemonlog.Infof(ctx, "%s: %s: browser listeners not bound on %s: the browser proxy is stopped", category, project, ip)
	case err != nil:
		daemonlog.Errorf(ctx, "%s: %s: bind its browser listeners on %s: %v", category, project, ip, err)
		p.recordRebind(project, wire.RebindStatus{State: wire.RebindFailed, Attempts: 1, LastError: err.Error()})
	default:
		p.recordRebind(project, wire.RebindStatus{State: wire.RebindOK, Attempts: 1})
	}
}

// ensureLocked is ensure for a caller already holding project's bind
// lock.
func (p *operatorProxy) ensureLocked(project, ip string) error {
	// The listeners and their serve goroutines outlive whatever asked
	// for them, so their records carry the project alone.
	ctx := daemonlog.WithProject(context.Background(), project)
	p.mu.Lock()
	cur, ok := p.perProj[project]
	stopped := p.stopped
	p.mu.Unlock()
	if stopped {
		return errOperatorProxyStopped
	}
	if ok && cur.ip == ip {
		return nil
	}
	if ok {
		daemonlog.Infof(ctx, "operator: proxy: %s moves from %s to %s; closing the old listeners", project, cur.ip, ip)
		p.mu.Lock()
		delete(p.perProj, project)
		p.mu.Unlock()
		closeBrowserListeners(ctx, cur)
	}

	httpLn, err := p.binder.BindTCP(ip, 80)
	if err != nil {
		return fmt.Errorf("bind :80 on %s: %w", ip, err)
	}
	httpsLn, err := p.binder.BindTCP(ip, 443)
	if err != nil {
		if cerr := httpLn.Close(); cerr != nil {
			daemonlog.Errorf(ctx, "operator: proxy: close :80 on %s after the :443 bind failed: %v", ip, cerr)
		}
		return fmt.Errorf("bind :443 on %s: %w", ip, err)
	}

	stamp := func(ctx context.Context, _ net.Conn) context.Context {
		return context.WithValue(daemonlog.WithProject(ctx, project), operatorProjectKey{}, project)
	}
	httpSrv := &http.Server{
		Handler:     p,
		ConnContext: stamp,
		// http.Server's own errors (panic traces, TLS handshake
		// failures) go to the daemon's log at ERROR, not INFO.
		ErrorLog: route.NewErrorLog("http "+project, project),
	}
	httpsSrv := &http.Server{
		Handler:     p,
		ConnContext: stamp,
		TLSConfig: &tls.Config{
			GetCertificate: p.browserCA.GetCertificate,
			NextProtos:     []string{"h2", "http/1.1"},
		},
		ErrorLog: route.NewErrorLog("https "+project, project),
	}

	// A Serve exit leaves the helper-owned socket bound with nothing
	// accepting, so clients see bare RSTs; the error log is the only
	// trace of it.
	daemonlog.Infof(ctx, "operator: proxy: HTTP listening on %s (project %s)", httpLn.Addr(), project)
	go func() {
		if err := httpSrv.Serve(httpLn); err != nil && err != http.ErrServerClosed {
			daemonlog.Errorf(ctx, "operator: proxy HTTP serve for %s exited: %v", project, err)
		}
	}()
	daemonlog.Infof(ctx, "operator: proxy: HTTPS listening on %s (project %s)", httpsLn.Addr(), project)
	go func() {
		if err := httpsSrv.ServeTLS(httpsLn, "", ""); err != nil && err != http.ErrServerClosed {
			daemonlog.Errorf(ctx, "operator: proxy HTTPS serve for %s exited: %v", project, err)
		}
	}()

	bl := browserListeners{ip: ip, httpAddr: httpLn.Addr().String(), httpsAddr: httpsLn.Addr().String(), httpSrv: httpSrv, httpsSrv: httpsSrv, httpLn: httpLn, httpsLn: httpsLn}
	p.mu.Lock()
	// A stopAll that began during the bind did not see this project.
	stopped = p.stopped
	if !stopped {
		p.perProj[project] = bl
	}
	p.mu.Unlock()
	if stopped {
		closeBrowserListeners(ctx, bl)
		return errOperatorProxyStopped
	}
	return nil
}

// close closes project's listeners, ends any rebind in flight for it
// and forgets its rebind status. It takes the bind lock so an ensure
// already binding finishes first and its listeners are the ones
// closed: once close returns, nothing is listening for project and
// nothing will start to.
func (p *operatorProxy) close(project string) {
	unlock := p.lockProjectBind(project)
	defer unlock()
	p.closeLocked(project)
}

// closeLocked is close for a caller already holding project's bind
// lock.
func (p *operatorProxy) closeLocked(project string) {
	p.mu.Lock()
	p.closes[project]++
	p.rebindMu.Lock()
	delete(p.rebindStatuses, project)
	p.rebindMu.Unlock()
	cur, ok := p.perProj[project]
	delete(p.perProj, project)
	p.mu.Unlock()
	if !ok {
		return
	}
	ctx := daemonlog.WithProject(context.Background(), project)
	closeBrowserListeners(ctx, cur)
	daemonlog.Infof(ctx, "operator: proxy: closed listeners on %s (project %s)", cur.ip, project)
}

// closeBrowserListeners closes both servers, dropping their
// connections at once, and both sockets before it returns. No drain:
// the project is going away or moving, and its callers hold locks that
// the address rule and every start wait on.
func closeBrowserListeners(ctx context.Context, bl browserListeners) {
	for _, srv := range []*http.Server{bl.httpSrv, bl.httpsSrv} {
		if err := srv.Close(); err != nil {
			daemonlog.Errorf(ctx, "operator: proxy: close listener on %s: %v", bl.ip, err)
		}
	}
	// A socket whose Serve had started is closed already.
	for _, ln := range []net.Listener{bl.httpLn, bl.httpsLn} {
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			daemonlog.Errorf(ctx, "operator: proxy: close listener on %s: %v", bl.ip, err)
		}
	}
}

// bound reports the address project's listeners are bound on.
func (p *operatorProxy) bound(project string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cur, ok := p.perProj[project]
	return cur.ip, ok
}

// listenAddrs are the addresses project's :80 and :443 listeners accept
// on.
func (p *operatorProxy) listenAddrs(project string) (httpAddr, httpsAddr string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cur, ok := p.perProj[project]
	return cur.httpAddr, cur.httpsAddr, ok
}

// reopen closes project's listeners and rebinds them on ip, returning
// the rebind's done channel. Both happen under the bind lock, and only
// while project is still bound on ip: a stop that closed the listeners
// first must not have them brought back, so reopen then does nothing
// and reports false.
func (p *operatorProxy) reopen(ctx context.Context, project, ip string) (<-chan struct{}, bool) {
	unlock := p.lockProjectBind(project)
	defer unlock()
	if cur, ok := p.bound(project); !ok || cur != ip {
		return nil, false
	}
	p.closeLocked(project)
	return p.rebind(ctx, project, ip), true
}

// keepBound starts a rebind of project on ip unless its listeners are
// bound there already or a rebind of it is under way. It returns the
// rebind's done channel, or nil when it started none.
func (p *operatorProxy) keepBound(ctx context.Context, project, ip string) <-chan struct{} {
	if cur, ok := p.bound(project); ok && cur == ip {
		return nil
	}
	if s, ok := p.rebindStatus(project); ok && s.State == wire.RebindPending {
		return nil
	}
	return p.rebind(ctx, project, ip)
}

// rebind runs ensure with retries in the background, recording the
// outcome for status reads: pending from the call, then ok or failed.
// The returned channel is closed once it is over. A close of project
// that starts after the call ends it: it binds nothing and records
// nothing after the close. So a caller that closes and then rebinds
// lets the close return first.
func (p *operatorProxy) rebind(ctx context.Context, project, ip string) <-chan struct{} {
	// The count and the pending status are taken together under mu, as
	// close changes both under it: a rebind a close ends never leaves a
	// pending status behind.
	done := make(chan struct{})
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		close(done)
		return done
	}
	startedAt := p.closes[project]
	p.recordRebind(project, wire.RebindStatus{State: wire.RebindPending, Attempts: 0})
	p.mu.Unlock()
	go func() {
		defer close(done)
		p.retryBind(daemonlog.WithProject(ctx, project), project, ip, startedAt)
	}()
	return done
}

// retryBind is rebind's work: ensure with retries, ended by a close of
// project once its close count moves past startedAt.
func (p *operatorProxy) retryBind(ctx context.Context, project, ip string, startedAt uint64) {
	// attempt runs fn under project's bind lock unless project was
	// closed since the rebind started; false means it was.
	attempt := func(fn func()) bool {
		unlock := p.lockProjectBind(project)
		defer unlock()
		p.mu.Lock()
		closed := p.closes[project] != startedAt
		p.mu.Unlock()
		if closed {
			return false
		}
		fn()
		return true
	}
	ended := func(attempts int) {
		daemonlog.Infof(ctx, "operator: proxy rebind: project %s closed after %d attempts; rebind ended", project, attempts)
	}

	var lastErr error
	for i, backoff := range operatorRebindBackoff {
		if backoff > 0 {
			select {
			case <-ctx.Done():
				if attempt(func() {
					p.recordRebind(project, wire.RebindStatus{State: wire.RebindFailed, Attempts: i, LastError: "context canceled"})
				}) {
					daemonlog.Errorf(ctx, "operator: proxy rebind: project %s canceled after %d attempts: %v", project, i, lastErr)
				} else {
					ended(i)
				}
				return
			case <-time.After(backoff):
			}
		}
		attempts := i + 1
		var err error
		if !attempt(func() {
			p.recordRebind(project, wire.RebindStatus{State: wire.RebindPending, Attempts: attempts})
			err = p.ensureLocked(project, ip)
			if err == nil {
				p.recordRebind(project, wire.RebindStatus{State: wire.RebindOK, Attempts: attempts})
			}
		}) {
			ended(i)
			return
		}
		if err == nil {
			return
		}
		lastErr = err
	}
	if !attempt(func() {
		p.recordRebind(project, wire.RebindStatus{State: wire.RebindFailed, Attempts: len(operatorRebindBackoff), LastError: lastErr.Error()})
	}) {
		ended(len(operatorRebindBackoff))
		return
	}
	daemonlog.Errorf(ctx, "operator: proxy rebind: project %s FAILED after %d attempts: %v", project, len(operatorRebindBackoff), lastErr)
}

func (p *operatorProxy) recordRebind(project string, s wire.RebindStatus) {
	p.rebindMu.Lock()
	defer p.rebindMu.Unlock()
	p.rebindStatuses[project] = s
}

// rebindStatus returns project's recorded rebind outcome; false when
// no rebind has run since the project was last closed.
func (p *operatorProxy) rebindStatus(project string) (wire.RebindStatus, bool) {
	p.rebindMu.Lock()
	defer p.rebindMu.Unlock()
	s, ok := p.rebindStatuses[project]
	return s, ok
}

// stopAll closes every project's listeners and ends every rebind in
// flight, for daemon shutdown. The proxy binds nothing afterwards: the
// view still runs until the daemon's last actor stops, and a record it
// takes meanwhile must not bind a listener nothing will close.
func (p *operatorProxy) stopAll() {
	p.mu.Lock()
	p.stopped = true
	projects := map[string]bool{}
	for project := range p.perProj {
		projects[project] = true
	}
	p.rebindMu.Lock()
	for project := range p.rebindStatuses {
		projects[project] = true
	}
	p.rebindMu.Unlock()
	p.mu.Unlock()
	for project := range projects {
		p.close(project)
	}
}

// ServeHTTP answers a request from the routes of the project its
// listener was bound for. A Host routed to any other project gets the
// no-route page, never that project's backend.
//
// The listener check's probe is answered before any route is looked up,
// so it never reaches a backend, and unlogged, as it comes every tick.
// Every other outcome is logged: the browser proxy is low-volume, and a
// silent 502 costs more to diagnose than the log line costs to keep.
func (p *operatorProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := route.StripPort(r.Host)
	if isListenerProbeHost(host) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	project, ok := r.Context().Value(operatorProjectKey{}).(string)
	if !ok {
		daemonlog.Errorf(r.Context(), "operator: proxy: 502 request on a listener with no project: host=%s method=%s path=%s", host, r.Method, r.URL.Path)
		route.WriteNoRoute(w, host)
		return
	}
	rt, ok := p.routes().Lookup(host, project)
	if !ok {
		daemonlog.Infof(r.Context(), "operator: proxy: 502 no-route project=%s host=%s method=%s path=%s", project, host, r.Method, r.URL.Path)
		route.WriteNoRoute(w, host)
		return
	}
	daemonlog.Infof(r.Context(), "operator: proxy: %s %s %s%s -> %s:%d", project, r.Method, host, r.URL.Path, rt.BackendHost, rt.BackendPort)
	route.Dispatch(w, r, rt)
}

package host

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/devmca"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/wire"
)

// lanDispatchPort is the port the daemon binds the LAN listener on:
// route.LANDispatchPort, held in a var so tests can point it at a port they
// hold, to make the bind fail.
var lanDispatchPort = route.LANDispatchPort

// ProxyServer holds the host's listeners: per running project, the
// guest-origin (hairpin) pair, and the devm-jump + agent-bridge pair
// of an ssh-enabled project; and the shared LAN dispatcher. The
// browser-facing :80/:443 pair is not the host's.
type ProxyServer struct {
	// cfg is the daemon identity. The hairpin's SNI mux reads cfg.TLD
	// to compute own-project and peer-project suffixes against the
	// right zone ("test" for prod, "e2e.test" for the e2e install).
	cfg    identity.Config
	routes *route.Routes
	// guestCA signs the guest-origin (hairpin) HTTPS listener; it is
	// the only root a guest trusts.
	guestCA *devmca.CA

	// peerHairpinsForPtr backs peerHairpinsFor — the method the
	// hairpin's SNI mux calls at connection-dispatch time to resolve a
	// declared peer suffix (`<project>.<tld>`) to its Mac-side guest-
	// origin HTTPS host:port. Stored under atomic.Pointer so the hairpin
	// accept loop can read it concurrently with any swap: in production
	// NewProxyServer stores a single closure over peersState +
	// ironProxyState + cfg.TLD and never swaps again; tests inject
	// per-pair maps via SetPeerHairpinsForTest. A nil Load (never
	// stored) resolves to a nil map — same shape as "no declared
	// peers," so the mux's fail-closed path (unrecognized SNI) fires
	// naturally.
	peerHairpinsForPtr atomic.Pointer[peerHairpinsFunc]

	// peerHairpinsHTTPForPtr is the plain-HTTP sibling of
	// peerHairpinsForPtr: same key shape (peer `<project>.<tld>`
	// suffix) and same atomic-pointer discipline, but values point at
	// each peer's GuestHTTPPort on Mac loopback. The Host-header mux
	// in guestOriginHandler uses it when a non-own-project Host
	// matches a declared peer and hijack-splices the connection there.
	peerHairpinsHTTPForPtr atomic.Pointer[peerHairpinsFunc]

	mu      sync.Mutex
	perProj map[string]projectListeners

	// bindLocksMu guards bindLocks, a per-project mutex map for the
	// check+bind+record critical section in StartGuestOriginListeners
	// and StartSSHJumpListeners. This is deliberately NOT the same
	// mutex as p.mu: p.mu only ever needs to be held for brief map
	// reads/writes, while the bind itself can be slow. Serializing that
	// under p.mu would serialize every project's listener startup behind
	// whichever one is mid-bind — host adopt's rebindProjectListeners
	// deliberately fans out one goroutine per project on daemon startup
	// and depends on different projects proceeding in parallel. A
	// per-project lock closes the TOCTOU race (two callers for the SAME
	// project) without imposing that cross-project serialization. Same
	// shape as ProjectLocks in projectlock.go, but a distinct instance:
	// that one serializes the daemon's state-mutating endpoints
	// (start/stop/teardown/...), this one only the listener-bind
	// critical section here.
	bindLocksMu sync.Mutex
	bindLocks   map[string]*sync.Mutex

	// lanMu guards lanListener + lanSrv. Separate from mu because
	// /status calls that read rebindStatus also read from ProxyServer;
	// keeping lifecycle mutexes disjoint prevents accidental
	// cross-contamination.
	lanMu       sync.Mutex
	lanListener net.Listener
	lanSrv      *http.Server

	// rebindMu guards rebindStatus. Separate from mu because the
	// status is read from /status handlers on the request path, and
	// holding perProj's mu across those reads would serialize them
	// behind a bind.
	rebindMu     sync.Mutex
	rebindStatus map[string]wire.RebindStatus

	// userEnvMu guards userSSHAuthSock, the path a start publishes from
	// its request's SSH_AUTH_SOCK. The CLI runs in the user's aqua
	// session and inherits SSH_AUTH_SOCK naturally; the system-domain
	// daemon cannot reach the aqua bootstrap (launchctl asuser needs
	// root), so the CLI is the one who knows. Agent-bridge ServeConn
	// reads this to dial Mac's ssh-agent.
	userEnvMu       sync.Mutex
	userSSHAuthSock string
}

// SetUserSSHAuthSock stores the Mac-side SSH_AUTH_SOCK path. Empty path
// clears it. See the userEnvMu block for why this must come from the
// CLI rather than from the daemon's own environment.
func (p *ProxyServer) SetUserSSHAuthSock(path string) {
	p.userEnvMu.Lock()
	defer p.userEnvMu.Unlock()
	p.userSSHAuthSock = path
}

// UserSSHAuthSock returns the last path published via
// SetUserSSHAuthSock, or "" if none has been pushed.
func (p *ProxyServer) UserSSHAuthSock() string {
	p.userEnvMu.Lock()
	defer p.userEnvMu.Unlock()
	return p.userSSHAuthSock
}

// projectListeners are the host's listeners (and their servers, so
// Shutdown can be called) bound for one project.
type projectListeners struct {
	guestHTTP      net.Listener
	guestHTTPS     net.Listener
	guestHTTPSrv   *http.Server
	guestHTTPSSrv  *http.Server
	guestHTTPPort  int
	guestHTTPSPort int

	jumpListener    net.Listener
	jumpPort        int
	jumpSrv         *JumpServer
	agentBridgeLn   net.Listener
	agentBridgePort int
	agentBridgeSrv  *AgentBridge
}

// peerHairpinsFunc is the signature of a peer-hairpin resolver — the
// callback shape stored in ProxyServer.peerHairpins{,HTTP}ForPtr.
// Named here so atomic.Pointer[peerHairpinsFunc] has a stable element
// type across package code and tests.
type peerHairpinsFunc func(projectID string) map[string]string

func NewProxyServer(cfg identity.Config, routes *route.Routes, guestCA *devmca.CA) *ProxyServer {
	p := &ProxyServer{
		cfg:          cfg,
		routes:       routes,
		guestCA:      guestCA,
		perProj:      make(map[string]projectListeners),
		bindLocks:    make(map[string]*sync.Mutex),
		rebindStatus: make(map[string]wire.RebindStatus),
	}
	// Set the hairpin resolvers exactly once, at construction, so the
	// SNI/Host mux accept loops never race a production swap. Both
	// closures capture the daemon's live globals (peersState,
	// ironProxyState, cfg.TLD) so a applyIronProxy /
	// startVM / stopVM that mutates those is picked up without a
	// re-store here. Tests swap via SetPeerHairpins{,HTTP}ForTest,
	// which calls Store() — never a direct field assignment, so the
	// atomic discipline holds across the whole package.
	https := peerHairpinsFunc(func(projectID string) map[string]string {
		return peersState.peerHairpinsFor(projectID, ironProxyState, cfg.TLD)
	})
	http := peerHairpinsFunc(func(projectID string) map[string]string {
		return peersState.peerHairpinsHTTPFor(projectID, ironProxyState, cfg.TLD)
	})
	p.peerHairpinsForPtr.Store(&https)
	p.peerHairpinsHTTPForPtr.Store(&http)
	return p
}

// peerHairpinsFor returns the declared peer-hostname-suffix →
// Mac-side guest-origin HTTPS host:port map for projectID at the
// moment the hairpin dispatches a connection. Backed by
// peerHairpinsForPtr; see that field's doc comment. A nil pointer
// (test setup forgot to seed one, or the field was never stored)
// surfaces as a nil map — the mux's fail-closed path reads that as
// "no matching peer" and sends the unrecognized_name alert.
func (p *ProxyServer) peerHairpinsFor(projectID string) map[string]string {
	fn := p.peerHairpinsForPtr.Load()
	if fn == nil || *fn == nil {
		return nil
	}
	return (*fn)(projectID)
}

// peerHairpinsHTTPFor is the plain-HTTP sibling of peerHairpinsFor;
// see that method and peerHairpinsHTTPForPtr for the contract.
func (p *ProxyServer) peerHairpinsHTTPFor(projectID string) map[string]string {
	fn := p.peerHairpinsHTTPForPtr.Load()
	if fn == nil || *fn == nil {
		return nil
	}
	return (*fn)(projectID)
}

// SetPeerHairpinsForTest overrides the HTTPS peer-hairpin resolver.
// Test-only seam: in production the closure is set once in
// NewProxyServer and never swapped. The underlying atomic.Pointer.Store
// means a concurrent hairpin dispatch sees either the old or the new
// closure, never a torn read.
func (p *ProxyServer) SetPeerHairpinsForTest(fn peerHairpinsFunc) {
	p.peerHairpinsForPtr.Store(&fn)
}

// SetPeerHairpinsHTTPForTest is the plain-HTTP sibling of
// SetPeerHairpinsForTest.
func (p *ProxyServer) SetPeerHairpinsHTTPForTest(fn peerHairpinsFunc) {
	p.peerHairpinsHTTPForPtr.Store(&fn)
}

// lockProjectBind blocks until the calling goroutine owns the bind lock
// for projectID and returns an unlock closure — use with defer:
//
//	unlock := p.lockProjectBind(projectID)
//	defer unlock()
//
// Fetching (or creating) the per-project mutex is a brief bindLocksMu
// hold; the returned lock itself may be held across slow I/O without
// blocking any other project's caller.
func (p *ProxyServer) lockProjectBind(projectID string) func() {
	p.bindLocksMu.Lock()
	m, ok := p.bindLocks[projectID]
	if !ok {
		m = &sync.Mutex{}
		p.bindLocks[projectID] = m
	}
	p.bindLocksMu.Unlock()
	m.Lock()
	return m.Unlock
}

// StopProjectListeners closes every listener the proxy holds for the
// project: guest-origin, devm-jump and agent-bridge. Idempotent — a
// project with no registered listeners is a no-op.
//
// Deliberately asymmetric with Start*Listeners above: Stop keeps I/O
// (the Shutdown calls below) outside p.mu. The map delete via
// takeProjectListeners is the load-bearing critical section — once a
// project's entry is taken, no other caller can observe or re-take it —
// and Shutdown blocking under a lock would let a slow-draining
// connection stall unrelated map reads/writes for every other project.
func (p *ProxyServer) StopProjectListeners(projectID string) {
	pl, ok := p.takeProjectListeners(projectID)

	// Clear the recorded rebind outcome unconditionally (even when
	// there were no live listeners to shut down — a rebind can fail
	// before ever populating perProj) so a torn-down project doesn't
	// leak forever in rebindStatus and a later /status read doesn't
	// report a stale RebindOK/RebindFailed for a project that no
	// longer exists.
	p.rebindMu.Lock()
	delete(p.rebindStatus, projectID)
	p.rebindMu.Unlock()

	// Deliberately do NOT delete p.bindLocks[projectID] here. The mutex
	// is the rendezvous that serializes Start* calls for THIS project;
	// deleting it while a slow Start* still holds it means the next
	// Start* creates a fresh mutex, and the two callers stop excluding
	// each other — the exact leak Task 1 closed. Concrete sequence:
	//
	//   1. rebindProjectListeners goroutine calls
	//      StartGuestOriginListeners, creates M1, locks it, mid-bind.
	//   2. stopVM takes its per-project reconcile lock, calls
	//      StopProjectListeners (this function), a delete here would
	//      remove M1 while (1) still holds it.
	//   3. startVM takes the reconcile lock next, calls
	//      StartGuestOriginListeners; lockProjectBind sees no entry,
	//      creates M2, locks M2.
	//   4. (1) and (3) now bind the guest-origin pair for the same
	//      project in parallel — the exact duplicate-listener leak the
	//      map exists to prevent.
	//
	// The map is one *sync.Mutex per project name ever attempted, on a
	// single-user tool with a handful of projects. Memory footprint is
	// trivial; the correctness of the mutual exclusion is not.

	if !ok {
		return
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Shut down via the *http.Server when one was recorded — Shutdown
	// closes the listener it's serving on. Fall back to closing the raw
	// listener directly when it isn't: guestHTTP/guestHTTPS are recorded
	// at bind time, before the *http.Server goroutine's Serve call is
	// even known to have started, so a listener can be present here with
	// no server ever having been recorded for it. Without this fallback
	// that fd would never close.
	if pl.guestHTTPSrv != nil {
		_ = pl.guestHTTPSrv.Shutdown(shutdownCtx)
	} else if pl.guestHTTP != nil {
		_ = pl.guestHTTP.Close()
	}
	// guestHTTPS carries the hairpin's SNI mux, whose accept loop
	// drives http.Server.Serve on short-lived one-shot listeners per
	// own-project connection rather than calling httpsSrv.ServeTLS on
	// the long-lived listener. httpsSrv therefore never owns the raw
	// listener; closing it here is what unblocks the accept loop and
	// releases the port — not Shutdown. Shutdown is still called when
	// an *http.Server is recorded (so a future refactor that does
	// Serve on the raw listener drains gracefully), but the raw Close
	// is the load-bearing step.
	if pl.guestHTTPSSrv != nil {
		_ = pl.guestHTTPSSrv.Shutdown(shutdownCtx)
	}
	if pl.guestHTTPS != nil {
		_ = pl.guestHTTPS.Close()
	}
	if pl.jumpListener != nil {
		_ = pl.jumpListener.Close()
	}
	if pl.agentBridgeLn != nil {
		_ = pl.agentBridgeLn.Close()
	}
}

// StopAll closes every project's listeners. Called on daemon shutdown
// so a graceful exit doesn't leak bound ports.
func (p *ProxyServer) StopAll() {
	p.mu.Lock()
	ids := make([]string, 0, len(p.perProj))
	for id := range p.perProj {
		ids = append(ids, id)
	}
	p.mu.Unlock()
	for _, id := range ids {
		p.StopProjectListeners(id)
	}
}

func (p *ProxyServer) takeProjectListeners(projectID string) (projectListeners, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pl, ok := p.perProj[projectID]
	if ok {
		delete(p.perProj, projectID)
	}
	return pl, ok
}

// RecordRebindStatus stores the outcome of the startup rebind pass
// for projectID. Called by the runner's rebind loop; read by /status.
func (p *ProxyServer) RecordRebindStatus(projectID string, s wire.RebindStatus) {
	p.rebindMu.Lock()
	defer p.rebindMu.Unlock()
	p.rebindStatus[projectID] = s
}

// RebindStatus returns the recorded outcome for projectID. The second
// return is false when no rebind was attempted (e.g. the project
// wasn't recovered by AdoptIronProxies).
func (p *ProxyServer) RebindStatus(projectID string) (wire.RebindStatus, bool) {
	p.rebindMu.Lock()
	defer p.rebindMu.Unlock()
	s, ok := p.rebindStatus[projectID]
	return s, ok
}

// StartLANListener binds 0.0.0.0:lanPort and starts serving the shared
// LAN dispatcher. Idempotent — a second call while already bound
// returns nil. Called by reconcileLAN when the first ExposeHost route
// enters the table.
func (p *ProxyServer) StartLANListener(ctx context.Context, lanPort int) error {
	p.lanMu.Lock()
	defer p.lanMu.Unlock()
	if p.lanListener != nil {
		return nil
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", lanPort))
	if err != nil {
		return fmt.Errorf("bind LAN listener :%d: %w", lanPort, err)
	}
	srv := &http.Server{
		Handler:  http.HandlerFunc(p.serveLAN),
		ErrorLog: route.NewErrorLog("lan", ""),
	}
	p.lanListener = ln
	p.lanSrv = srv
	// The listener serves every project's exposed routes and outlives
	// the request that bound it, so its serve loop logs with no project.
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			daemonlog.Errorf(context.Background(), "host: LAN listener serve exited: %v", err)
		}
	}()
	daemonlog.Infof(ctx, "host: LAN listener bound on 0.0.0.0:%d", lanPort)
	return nil
}

// StopLANListener closes the LAN listener. Idempotent — a second call
// when not bound is a no-op. Called when the last ExposeHost route
// leaves the table.
func (p *ProxyServer) StopLANListener() {
	p.lanMu.Lock()
	defer p.lanMu.Unlock()
	if p.lanSrv == nil {
		return
	}
	_ = p.lanSrv.Shutdown(context.Background())
	p.lanListener = nil
	p.lanSrv = nil
}

// serveLAN dispatches a LAN request by Host header only — no
// per-project dest-IP scope filter, since the destination IP here is
// the Mac's shared LAN interface, not a per-project loopback address.
func (p *ProxyServer) serveLAN(w http.ResponseWriter, r *http.Request) {
	host := route.StripPort(r.Host)
	rt, ok := p.routes.LANLookup(host)
	if !ok {
		daemonlog.Infof(r.Context(), "host: proxy(lan): 502 no-route host=%s method=%s path=%s", host, r.Method, r.URL.Path)
		route.WriteNoRoute(w, host)
		return
	}
	r = r.WithContext(daemonlog.WithProject(r.Context(), rt.Project))
	daemonlog.Infof(r.Context(), "host: proxy(lan): %s %s%s -> %s:%d", r.Method, host, r.URL.Path, rt.BackendHost, rt.BackendPort)
	route.Dispatch(w, r, rt)
}

// ProjectSnapshotInfo is the read-only view of this project's
// jump/bridge port assignment, consumed by softnet when rebuilding
// the guest's iptables snapshot.
type ProjectSnapshotInfo struct {
	JumpPort   int
	BridgePort int
}

// ProjectSnapshot returns the current jump/bridge ports for projectID.
// Zero values when no SSH-jump listeners are bound.
func (p *ProxyServer) ProjectSnapshot(projectID string) ProjectSnapshotInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	pl := p.perProj[projectID]
	return ProjectSnapshotInfo{JumpPort: pl.jumpPort, BridgePort: pl.agentBridgePort}
}

// StartSSHJumpListeners binds this project's devm-jump + agent-bridge
// listeners on Mac loopback. Reuses the ProxyServer.bindLocksMu
// per-project lock so a retried startVM can't orphan listeners (same
// pattern as StartGuestOriginListeners — see it for the full rationale).
//
// Idempotent: a repeat call for a project whose listeners are already
// bound returns the existing ports without rebinding.
func (p *ProxyServer) StartSSHJumpListeners(
	projectID, runtimeDir string,
	targets []schema.ResolvedSSHTarget,
) (jumpPort, bridgePort int, err error) {
	// The listeners log with a context of their own: they outlive the
	// call that binds them, and their lifetime is StopProjectListeners
	// closing them, not any context. Logging and lifetime are separate.
	ctx := daemonlog.WithProject(context.Background(), projectID)
	unlock := p.lockProjectBind(projectID)
	defer unlock()

	p.mu.Lock()
	pl, ok := p.perProj[projectID]
	p.mu.Unlock()
	if ok && pl.jumpListener != nil {
		return pl.jumpPort, pl.agentBridgePort, nil
	}

	hostKey, err := LoadOrCreateJumpHostKey(runtimeDir)
	if err != nil {
		return 0, 0, fmt.Errorf("sshjump host key: %w", err)
	}
	_, clientPub, err := LoadOrCreateProjectJumpKey(runtimeDir, projectID)
	if err != nil {
		return 0, 0, fmt.Errorf("sshjump client key: %w", err)
	}
	allow := NewJumpAllowlist(targets)
	js := NewJumpServer(hostKey, clientPub, allow, projectID)
	jumpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, 0, fmt.Errorf("bind sshjump: %w", err)
	}

	bridge := NewAgentBridge(projectID, ProxySSHAuthSockResolver(p))
	bridgeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		jumpLn.Close()
		return 0, 0, fmt.Errorf("bind agentbridge: %w", err)
	}

	go func() {
		for {
			c, err := jumpLn.Accept()
			if err != nil {
				return
			}
			go js.ServeConn(ctx, c)
		}
	}()
	go func() {
		for {
			c, err := bridgeLn.Accept()
			if err != nil {
				return
			}
			go bridge.ServeConn(ctx, c)
		}
	}()

	p.mu.Lock()
	pl = p.perProj[projectID]
	pl.jumpListener = jumpLn
	pl.jumpPort = jumpLn.Addr().(*net.TCPAddr).Port
	pl.jumpSrv = js
	pl.agentBridgeLn = bridgeLn
	pl.agentBridgePort = bridgeLn.Addr().(*net.TCPAddr).Port
	pl.agentBridgeSrv = bridge
	p.perProj[projectID] = pl
	p.mu.Unlock()

	daemonlog.Infof(ctx, "host: sshjump listening on %s, agent-bridge on %s (project %s)",
		jumpLn.Addr(), bridgeLn.Addr(), projectID)
	return pl.jumpPort, pl.agentBridgePort, nil
}

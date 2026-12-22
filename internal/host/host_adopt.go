package host

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectname"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/softnet"
	"github.com/mdubb86/devm/internal/sshkeys"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/mdubb86/devm/internal/wire"
)

// warmupTimeout bounds adopt's synchronous watchdog pass, so a single
// hung check (a stuck `tart list`) cannot stall daemon startup.
const warmupTimeout = 30 * time.Second

// hostAdopter takes in, once per host, what a previous daemon left
// running, and gives a running project that has no address one. It
// writes the cache and routes of the host's watch hub only, so every
// write reaches the watchers.
type hostAdopter struct {
	// life is the daemon's lifetime: the listeners, retries and
	// background passes adopt starts outlive the call that started them.
	life    context.Context
	cfg     identity.Config
	sup     *supervisor.Supervisor
	tr      *tart.Tart
	vms     TartLister
	proxy   *ProxyServer
	ntpPort int
	locks   *ProjectLocks
	starts  *StartStopRegistry
	recipes *recipesCache
	pops    *popRequests
	starter *startRunner
	// watchdog runs every check once before adopt returns, so no
	// request reads a cold cache.
	watchdog *StateWatchdog
	// adoptedExit is told of each adopted process that exits
	// (supervisor.OnAdoptedExit).
	adoptedExit func(supervisor.Key)
	// discover lists the iron-proxies running now (DiscoverIronProxies).
	discover func(ctx context.Context) ([]DiscoveredIronProxy, error)

	mu      sync.Mutex
	adopted bool
}

// AdoptProjects takes in what the previous daemon left running, giving
// each project the address the request names for it, and returns the
// adopted, running projects it names none for. A second call is
// refused: adopting again would bind every listener twice.
func (s *hostService) AdoptProjects(_ context.Context, req *hostv1.AdoptProjectsRequest) (*hostv1.AdoptProjectsResponse, error) {
	addresses := req.GetAddresses()
	for project, ip := range addresses {
		if err := projectname.ValidProjectName(project); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		if err := checkProjectIP(ip); err != nil {
			return nil, err
		}
	}
	a := s.adopter
	a.mu.Lock()
	again := a.adopted
	a.adopted = true
	a.mu.Unlock()
	if again {
		return nil, status.Error(codes.FailedPrecondition, "the host has already adopted its projects")
	}
	return &hostv1.AdoptProjectsResponse{Unaddressed: a.adopt(s.watch, addresses)}, nil
}

// adopt runs the restart sequence against stores' cache and routes and
// returns, sorted, the adopted projects whose VM runs with no address.
// Each step is best-effort: a failure is logged and the rest go on.
func (a *hostAdopter) adopt(stores *watchHub, addresses map[string]string) []string {
	ctx := a.life
	cache, routes := stores.cache, stores.routes

	// Re-attach the iron-proxies a prior daemon left running. They
	// survive daemon death by design (setsid on spawn); re-attaching
	// means stopVM and VM status behave correctly instead of orphaning
	// them, and each project's address and routes come back with them.
	if procs, err := a.discover(ctx); err != nil {
		daemonlog.Errorf(ctx, "iron-proxy adopt: %v (continuing)", err)
	} else {
		AdoptIronProxies(ctx, a.cfg, a.sup, a.vms, routes, procs, addresses)
	}

	// Bind the LAN listener if the adopt pass recovered any ExposeHost
	// routes — otherwise a recovered project's LAN dispatch would stay
	// dark until the next `devm reconcile` or `devm shell` re-applies
	// its routes. A bind failure (port taken) retries on the next
	// Apply/Remove reconcile.
	if err := reconcileLAN(ctx, a.proxy, routes, lanDispatchPort); err != nil {
		daemonlog.Errorf(ctx, "host: startup LAN reconcile: %v", err)
	}

	// Reap softnet processes left behind by a daemon that crashed or was
	// killed mid-project — see ReapOrphanSoftnets. Runs in the
	// background.
	ReapOrphanSoftnets(ctx, a.cfg)

	// Rehydrate softnetState for every project the adopt pass recovered
	// and re-push its expose map. It walks ironProxyState, which the
	// adopt pass just populated.
	discoverSoftnet(ctx, a.cfg)

	// Give every project with a state snapshot a cache row, and restore
	// the cache fields startVM writes once and no watchdog check
	// reconciles: without MacCwd, every guest passthrough request of
	// a running project answers 412 "project not started".
	seedCacheRows(a.cfg, cache)
	rehydrateCacheFromStateSnapshots(ctx, a.cfg, cache, ironProxyState.keys())

	// An adopted iron-proxy has no restart and no crash callback: its
	// exit is recorded in the cache the moment it happens, so status
	// reports it missing then, not at the next watchdog pass. Told only
	// now, once every adopted project has a cache row; an exit before
	// this is told here.
	a.sup.OnAdoptedExit(a.adoptedExit)

	// RunOnce returns no error, only a drift count: each check logs its
	// own errors and the watchdog actor retries every
	// daemon.StateWatchdogInterval regardless.
	warmupCtx, warmupCancel := context.WithTimeout(ctx, warmupTimeout)
	a.watchdog.RunOnce(warmupCtx)
	warmupCancel()

	// Surface devm VMs the daemon has lost track of — their softnets
	// squat pool IP binds invisibly. tart list can take seconds.
	go reportOrphanVMs(ctx, a.cfg, a.vms)

	// A start the previous daemon died in the middle of is cleaned up
	// before anything can start the project again, and before the
	// listeners below are bound again: the cleanup stops the VM and
	// unbinds its IP, which must then have nothing listening on it.
	recovered, err := recoverInterruptedStarts(ctx, a.starter)
	if err != nil {
		daemonlog.Errorf(ctx, "start recovery: %v (continuing)", err)
	}

	ids := projectsToRebind(ironProxyState.keys(), recovered)
	var unaddressed []string
	for _, id := range ids {
		ctx := daemonlog.WithProject(ctx, id)
		info, ok := ironProxyState.get(id)
		if !ok {
			continue
		}
		if info.ProjectIP == "" {
			if row, ok := cache.ProjectRow(id); ok && row.VMState == VMRunning {
				unaddressed = append(unaddressed, id)
			}
			continue
		}
		a.bindGuestAPI(ctx, cache, id)
		go rebindProjectListeners(ctx, a.proxy, a.cfg, id, info.ProjectIP, a.ntpPort)
	}
	slices.Sort(unaddressed)
	if len(unaddressed) > 0 {
		daemonlog.Infof(ctx, "adopt: running with no address, waiting for one: %v", unaddressed)
	}
	return unaddressed
}

// bindGuestAPI binds project's guest-API listener again after a
// restart and re-pushes softnet's forward-target map to it. Softnet
// child processes stay alive with their old forward-target ports
// pointing at the dead daemon's listeners otherwise, and every guest
// call returns connection-refused until `devm stop && devm start`.
//
// It runs before rebindProjectListeners: that pins GuestAPIPort into
// ironProxyState before rebindProjectListeners does its own
// read-modify-write (guest-origin ports). projectInfoStore's get +
// modify + put is not atomic across callers, so the fast write first
// keeps rebindProjectListeners from clobbering GuestAPIPort with zero
// when it writes back.
// ctx is the daemon's lifetime, carrying project.
func (a *hostAdopter) bindGuestAPI(ctx context.Context, cache *StateCache, project string) {
	if err := bindSoftnetListenersForAdopt(ctx, a.cfg, cache, a.tr, a.locks, a.starts, a.recipes, a.pops, project, a.ntpPort); err != nil {
		daemonlog.Errorf(ctx, "host: adopt-rebind softnet listeners for %s: %v", project, err)
	}
}

// SetProjectAddress moves a running project to the request's address,
// off the one it holds if it holds one: its listeners, expose map and
// routes come up on it, and its own sshd is confirmed to answer there.
// Every answer carries the settle revision, read once the move has made
// its last write.
func (s *hostService) SetProjectAddress(_ context.Context, req *hostv1.SetProjectAddressRequest) (*hostv1.SetProjectAddressResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidProjectName(project); err != nil {
		return nil, s.watch.settledStatus(status.Error(codes.InvalidArgument, err.Error()))
	}
	if err := checkProjectIP(req.GetProjectIp()); err != nil {
		return nil, s.watch.settledStatus(err)
	}
	if err := s.adopter.setAddress(s.watch, project, req.GetProjectIp()); err != nil {
		return nil, s.watch.settledStatus(err)
	}
	return &hostv1.SetProjectAddressResponse{SettledRevision: s.watch.revision()}, nil
}

// setAddress is SetProjectAddress under project's lock, against stores'
// cache and routes.
func (a *hostAdopter) setAddress(stores *watchHub, project, ip string) error {
	ctx := daemonlog.WithProject(a.life, project)
	unlock := a.locks.Lock(project)
	defer unlock()

	info, hasInfo := ironProxyState.get(project)
	row, hasRow := stores.cache.ProjectRow(project)
	if !hasInfo || !hasRow || row.VMState != VMRunning {
		return status.Errorf(codes.FailedPrecondition, "%s is not running", project)
	}
	snap, err := ReadStateSnapshot(a.cfg, project)
	if err != nil {
		return status.Errorf(codes.Internal, "set the address of %s: %v", project, err)
	}
	if snap == nil {
		return status.Errorf(codes.FailedPrecondition, "%s is running but devm never finished provisioning it, so there is no applied config to bring up on an address", project)
	}
	hostPub, err := projectHostPub(a.cfg, project)
	if err != nil {
		return status.Errorf(codes.Internal, "set the address of %s: %v", project, err)
	}
	fail := func(what string, err error) error {
		return status.Errorf(codes.Internal, "move %s to %s: %s: %v", project, ip, what, err)
	}

	if err := dropUserRoutesFn(ctx, stores.routes, a.proxy, project); err != nil {
		return fail("drop its routes", err)
	}
	if info.ProjectIP != "" {
		// What is bound for the old address goes while the address is
		// still the project's, as a stop gives it up.
		a.closeAddressListeners(project)
		stores.routes.Remove(project)
	}
	bindProjectIP(project, ip)
	// A move that fails past this point is undone, so the project is
	// left with no address: the host reports it unbound and the
	// operator releases ip. The caller logs the failure.
	failMoved := func(what string, err error) error {
		a.undoMove(ctx, stores.routes, project)
		return fail(what, err)
	}
	// The guest-API listener is bound without a push of its own: the
	// rebind's FORWARDING push below carries its port with the
	// guest-origin ports, as the one push the project gets.
	if err := bindGuestAPIListener(a.cfg, stores.cache, a.tr, a.locks, a.starts, a.recipes, a.pops, project); err != nil {
		return failMoved("bind its guest-API listener", err)
	}
	if st := rebindProjectListeners(ctx, a.proxy, a.cfg, project, ip, a.ntpPort); st.State != wire.RebindOK {
		return failMoved("bind its listeners", errors.New(st.LastError))
	}
	if err := pushExposeMap(project, computeExposeMap(snap.Cfg, ip)); err != nil {
		return failMoved("push its expose map", err)
	}
	if err := installProjectRoutes(ctx, a.cfg, stores.routes, a.proxy, project, ip, snap.Cfg); err != nil {
		return failMoved("install its routes", err)
	}
	if err := verifySSHHostKey(sshVerifyAddr(ip), hostPub, sshVerifyTimeout); err != nil {
		return failMoved("verify its ssh host key", err)
	}
	daemonlog.Infof(ctx, "address: %s: moved to %s", project, ip)
	return nil
}

// undoMove takes back a move of project that failed after its address
// was bound: it closes the listeners the move bound, as a stop does,
// takes back the expose map the move may have pushed, so softnet
// exposes the project on no address, then drops every route the move
// installed, all of which dial the address, before clearing the
// address.
func (a *hostAdopter) undoMove(ctx context.Context, routes *route.Routes, project string) {
	a.closeAddressListeners(project)
	if err := pushExposeMap(project, []softnet.ExposePort{}); err != nil {
		daemonlog.Errorf(ctx, "address: %s: take back its expose map: %v (continuing the rollback)", project, err)
	}
	exposeClaims.release(project)
	routes.Remove(project)
	unbindProjectIPAndRoutes(ctx, routes, a.proxy, project)
}

// closeAddressListeners closes project's guest-origin, ssh-jump
// and guest-API listeners and forgets their ports, the ssh-jump pair's
// among the Mac ports the guest may reach.
func (a *hostAdopter) closeAddressListeners(project string) {
	jump := a.proxy.ProjectSnapshot(project)
	a.proxy.StopProjectListeners(project)
	closeGuestAPIListener(project)
	if info, ok := ironProxyState.get(project); ok {
		info.GuestHTTPPort, info.GuestHTTPSPort, info.GuestAPIPort = 0, 0, 0
		info.MacPorts = slices.DeleteFunc(slices.Clone(info.MacPorts), func(port int) bool {
			return port == jump.JumpPort || port == jump.BridgePort
		})
		ironProxyState.put(project, info)
	}
}

// projectHostPub is project's managed ssh host key, which its guest
// sshd presents.
func projectHostPub(cfg identity.Config, project string) ([]byte, error) {
	_, pub, err := sshkeys.EnsureProjectHostKey(cfg, project)
	if err != nil {
		return nil, fmt.Errorf("ensure project ssh host key: %w", err)
	}
	return pub, nil
}

// rebindProjectListeners binds one project's host listeners: the
// guest-origin pair and, for an ssh-enabled project, the devm-jump +
// agent-bridge pair. It then re-pushes FORWARDING so softnet learns the
// fresh ports: after a restart, this is the push that brings softnet
// its guest-origin targets (discoverSoftnet pushes none). Returns the
// RebindStatus (also recorded on proxy); RebindOK means every one of
// those listeners is bound. One attempt: the binds are loopback
// listens and the ssh config, neither of which a retry would change.
// The re-push is best-effort: logged on failure rather than folded into
// the returned RebindStatus. Called concurrently, one goroutine per
// recovered project. The browser listeners are not the host's.
func rebindProjectListeners(ctx context.Context, proxy *ProxyServer, cfg identity.Config, projectID, projectIP string, ntpPort int) wire.RebindStatus {
	proxy.RecordRebindStatus(projectID, wire.RebindStatus{State: wire.RebindPending, Attempts: 1})
	fail := func(err error) wire.RebindStatus {
		s := wire.RebindStatus{State: wire.RebindFailed, Attempts: 1, LastError: err.Error()}
		proxy.RecordRebindStatus(projectID, s)
		daemonlog.Errorf(ctx, "host: rebind: project %s FAILED: %v", projectID, err)
		return s
	}
	guestHTTPPort, guestHTTPSPort, err := proxy.StartGuestOriginListeners(projectID, projectIP)
	if err != nil {
		return fail(fmt.Errorf("guest-origin listeners: %w", err))
	}
	if info, ok := ironProxyState.get(projectID); ok {
		info.GuestHTTPPort = guestHTTPPort
		info.GuestHTTPSPort = guestHTTPSPort

		// Rebind this project's devm-jump + agent-bridge listeners for
		// ssh-enabled projects. Must land BEFORE the setPolicy push
		// below so endpointFrom's info.MacPorts read (via
		// macPortsForProject in peers.go) picks up the fresh jump +
		// bridge ports.
		if err := rebindSSHJump(ctx, proxy, cfg, projectID, &info); err != nil {
			return fail(err)
		}

		ironProxyState.put(projectID, info)
		if sock, ok := softnetState.get(projectID); ok {
			if err := newSoftnetClient(projectID, sock).setPolicy("FORWARDING", endpointFrom(projectID, info, ntpPort, cfg.TLD)); err != nil {
				daemonlog.Errorf(ctx, "host: guest-origin re-push for %s: %v", projectID, err)
			}
		}
		// Fan the fresh ports out to every project that lists me as a
		// peer: their softnet pulls peer-hairpin targets from
		// endpointFrom, which reads the just-updated GuestHTTP(S)Port
		// out of ironProxyState.
		propagatePeerRebind(ctx, projectID, ntpPort, cfg.TLD)
	}
	s := wire.RebindStatus{State: wire.RebindOK, Attempts: 1}
	proxy.RecordRebindStatus(projectID, s)
	return s
}

// rebindSSHJump reads this project's state snapshot, and if its
// cfg.ssh list is non-empty, re-resolves the ssh targets,
// re-verifies known_hosts, and re-binds the devm-jump + agent-bridge
// listeners via applySSHJumpBind. On success, refreshes info.MacPorts
// so the caller's upcoming ironProxyState.put carries the newly bound
// jump + bridge ports into the softnet FORWARDING push that follows
// (endpointFrom reads info.MacPorts).
//
// A missing or nil-SSH snapshot is a no-op. A bad `ssh -G` resolution,
// a missing known_hosts entry, or a bind failure returns the error
// unchanged — the brief's plan says loud-fail at rebind for a user
// config error since the retry loop above can't repair it.
func rebindSSHJump(ctx context.Context, proxy *ProxyServer, cfg identity.Config, projectID string, info *projectInfo) error {
	snap, err := ReadStateSnapshot(cfg, projectID)
	if err != nil {
		return fmt.Errorf("ssh rebind: read snapshot: %w", err)
	}
	if snap == nil || snap.Cfg.SSH == nil || len(*snap.Cfg.SSH) == 0 {
		return nil
	}
	if err := applySSHJumpBind(proxy, cfg.RuntimeDir(), snap.Cfg, info); err != nil {
		return fmt.Errorf("ssh rebind: %w", err)
	}
	return nil
}

package host

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/mdubb86/devm/internal/wire"
)

// GroundTruth is the test-injection seam for watchdog checks. Each
// check reads only the methods it needs, so a fake in a test can
// provide the minimal set. Populated in full by the real impl below.
type GroundTruth interface {
	IronProxyHealth(ctx context.Context, projectID string) wire.ProxyHealth
	RespawnIronProxy(ctx context.Context, projectID string) (respawned bool, err error)
	LockProject(projectID string) (unlock func())
	// TryLockProject takes projectID's lock if it is free, without
	// waiting.
	TryLockProject(projectID string) (unlock func(), ok bool)

	MutagenLockPID(dataDir string) (int, error)
	RespawnMutagenDaemon(ctx context.Context) error
	MutagenDataDir() string
	KnownProjectNames() []string

	// MutagenSessions lists the sessions selector selects (every session
	// when it is empty).
	MutagenSessions(ctx context.Context, selector string) ([]mutagen.SyncSession, error)
	PauseMutagenSession(ctx context.Context, id string) error
	TerminateMutagenSession(ctx context.Context, id string) error
	// AppliedSessionEntities returns the entities projectID's sessions
	// were last set up for, config-sync among them: what the start or
	// live reconcile that last set them up applied.
	AppliedSessionEntities(projectID string) ([]string, error)
	// StartInFlight reports whether a start is provisioning projectID
	// now: it holds the project from before it sets the sessions up
	// until it has written the baseline.
	StartInFlight(projectID string) bool
	// VMRestartsOnExit reports whether the supervisor runs projectID's
	// VM again on its own when it stops (supervisor.RestartsOnExit).
	VMRestartsOnExit(projectID string) bool

	TartList(ctx context.Context) ([]tart.VM, error)

	ApproveState(projectID, macCwd string) (ApproveStateSummary, error)

	ProxyListenerHealth(ctx context.Context, projectID string) bool
	RespawnProxyListeners(ctx context.Context, projectID string) error
}

// RealGroundTruth is the production implementation. Each method is
// filled in by its owning check's task; unimplemented methods panic
// so a wiring mistake surfaces immediately in dev. Locks must be set
// to the daemon's shared *ProjectLocks (host_runner.go) — RespawnIronProxy
// takes the per-project reconcile lock so a watchdog respawn can't
// race a concurrent startVM, reconcile or stopVM. Cache must
// be the daemon's StateCache: RespawnIronProxy reads it under that
// lock to decide whether the project is still meant to run. NtpPort is the
// daemon's embedded NTP server port, needed by RespawnProxyListeners
// to re-build softnet's forward-targets endpoint when it re-pushes
// FORWARDING after rebinding the guest-origin pair.
type RealGroundTruth struct {
	Cfg     identity.Config
	Tart    *tart.Tart
	Sup     *supervisor.Supervisor
	Proxy   *ProxyServer
	Locks   *ProjectLocks
	Cache   *StateCache
	NtpPort int
	// Starts is the daemon's record of running starts.
	Starts *StartStopRegistry
}

func (g *RealGroundTruth) IronProxyHealth(ctx context.Context, projectID string) wire.ProxyHealth {
	return ComputeProxyHealth(g.Cfg, g.Sup, g.Proxy, projectID)
}

func (g *RealGroundTruth) RespawnIronProxy(ctx context.Context, projectID string) (bool, error) {
	return RespawnDeadIronProxy(ctx, g.Cfg, g.Sup, g.Proxy, g.Cache, projectID, g.Locks, g.Starts)
}

func (g *RealGroundTruth) LockProject(projectID string) func() {
	return g.Locks.Lock(projectID)
}

func (g *RealGroundTruth) TryLockProject(projectID string) (func(), bool) {
	return g.Locks.TryLock(projectID)
}

func (g *RealGroundTruth) mutagenCLI() (*mutagen.CLI, error) {
	bin, err := mutagenEnsureFn(g.Cfg.RuntimeDir())
	if err != nil {
		return nil, fmt.Errorf("mutagen: extract binary: %w", err)
	}
	return NewMutagenCLI(g.Cfg, bin, nil), nil
}

func (g *RealGroundTruth) MutagenSessions(ctx context.Context, selector string) ([]mutagen.SyncSession, error) {
	cli, err := g.mutagenCLI()
	if err != nil {
		return nil, err
	}
	return cli.SyncList(ctx, selector)
}

func (g *RealGroundTruth) PauseMutagenSession(ctx context.Context, id string) error {
	cli, err := g.mutagenCLI()
	if err != nil {
		return err
	}
	return cli.SyncPause(ctx, id)
}

func (g *RealGroundTruth) TerminateMutagenSession(ctx context.Context, id string) error {
	cli, err := g.mutagenCLI()
	if err != nil {
		return err
	}
	return cli.SyncTerminate(ctx, id)
}

func (g *RealGroundTruth) VMRestartsOnExit(projectID string) bool {
	return g.Sup.RestartsOnExit(supervisor.Key{ProjectID: projectID, Role: supervisor.RoleVM})
}

// AppliedSessionEntities reads the entities from projectID's baseline
// (StateSnapshot.ExpectedSessionLabels), which volumeSync and a
// live reconcile update, under the project lock, as they set the
// sessions up. A project with no baseline, or one that records no
// entities, is a *NoAppliedSessionEntitiesError.
func (g *RealGroundTruth) AppliedSessionEntities(projectID string) ([]string, error) {
	snap, err := ReadStateSnapshot(g.Cfg, projectID)
	if err != nil {
		return nil, err
	}
	if snap == nil {
		return nil, &NoAppliedSessionEntitiesError{Project: projectID, Reason: "it has no baseline"}
	}
	if snap.ExpectedSessionLabels == nil {
		return nil, &NoAppliedSessionEntitiesError{Project: projectID, Reason: "its baseline records no session entities"}
	}
	return snap.ExpectedSessionLabels, nil
}

func (g *RealGroundTruth) StartInFlight(projectID string) bool {
	return g.Starts.startActive(projectID)
}

// NoAppliedSessionEntitiesError is a project whose applied session
// entities the daemon does not hold.
type NoAppliedSessionEntitiesError struct {
	Project string
	Reason  string
}

func (e *NoAppliedSessionEntitiesError) Error() string {
	return fmt.Sprintf("project %s's applied session entities are unknown: %s", e.Project, e.Reason)
}

func (g *RealGroundTruth) MutagenLockPID(dataDir string) (int, error) {
	return MutagenLockPIDForWatchdog(dataDir)
}

func (g *RealGroundTruth) RespawnMutagenDaemon(ctx context.Context) error {
	return RespawnMutagenForWatchdog(ctx, g.Cfg, g.Sup)
}

func (g *RealGroundTruth) MutagenDataDir() string {
	return MutagenDataDirForWatchdog(g.Cfg)
}

func (g *RealGroundTruth) KnownProjectNames() []string {
	return KnownProjectNamesForWatchdog(g.Cfg)
}

func (g *RealGroundTruth) TartList(ctx context.Context) ([]tart.VM, error) {
	return g.Tart.List(ctx)
}

func (g *RealGroundTruth) ApproveState(projectID, macCwd string) (ApproveStateSummary, error) {
	return approveStateSummaryFromDisk(g.Cfg, projectID, macCwd)
}

// healthProbeClient is the watchdog's HTTP client for probing a
// project's devm serve through softnet's ingress (ProxyListenerHealth).
// Short timeout and no redirect following — nothing behind /v1/health
// legitimately redirects, so a probe that can't complete in 2s or
// that redirects is unhealthy.
//
// Its own Transport (not http.DefaultTransport) with a per-host idle
// pool of 1 and a 30s idle timeout keeps a growing project count from
// piling up long-lived idle connections in the shared default pool.
// ProxyListenerHealth drains each response body before Close so the
// one pooled connection is eligible for reuse.
var healthProbeClient = &http.Client{
	Timeout: 2 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
	Transport: &http.Transport{
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 1,
		IdleConnTimeout:     30 * time.Second,
	},
}

// proxyListenerProbePort is the port ProxyListenerHealth reaches devm
// serve on. A var so a test can point it at a fake.
var proxyListenerProbePort = route.DevmServePort

// proxyHealthProbeResponse mirrors the field this probe needs from
// cmd/gdevm's healthResponse (package main there, unimportable here).
type proxyHealthProbeResponse struct {
	OK bool `json:"ok"`
}

// ProxyListenerHealth probes projectID's devm serve on its project IP
// at route.DevmServePort, which softnet's ingress forwards into the guest,
// with the Host header of its reserved _devm.<project>.<tld> route. It
// reaches no browser listener: those are the operator's, and the
// operator checks them. Any transport error, non-200 status, or a body
// that doesn't decode to {"ok":true} counts as unhealthy.
func (g *RealGroundTruth) ProxyListenerHealth(ctx context.Context, projectID string) bool {
	info, ok := ironProxyState.get(projectID)
	if !ok || info.ProjectIP == "" {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(info.ProjectIP, strconv.Itoa(proxyListenerProbePort))+"/v1/health", nil)
	if err != nil {
		return false
	}
	req.Host = "_devm." + projectID + "." + g.Cfg.TLD
	resp, err := healthProbeClient.Do(req)
	if err != nil {
		return false
	}
	defer func() {
		// Drain to EOF before Close so the transport can reuse the
		// underlying connection instead of opening a fresh one per probe.
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var body proxyHealthProbeResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return false
	}
	return body.OK
}

// RespawnProxyListeners tears down and rebinds projectID's host
// listeners: its guest-origin ephemeral pair and, for an ssh-enabled
// project, its devm-jump + agent-bridge pair. Used by
// ProxyListenerCheck when a health probe fails twice in a row (see
// watchdog_check_proxy_listener.go). The browser :80/:443 pair is the
// operator's and is not touched.
//
// The fresh guest-origin pair has new ports, so this re-pushes
// FORWARDING to softnet with them; otherwise softnet would keep
// pointing at ports the daemon no longer accepts on, and the in-guest
// hairpin (DNS → 192.0.2.2 → softnet → vsock → Mac-side guest-origin)
// would stay broken until the next startVM. It mirrors the sequence
// rebindProjectListeners runs on the daemon-restart recovery path.
//
// Takes the per-project reconcile lock so a watchdog respawn can't
// race a concurrent stopVM: stopVM holds the same lock across its
// whole teardown sequence (StopProjectListeners, IP release, and
// ironProxyState.del — vm.go), so re-checking ironProxyState under
// this lock is guaranteed to observe either the pre-stop state or the
// fully-torn-down state, never a state in between.
func (g *RealGroundTruth) RespawnProxyListeners(ctx context.Context, projectID string) error {
	unlock := g.Locks.Lock(projectID)
	defer unlock()

	info, ok := ironProxyState.get(projectID)
	if !ok || info.ProjectIP == "" {
		// The project was torn down (or never had a claimed IP) while
		// we waited for the lock — nothing to respawn.
		return nil
	}

	g.Proxy.StopProjectListeners(projectID)
	guestHTTPPort, guestHTTPSPort, err := g.Proxy.StartGuestOriginListeners(projectID, info.ProjectIP)
	if err != nil {
		return fmt.Errorf("guest-origin rebind: %w", err)
	}
	info.GuestHTTPPort = guestHTTPPort
	info.GuestHTTPSPort = guestHTTPSPort

	// If cfg.ssh is non-empty, re-bind devm-jump + agent-
	// bridge too and refresh info.MacPorts so the softnet FORWARDING
	// re-push below admits the fresh ports. Unlike the rebind path
	// (which fails loud), a resolve / known_hosts failure here only
	// logs — Mac ssh state may have drifted since the project was
	// configured, and a watchdog respawn must not strand the rest of
	// the proxy pair.
	if snap, serr := ReadStateSnapshot(g.Cfg, projectID); serr != nil {
		daemonlog.Errorf(ctx, "host: sshjump respawn: read snapshot for %s: %v", projectID, serr)
	} else if snap != nil && snap.Cfg.SSH != nil && len(*snap.Cfg.SSH) > 0 {
		if err := applySSHJumpBind(g.Proxy, g.Cfg.RuntimeDir(), snap.Cfg, &info); err != nil {
			daemonlog.Errorf(ctx, "host: sshjump respawn: project %s: %v", projectID, err)
		}
	}

	ironProxyState.put(projectID, info)

	sock, ok := softnetState.get(projectID)
	if !ok {
		// Project has guest-origin listeners rebuilt but no softnet
		// control socket on record — the Mac-side state is consistent
		// (the next softnet discover will push the fresh targets); the
		// watchdog pass can move on.
		return nil
	}
	if err := newSoftnetClient(projectID, sock).setPolicy("FORWARDING", endpointFrom(projectID, info, g.NtpPort, g.Cfg.TLD)); err != nil {
		return fmt.Errorf("softnet forwarding re-push: %w", err)
	}
	return nil
}

var _ GroundTruth = (*RealGroundTruth)(nil)

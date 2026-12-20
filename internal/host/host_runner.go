package host

import (
	"context"
	"fmt"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/devmca"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/secret"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/mdubb86/devm/internal/wire"
)

// Actor is one of the daemon's long-running goroutines: Run runs until
// it is done or Interrupt is called, and Interrupt makes Run return.
type Actor struct {
	Run       func() error
	Interrupt func(error)
}

// Host is the daemon's host half, built but not yet running: the host
// API it serves (Service) and its goroutines (Actors). Only the host
// API reaches it from the operator.
type Host struct {
	life       context.Context
	cfg        identity.Config
	tr         *tart.Tart
	cache      *StateCache
	locks      *ProjectLocks
	starts     *StartStopRegistry
	proxy      *ProxyServer
	ntp        *NTPServer
	sw         *StateWatchdog
	mutagenBin string
	svc        *hostService
}

// NewHost builds the host half of the daemon for identity cfg and build
// build. ctx is the daemon's lifetime: the host's adopt keeps what it
// adopts running until it ends, and the host's actors stop with it. The
// state watchdog checks every watchdogInterval.
func NewHost(ctx context.Context, cfg identity.Config, build wire.Build, watchdogInterval time.Duration) (*Host, error) {
	// tart wrapper — daemon-scoped singleton, needed immediately below
	// for orphan GC and later for VM lifecycle endpoints (Ship 4) and
	// the adopt pass.
	tr := tart.New()

	// Orphan GC — before any adopt pass runs. AdoptIronProxies only
	// stops orphaned processes it discovers via `ps`; a project whose
	// iron-proxy process is already dead but whose state file survives
	// is invisible to that pass and would otherwise sit in StateDir
	// forever, rehydrated every boot and respawned by the watchdog every
	// tick. See GCOrphanedProjects. Best-effort: a `tart list` failure
	// here must never block daemon startup — GCOrphanedProjects already
	// fails closed (does nothing) on that error, so this only logs it.
	if err := GCOrphanedProjects(ctx, cfg, tr); err != nil {
		daemonlog.Errorf(ctx, "host: orphan gc: %v", err)
	}

	// The guest CA generates its root on first launch, persists, reloads
	// later. Its files must exist before any project starts: iron-proxy
	// reads them directly.
	guestCA, err := devmca.LoadOrGenerateGuest(cfg)
	if err != nil {
		return nil, fmt.Errorf("guest ca: %w", err)
	}

	// Wire the daemon-wide policy authority to the on-disk secret
	// store so the egress gate can check path-substituted secret
	// values. The gate only reads it; the host API's secret calls
	// write the same store through their own backend.
	secrets := secret.NewFileBackend(cfg.SecretsDir())
	policyAuthority.UseSecretBackend(secrets)
	daemonlog.Infof(ctx, "policy: secret backend wired (%s)", cfg.SecretsDir())

	// Routes table — empty on startup; CLI populates via admin API.
	routes := route.New(cfg.TLD)

	// StateCache — the daemon's single authoritative in-memory model
	// of every project's state. Built here, with the route table, so
	// the host's Watch hub is told of every write to them and to
	// ironProxyState from the first.
	cache := NewStateCache()
	cache.SetBuild(build)
	hub := watchStores(cache, routes, ironProxyState)

	// The host's listeners: each running project's guest-origin,
	// ssh-jump and agent-bridge listeners, and the LAN listener.
	proxy := NewProxyServer(cfg, routes, guestCA)

	// Wire devmbundle.SSHEnricher so every BuildInputFor call picks up
	// SSH client config, jump key, known_hosts and agent-bridge unit
	// bytes for projects whose cfg.ssh is non-empty. The closure
	// captures proxy — BuildInputFor itself lives in a package that
	// can't import host, so passing a *ProxyServer would create
	// a cycle.
	BindSSHBundleEnricher(proxy)

	// VM lifecycle endpoints (Ship 4). Supervisor and tart wrapper (tr,
	// constructed above for orphan GC) are daemon-scoped singletons;
	// the supervisor manages the per-project VM processes and survives
	// across CLI invocations.
	sup := supervisor.New()
	// Per-project mutex for every state-mutating VM endpoint (start,
	// stop, teardown, reconcile). Serializes concurrent same-project
	// calls inside the daemon instead of relying on the CLI-side flock.
	locks := NewProjectLocks()

	// SNTP responder — one daemon-wide instance, bound eagerly so startVM
	// (and the host's adopt) know the port when they build a softnet
	// endpoint. Under ENFORCED policy, softnet forwards the guest's
	// outbound UDP:123 (timesyncd) to this port; we answer from the host's
	// wall clock. This is what heals guest-clock drift after a Mac sleep —
	// external NTP isn't reachable because our egress firewall doesn't
	// proxy UDP, but the Mac itself is always time-correct. Bound ahead of
	// the host's adopt so its port is ready for the restart rebind.
	ntp, err := NewNTPServer()
	if err != nil {
		return nil, fmt.Errorf("start ntp responder: %w", err)
	}

	// Install the tart-mutagen-ssh shim before the mutagen daemon starts —
	// SpawnMutagen points MUTAGEN_SSH_PATH at this directory, so it must
	// exist before AdoptMutagenDaemon spawns or respawns the daemon
	// below. Not best-effort: the mutagen daemon can't reach the guest
	// over the tart transport without it.
	sshDir, err := EnsureTartMutagenSSH(cfg)
	if err != nil {
		return nil, fmt.Errorf("mutagen ssh shim: %w", err)
	}
	daemonlog.Infof(ctx, "mutagen: shim installed at %s", sshDir)

	// Adopt (or spawn) the mutagen daemon. Unlike iron-proxy, mutagen is
	// a single daemon-wide process, not per-project — it's adopted here,
	// ahead of the host's per-project adopt, since no project state
	// depends on it. Best-effort: a failure (e.g. lsof missing)
	// shouldn't block daemon startup; the watchdog actor retries.
	//
	// The cache is not passed: the host adopt's synchronous warmup pass
	// reconciles the PID this adopt sets, so the cache is warm before
	// the HTTP server accepts its first connection either way.
	if err := AdoptMutagenDaemon(ctx, cfg, sup, nil); err != nil {
		daemonlog.Errorf(ctx, "mutagen adopt: %v (continuing)", err)
	}

	// mutagen binary for the mutagen-monitor actor. Calling
	// mutagenEnsureFn again here is cheap — it's idempotent and the
	// adopt pass above may not have reached it if AdoptMutagenDaemon
	// failed.
	mutagenBin, err := mutagenEnsureFn(cfg.RuntimeDir())
	if err != nil {
		return nil, fmt.Errorf("mutagen: extract binary for monitor: %w", err)
	}

	// A guest's /pop goes to the operator on the host's Watch stream.
	pops := newPopRequests(hub)
	ops := NewProjectOps(cfg, sup, tr, ntp.Port(), locks, proxy, routes, cache, pops)
	// RealGroundTruth wraps the daemon's singletons (tart, supervisor,
	// proxy) so each Check can observe reality without reaching for
	// daemon globals directly. Locks and Cache must be set —
	// RealGroundTruth.RespawnIronProxy takes the per-project reconcile
	// lock so a watchdog-driven respawn can't race a concurrent startVM,
	// reconcile or stopVM, and reads the cache under it; leaving either
	// nil nil-derefs on first drift.
	gt := &RealGroundTruth{
		Cfg: cfg, Tart: tr, Sup: sup, Proxy: proxy,
		Locks: locks, Cache: cache, NtpPort: ntp.Port(), Starts: ops.starts,
	}
	sw := NewStateWatchdog(cache, gt, newStateWatchdogChecks(), watchdogInterval)

	// The bundle fingerprint is read once: the build is set once above
	// and never changes while the daemon runs.
	starter := &startRunner{ops: ops, guest: ops.guest, ident: cfg, fingerprint: CurrentBundleFingerprint(cache)}

	// The host API. The host's adopt writes the stores through hub,
	// which watchStores hooked above.
	svc := &hostService{
		reg:     ops.starts,
		runner:  starter,
		stopper: &stopRunner{ops: ops, ident: cfg},
		reconciler: &reconciler{
			cfg: cfg, cache: cache, locks: locks, starts: ops.starts,
			apply: &realApplyLiver{tr: tr}, packages: &realPackagesApplier{tr: tr},
			tr: tr, sup: sup, proxy: proxy,
			ironProxy: ops, guest: ops.guest,
		},
		status:      &statusReader{ident: cfg, vms: ops, guest: ops.guest},
		secrets:     secrets,
		volumes:     &volumeLister{ident: cfg, locks: locks},
		purger:      &purger{ident: cfg, reg: ops.starts, locks: locks, vms: ops},
		recipes:     ops.recipes,
		configs:     &projectConfigs{ident: cfg, locks: locks},
		attach:      &attacher{ops: ops, guest: ops.guest},
		passthrough: &passthroughWindows{ident: cfg, locks: locks},
		approvals:   &approvals{ident: cfg, cache: cache, locks: locks},
		proposals:   &proposals{ident: cfg, cache: cache},
		vms:         ops,
		agentSock:   proxy,
		snapshots:   &snapshotCalls{ident: cfg, tr: tr},
		statusAll:   &statusAllReader{ident: cfg, vms: tr, cache: cache, starts: ops.starts},
		watch:       hub,
		pops:        pops,
		adopter: &hostAdopter{
			life: ctx, cfg: cfg, sup: sup, tr: tr, vms: tr, proxy: proxy,
			ntpPort: ntp.Port(), locks: locks, starts: ops.starts,
			recipes: ops.recipes, pops: pops, starter: starter, watchdog: sw,
			adoptedExit: adoptedExitHandler(cache, gt),
			discover: func(ctx context.Context) ([]DiscoveredIronProxy, error) {
				return DiscoverIronProxies(ctx, cfg)
			},
		},
	}
	return &Host{
		life: ctx, cfg: cfg, tr: tr, cache: cache, locks: locks, starts: ops.starts,
		proxy: proxy, ntp: ntp, sw: sw, mutagenBin: mutagenBin, svc: svc,
	}, nil
}

// Service is the host API, for the daemon to serve to its operator.
func (h *Host) Service() hostv1.HostServiceServer {
	return h.svc
}

// catchUpActor runs sweep, the bundle drift catchup, once within life:
// a VM left running while the daemon was upgraded still has the
// previous build's devm / env-template bytes. It runs alongside
// serving, so a slow guest never holds the daemon's socket closed.
// Once sweep is done the actor waits for life or its interrupt, as an
// actor that returned would end the daemon; the interrupt ends sweep's
// context.
func catchUpActor(life context.Context, sweep func(context.Context)) Actor {
	ctx, cancel := context.WithCancel(life)
	return Actor{
		Run: func() error {
			sweep(ctx)
			<-ctx.Done()
			return nil
		},
		Interrupt: func(error) { cancel() },
	}
}

// Actors are the host's goroutines: the SNTP responder, the state
// watchdog, the mutagen monitor and the bundle drift catchup. Each
// stops when the host's lifetime ends or it is interrupted.
func (h *Host) Actors() []Actor {
	// SNTP responder actor. The listener is already bound in NewNTPServer
	// so startVM could read the port immediately; here we start the read
	// loop.
	ntpCtx, cancelNTP := context.WithCancel(h.life)
	// State watchdog: reconciles the daemon's state cache against ground
	// truth every watchdog interval, respawning subsystems (iron-proxy, mutagen) whose
	// repair policy calls for it. See watchdog_check_*.go for each check.
	wCtx, cancelWatchdog := context.WithCancel(h.life)
	// Mutagen monitor subscriber: streams `mutagen sync monitor` and
	// reflects each session's real state into cache.MutagenHealth
	// within its own redraw cadence (seconds), rather than waiting for
	// the mutagen watchdog check's tick — which, after this actor
	// exists, only validates the daemon's own PID (see
	// watchdog_check_mutagen.go).
	monitorCtx, cancelMonitor := context.WithCancel(h.life)
	return []Actor{
		catchUpActor(h.life, func(ctx context.Context) {
			BundleDriftCatchup(ctx, h.cfg, h.cache, h.tr, h.locks, h.starts)
		}),
		{
			Run:       func() error { return h.ntp.Serve(ntpCtx) },
			Interrupt: func(error) { cancelNTP() },
		},
		{
			Run:       func() error { return h.sw.Run(wCtx) },
			Interrupt: func(error) { cancelWatchdog() },
		},
		{
			Run: func() error {
				subscribeMutagenMonitor(monitorCtx, h.mutagenBin, h.cfg, h.cache)
				return nil
			},
			Interrupt: func(error) { cancelMonitor() },
		},
	}
}

// StopAll closes the host's listeners, so a graceful daemon exit
// doesn't leak bound ports.
func (h *Host) StopAll() {
	h.proxy.StopAll()
}

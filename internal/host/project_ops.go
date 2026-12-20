package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/devmbundle"
	"github.com/mdubb86/devm/internal/devmca"
	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/recipes"
	"github.com/mdubb86/devm/internal/reconcile"
	"github.com/mdubb86/devm/internal/repohelpers"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/mdubb86/devm/internal/wire"
)

// ProjectOps is the daemon's per-project operations — start, stop,
// provisioning, iron-proxy apply — as functions. The HTTP handlers
// decode a request, call one and encode its result. Each takes the
// project lock itself.
//
// ntpPort is the UDP port the daemon's SNTP responder listens on; under
// ENFORCED policy, softnet forwards the guest's outbound UDP:123 to it
// so systemd-timesyncd resyncs from the host clock after a Mac sleep.
// Zero disables NTP forwarding (unit tests without an NTP responder).
// proxy, routes, cache and pops may be nil in tests that do not
// exercise the proxy lifecycle, routing, the state cache or a guest's
// /pop. starts is the daemon's record of running starts, recipes its
// recipes cache, pops the guests' /pop requests waiting on the
// operator.
type ProjectOps struct {
	cfg     identity.Config
	sup     *supervisor.Supervisor
	tr      *tart.Tart
	guest   guestexec.GuestExec
	ntpPort int
	locks   *ProjectLocks
	proxy   *ProxyServer
	routes  *route.Routes
	cache   *StateCache
	starts  *StartStopRegistry
	recipes *recipesCache
	pops    *popRequests
}

// NewProjectOps returns the operations RunService builds once and
// hands to the host.
func NewProjectOps(cfg identity.Config, sup *supervisor.Supervisor, tr *tart.Tart, ntpPort int, locks *ProjectLocks, proxy *ProxyServer, routes *route.Routes, cache *StateCache, pops *popRequests) *ProjectOps {
	return &ProjectOps{cfg: cfg, sup: sup, tr: tr, guest: tart.NewGuestExec(tr), ntpPort: ntpPort, locks: locks, proxy: proxy, routes: routes, cache: cache, starts: &StartStopRegistry{},
		recipes: newRecipesCache(cfg.RecipesCacheDir(), recipes.ReleasesURL()), pops: pops}
}

// ConflictError is a refusal the user resolves (FailedPrecondition,
// opStatus): the project is in a state the operation cannot proceed
// from. Err is the refusal.
type ConflictError struct{ Err error }

func (e *ConflictError) Error() string { return e.Err.Error() }
func (e *ConflictError) Unwrap() error { return e.Err }

// PreconditionError means something the user supplies is missing
// (FailedPrecondition, opStatus): a secret, a git origin, a start in
// progress.
type PreconditionError struct{ Err error }

func (e *PreconditionError) Error() string { return e.Err.Error() }
func (e *PreconditionError) Unwrap() error { return e.Err }

// BadRequestError means the config or request asks for something the
// daemon will not do (InvalidArgument, opStatus): a peer that names no
// known project, more memory or CPUs than the host has.
type BadRequestError struct{ Err error }

func (e *BadRequestError) Error() string { return e.Err.Error() }
func (e *BadRequestError) Unwrap() error { return e.Err }

// folderBindingError classifies a folder check's err: a folderRefusal is
// the user's to resolve; anything else is a daemon failure.
func folderBindingError(err error) error {
	if err == nil {
		return nil
	}
	var refusal folderRefusal
	if errors.As(err, &refusal) {
		return &ConflictError{Err: err}
	}
	return fmt.Errorf("folder record: %w", err)
}

// approvedConfigError classifies loadApprovedConfig's err: config files
// that differ from the approval, that devm will not read, or whose
// approval does not parse, are the user's to fix; anything else is a
// daemon failure.
func approvedConfigError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errApproveRequired) || errors.Is(err, config.ErrRefusedConfigFile) || errors.Is(err, errApprovedConfigInvalid) {
		return &ConflictError{Err: err}
	}
	return fmt.Errorf("approved config: %w", err)
}

// egressPolicyError classifies egressPolicy's err: a missing secret or a
// Mac cwd that cannot supply the primary repo's URL is the user's to
// fix; anything else is a daemon failure.
func egressPolicyError(err error) error {
	if err == nil {
		return nil
	}
	var missing *MissingSecretsError
	var noOrigin *repohelpers.NoOriginError
	if errors.As(err, &missing) || errors.As(err, &noOrigin) {
		return &PreconditionError{Err: err}
	}
	return err
}

// startConfig returns the config the start in progress recorded as
// being applied (WriteApplyingConfig) — the approved config startVM or
// applyIronProxy accepted — or a PreconditionError when no start
// is in progress. Provisioning reads it rather than re-checking
// approval, so a devm.yaml edit or a newer approval mid-start neither
// fails the start nor provisions a config the rest of it does not
// apply.
func startConfig(cfg identity.Config, step, project string) (*schema.Config, error) {
	applying, err := ReadApplyingConfig(cfg, project)
	if err != nil {
		return nil, fmt.Errorf("read config being applied: %w", err)
	}
	if applying == nil {
		return nil, &PreconditionError{Err: fmt.Errorf("%s: no start in progress for %s (no config being applied); run `devm start`", step, project)}
	}
	return applying, nil
}

// tearDownProject stops what a start brought up for name: its
// iron-proxy, listeners, guest-API listener, IP and routes, the VM and
// its softnet. stopVM runs it, and so does a startVM that fails after
// spawning the VM. destroy also forgets the project's egress policy.
func (o *ProjectOps) tearDownProject(stopCtx context.Context, name string, destroy bool) error {
	// Stop iron-proxy for this project first. Best-effort — if
	// it's not running, supervisor.Stop returns ErrNotFound which
	// we treat as success.
	key := supervisor.Key{ProjectID: name, Role: supervisor.RoleProxy}
	if err := o.sup.Stop(stopCtx, key); err != nil && !errors.Is(err, supervisor.ErrNotFound) {
		return fmt.Errorf("stop iron-proxy: %w", err)
	}
	// Close this project's guest-origin, ssh-jump and agent-bridge
	// listeners before unbinding its IP — the operator may hand an
	// unbound IP to another project's start, so this project must not
	// still be listening on it.
	if o.proxy != nil {
		o.proxy.StopProjectListeners(name)
	}
	closeGuestAPIListener(name)
	if destroy {
		policyAuthority.PurgeProject(name)
	} else {
		policyAuthority.StopServing(name)
	}
	unbindProjectIPAndRoutes(stopCtx, o.routes, o.proxy, name)
	ironProxyState.del(name)
	ironProxyClashes.clear(name)
	// Drop this project's outgoing peer declarations. Inverse edges
	// (where other projects list me as a peer) stay — they still
	// need to be told when I come back, which propagatePeerRebind
	// will handle at the next startVM.
	peersState.remove(name)
	// A stopped project frees its claimed host ports for other
	// projects to take.
	exposeClaims.release(name)

	// A VM the supervisor could not end may still be running: the
	// stop fails, so its caller never deletes the disk under it. Its
	// iron-proxy, listeners and IP are already gone, so the cache
	// records the iron-proxy missing: the watchdog reads a missing
	// iron-proxy the cache already records as missing as a stop, and
	// never spawns one for a project whose IP was released.
	if err := stopVMProcessFn(stopCtx, o.sup, o.tr, name); err != nil {
		if o.cache != nil {
			o.cache.SetIronProxyHealth(name, wire.ProxyHealth{Status: wire.ProxyMissing})
		}
		return fmt.Errorf("stop the VM: %w", err)
	}
	// Ask softnet to exit now that the guest is confirmed stopped and
	// its tart-run process confirmed terminated above. softnet is a
	// child `tart run --net-softnet` forks internally, not a process
	// the supervisor spawns/tracks itself (see startVM), so stopping
	// the VM's tart-run process does not reliably reach it — see
	// shutdownSoftnet. Signalling it here, rather than before
	// gracefulStopVM, means the guest keeps its network intact through
	// its own in-guest poweroff sequence instead of losing it mid-
	// shutdown (which stalled network-dependent systemd units and
	// pushed gracefulStopVM toward its full grace-period ceiling).
	shutdownSoftnet(stopCtx, name)
	softnetState.del(name)

	return nil
}

// startVM boots the project's VM from its approved config: clone if
// absent, size, spawn under the supervisor with a softnet NIC, then
// bring up its iron-proxy, listeners, guest API and routes. A failure
// after the VM is spawned rolls all of it back, as stopVM would.
func (o *ProjectOps) startVM(ctx context.Context, req VMStartRequest) (VMStartResponse, error) {
	unlock := o.locks.Lock(req.Name)
	defer unlock()

	// The folder belongs to the project set up or approved there; a
	// name the guest wrote into devm.yaml is refused.
	if err := folderBindingError(CheckFolderBinding(o.cfg, req.Name, req.MacCwd, DaemonFolderSkip)); err != nil {
		return VMStartResponse{}, err
	}
	// req.MacCwd is where devm.yaml lives — the cache isn't populated
	// with it until this start succeeds (see cache.SetMacCwd below), so
	// the approve gate reads the request field directly rather than
	// going through the cache. Nothing is approved here: a project with
	// no approval is refused until `devm approve`.
	//
	// Everything this start applies — egress policy, ingress, VM
	// resources, and the config the start provisions — comes from the
	// config parsed from the approved bytes, before anything touches
	// the VM.
	approved, err := loadApprovedConfig(o.cfg, req.Name, req.MacCwd)
	if err := approvedConfigError(err); err != nil {
		return VMStartResponse{}, err
	}
	// The config passed approval: the folder is this project's now
	// (a folder teardown released is bound again here).
	if err := folderBindingError(BindFolder(o.cfg, req.Name, req.MacCwd, DaemonFolderSkip)); err != nil {
		return VMStartResponse{}, err
	}
	if err := validatePeerServicesCrossProject(req.Name, approved.PeerServices, KnownProjectNamesForWatchdog(o.cfg)); err != nil {
		return VMStartResponse{}, &BadRequestError{Err: err}
	}
	allowList, bindings, err := egressPolicy(o.cfg, approved)
	if err := egressPolicyError(err); err != nil {
		return VMStartResponse{}, err
	}
	overrides, err := vmResources(approved)
	if err != nil {
		return VMStartResponse{}, err
	}

	// The cache row's approve state mirrors approve.Store; an approve
	// run while the project had no row (after a teardown) wrote only
	// the store, so the row this start creates is filled from it.
	// It is read here, next to the approve gate, so an I/O error
	// fails the start before the VM boots, but written only when the
	// row is created below. An approve that lands in between (it does
	// not take the project lock) is overwritten with this older
	// summary; the watchdog's next approve-state pass corrects it.
	approveSummary, err := approveStateSummaryFromDisk(o.cfg, req.Name, req.MacCwd)
	if err != nil {
		return VMStartResponse{}, fmt.Errorf("approve state: %w", err)
	}

	// A VM process the supervisor still holds for the project (one
	// that crashed and is waiting out its backoff, or that the
	// supervisor has already run again) is stopped with
	// stopVMProcess, as stopVM stops one, before any tart call touches
	// the VM: the supervisor can then no longer boot it under this
	// start.
	if o.sup.Status(supervisor.Key{ProjectID: req.Name, Role: supervisor.RoleVM}).Present {
		if err := stopVMProcess(context.WithoutCancel(ctx), o.sup, o.tr, req.Name); err != nil {
			return VMStartResponse{}, fmt.Errorf("stop the VM process the supervisor holds: %w", err)
		}
	}

	// Clone if absent.
	vms, err := o.tr.List(ctx)
	if err != nil {
		return VMStartResponse{}, fmt.Errorf("tart list: %w", err)
	}
	exists := false
	for _, vm := range vms {
		if vm.Name == req.Name {
			exists = true
			break
		}
	}
	if !exists {
		if err := o.tr.Clone(ctx, o.cfg.BaseImageName(), req.Name); err != nil {
			return VMStartResponse{}, fmt.Errorf("tart clone: %w", err)
		}
		// Apply a per-project disk override while the freshly-cloned
		// VM is still stopped (tart set --disk-size requires a stopped
		// VM). Grow-only and floor-validated in schema, so this is
		// never a shrink; equal size is a safe no-op. The guest
		// filesystem is grown after boot via the growpart inject below.
		if overrides.DiskGB != nil {
			if err := o.tr.SetDiskSize(ctx, req.Name, *overrides.DiskGB); err != nil {
				return VMStartResponse{}, fmt.Errorf("tart set --disk-size: %w", err)
			}
		}
	}

	// Memory and CPUs are set on every start, not just clone: a
	// changed or removed `memory:`/`cpu:` reconciles as
	// BucketRestartVM (VM stop + cold start, no reclone), so this VM
	// may already exist and just be stopped. tart set requires a
	// stopped VM, which holds here — startVM is only called against a
	// non-running sandbox.
	//
	// Reject an override the host can't satisfy before handing it to
	// tart, so the failure is a friendly 400 instead of a lower-level
	// tart error surfacing later in the clone/start pipeline.
	if overrides.MemoryMB != nil || overrides.CPUCount != nil {
		memBytes, cpus, err := hostCapacity()
		if err != nil {
			daemonlog.Errorf(ctx, "host: vm/start: host-capacity check skipped: %v", err)
		} else {
			hostMemMB := memBytes / (1024 * 1024)
			if overrides.MemoryMB != nil && uint64(*overrides.MemoryMB) > hostMemMB {
				return VMStartResponse{}, &BadRequestError{Err: fmt.Errorf("memory: %d MB exceeds host capacity (%d MB)", *overrides.MemoryMB, hostMemMB)}
			}
			if overrides.CPUCount != nil && uint32(*overrides.CPUCount) > cpus {
				return VMStartResponse{}, &BadRequestError{Err: fmt.Errorf("cpu: %d exceeds host count (%d)", *overrides.CPUCount, cpus)}
			}
		}
	}
	memoryMB, cpus := vmResourceTargets(overrides)
	if err := setVMResources(ctx, o.tr, req.Name, memoryMB, cpus); err != nil {
		return VMStartResponse{}, err
	}

	// Run options: softnet NIC, no graphics. softnet is the daemon's
	// sole egress path for every VM it launches. Volumes, repos and
	// extra mounts reach the guest through mutagen sync sessions
	// (SetupVolumesPhase), not VM shares.
	opts := tart.RunOpts{
		NoGraphics: true,
		NetSoftnet: true,
	}

	cmd, err := o.tr.Run(ctx, req.Name, opts)
	if err != nil {
		return VMStartResponse{}, fmt.Errorf("tart run prep: %w", err)
	}

	// softnet is a symlink to this same devm binary; tart run
	// --net-softnet resolves a binary literally named "softnet" on the
	// child's $PATH and dispatches to softnet mode via argv[0].
	// pexec builds the child env solely from cmd.Env (no implicit
	// parent inheritance), so PATH and the control-socket location
	// must be set here explicitly, starting from a full os.Environ().
	binDir, err := ensureSoftnetSymlink(o.cfg)
	if err != nil {
		return VMStartResponse{}, fmt.Errorf("ensure softnet symlink: %w", err)
	}
	if err := ensureSoftnetSockDir(SoftnetSockDir(o.cfg)); err != nil {
		return VMStartResponse{}, fmt.Errorf("softnet sock dir: %w", err)
	}
	sock := SoftnetControlSock(o.cfg, req.Name)
	env := os.Environ()
	env = prependPathEnv(env, binDir)
	env = append(env, "SOFTNET_CONTROL_SOCK="+sock)
	cmd.Env = env
	softnetState.put(req.Name, sock)

	key := supervisor.Key{ProjectID: req.Name, Role: supervisor.RoleVM}
	if err := o.sup.Spawn(ctx, key, cmd, vmCrashCallback(o.cache, req.Name), daemonlog.LineWriter(daemonlog.SourceVM, req.Name)); err != nil {
		softnetState.del(req.Name)
		return VMStartResponse{}, fmt.Errorf("supervisor spawn: %w", err)
	}
	// From here a failed start would leave a booted, never
	// provisioned VM holding its IP, softnet, listeners and
	// iron-proxy: roll it all back, as stopVM would.
	started := false
	defer func() {
		if started {
			return
		}
		daemonlog.Infof(ctx, "vm/start %s: failed after the VM was spawned; stopping what it started", req.Name)
		if err := o.tearDownProject(context.WithoutCancel(ctx), req.Name, false); err != nil {
			daemonlog.Errorf(ctx, "vm/start %s: roll back the failed start: %v", req.Name, err)
		}
		if o.cache != nil {
			o.cache.SetVMState(req.Name, VMStopped)
			o.cache.SetIronProxyHealth(req.Name, wire.ProxyHealth{Status: wire.ProxyMissing})
		}
	}()

	// Bind the per-project loopback IP (127.42.0.N) the operator
	// allocated. All ingress listeners for this project — softnet's
	// direct-service ports, softnet SSH on :22, and the operator's
	// browser listeners — bind on this address.
	projectIP := req.ProjectIP
	bindProjectIP(req.Name, projectIP)

	// Wait for the Tart Guest Agent to come up before injecting
	// scripts via `tart exec`. Fresh VMs take a few seconds for
	// the agent to register; without this wait, the env script
	// (the first inject step) fires before the agent's gRPC
	// listener is reachable and the start fails.
	if err := waitVMExecReady(ctx, o.guest, req.Name, 60*time.Second); err != nil {
		return VMStartResponse{}, fmt.Errorf("wait for vm exec-ready: %w", err)
	}

	// Push the initial ingress expose map. Independent of egress
	// state; listeners bind on the host and forward lazily once
	// guest services come up. Deliberately after waitVMExecReady:
	// softnet creates its control socket when `tart run` forks it
	// during network setup, but that can land a beat after this
	// start reaches the push — softnetClient.dial's ~1s retry
	// window has lost that race in the field, leaving the project
	// with no :22 ingress (SSH dead) behind a successful start.
	// Exec-ready implies the guest agent is up, which softnet's
	// socket creation precedes by the whole guest boot. Fatal:
	// softnet acks the push with per-port bind results, and a
	// failed bind means the project's ingress — :22 included — is
	// partially dead behind what would otherwise report as a
	// successful start. Better a loud failed start naming the
	// port than a VM whose SSH endpoint silently belongs to
	// someone else.
	if err := pushExposeMap(req.Name, computeExposeMap(approved, projectIP)); err != nil {
		return VMStartResponse{}, fmt.Errorf("push expose map: %w", err)
	}
	if err := pushTestHosts(req.Name, computeDirectTestHosts(approved)); err != nil {
		daemonlog.Errorf(ctx, "host: vm/start: push test hosts for %s: %v", req.Name, err)
	}

	ports, err := pickIronProxyPorts()
	if err != nil {
		return VMStartResponse{}, err
	}

	// Build iron-proxy config + spawn.
	proxyCfg := ports.listenOn(IronProxyConfig{
		// DNS answers with interceptedEgressIP (RFC 5737 documentation
		// range, never a real destination); softnet forwards outbound
		// TCP:80/443 to iron-proxy purely by destination port under
		// ENFORCED policy, so traffic to that address reaches
		// iron-proxy the same as any other allow-listed destination.
		DNSProxyIP: interceptedEgressIP,
		CACertPath: devmca.GuestCertPath(o.cfg),
		CAKeyPath:  devmca.GuestKeyPath(o.cfg),
		AllowList:  allowList,
		Secrets:    ironSecrets(bindings),
	})
	// An iron-proxy adopted from the previous daemon, or one this
	// daemon still holds, would otherwise keep running on ports
	// nothing dials any more.
	if err := stopIfPresent(ctx, o.sup, supervisor.Key{ProjectID: req.Name, Role: supervisor.RoleProxy}); err != nil {
		return VMStartResponse{}, fmt.Errorf("stop iron-proxy: %w", err)
	}
	if err := SpawnIronProxy(ctx, o.cfg, o.sup, req.Name, proxyCfg, o.proxy, o.cache); err != nil {
		return VMStartResponse{}, ironProxySpawnFailed(req.Name, proxyCfg, o.cfg, o.proxy, o.cache, err)
	}
	if err := proveIronProxyReady(ctx, o.sup, req.Name, proxyCfg, o.cfg, o.proxy, o.cache); err != nil {
		return VMStartResponse{}, err
	}

	// Bind the per-project guest-API HTTP listener. Softnet
	// forwards guest 192.168.127.1:81 → this port via
	// ForwardTargets.GuestAPI in endpointFrom below. One
	// mux serves every devm → Mac call (/pop, /propose,
	// /passthrough, /refresh-bundle, /recipes/*).
	guestAPILn, guestAPIPort, err := listenGuestAPI()
	if err != nil {
		return VMStartResponse{}, fmt.Errorf("bind guest-api listener: %w", err)
	}
	// Register before spawning the serve goroutine — a fast stopVM
	// racing the goroutine's own startup could otherwise call
	// closeGuestAPIListener before the listener is recorded, leaking
	// the fd. Mirrors StartGuestOriginListeners's record-before-return
	// discipline in guestorigin.go.
	// A listener a previous start left open (a VM crash, or a start
	// that failed before rollback existed) is closed, never
	// overwritten: an overwritten one would leak its fd and keep
	// serving guest requests.
	closeGuestAPIListener(req.Name)
	guestAPIListeners.Store(req.Name, guestAPILn)
	go serveGuestAPIListener(guestAPILn, o.cfg, o.cache, o.tr, o.locks, o.starts, o.recipes, o.pops, req.Name)

	// Stash port info for VM env injection and the deferred
	// egress-enforcement inject to read. Merge onto the existing
	// entry rather than overwrite — bindProjectIP above already
	// stashed ProjectIP, and a raw put here would silently clobber it
	// back to empty.
	info, _ := ironProxyState.get(req.Name)
	ports.recordIn(&info)
	info.GuestAPIPort = guestAPIPort
	info.MacPorts = macPortsForProject(approved, req.Name, o.proxy)
	ironProxyState.put(req.Name, info)

	// Register this project's declared peers in the peers index so
	// a subsequent beginProvisioning push resolves PeerHairpins
	// via endpointFrom + peersState. Replace semantic: setPeers
	// overwrites the previous list so a withdrawn peer stops
	// receiving propagation pushes on the next rebind. The
	// cross-project validator fired at the top of this start
	// guarantees every peer in the list names a known project.
	peersState.setPeers(req.Name, projectIDsFromPeerServices(approved.PeerServices))

	// timesyncd's NTP config is baked into the base image
	// (image/provision-base.sh), not applied here. On a freshly-cloned
	// VM that got a disk override, grow the guest filesystem first so
	// the start's later steps see the full disk.
	if !exists && overrides.DiskGB != nil {
		if err := growRootFS(ctx, o.guest, req.Name); err != nil {
			return VMStartResponse{}, err
		}
	}

	if o.proxy != nil {
		guestHTTPPort, guestHTTPSPort, err := o.proxy.StartGuestOriginListeners(req.Name, projectIP)
		if err != nil {
			return VMStartResponse{}, fmt.Errorf("start guest-origin listeners: %w", err)
		}
		info.GuestHTTPPort = guestHTTPPort
		info.GuestHTTPSPort = guestHTTPSPort

		// Cold-start SSH-jump bind for projects with ssh:. MacPorts
		// above captured only cfg.MacServices (the jump +
		// bridge listeners don't exist yet). applySSHJumpBind binds
		// them now and refreshes info.MacPorts so the put below
		// carries the auto-added ports — the softnet FORWARDING
		// push (beginProvisioning) reads info.MacPorts via
		// endpointFrom. Fail loud on a user config error: there's
		// no retry at this layer, and a silent miss would leave
		// the guest unable to ssh out.
		if approved.SSH != nil && len(*approved.SSH) > 0 {
			if err := applySSHJumpBind(o.proxy, o.cfg.RuntimeDir(), approved, &info); err != nil {
				return VMStartResponse{}, fmt.Errorf("ssh cold-start: %w", err)
			}
		}
		ironProxyState.put(req.Name, info)
	}

	// Register the reserved _devm.<project>.<cfg.TLD> → projectIP:8940
	// health route so the browser proxy has a route to the
	// guest's devm-serve /v1/health endpoint (softnet forwards
	// projectIP:8940 to the guest's loopback-bound listener — see
	// route.ReservedHealth). Goes through
	// ApplyReserved, not Apply — Apply rejects reserved
	// hostnames outright (they're server-internal, never part of a
	// caller's user-declared batch) and preserves whatever this
	// project's reserved routes already are across every start,
	// reconcile and stop.
	if o.routes != nil {
		if err := o.routes.ApplyReserved(req.Name, route.ReservedHealth(req.Name, projectIP, o.cfg.TLD)); err != nil {
			return VMStartResponse{}, fmt.Errorf("register reserved health route: %w", err)
		}

		// Register the reserved files.<project>.<cfg.TLD> →
		// projectIP:8941 route so browsers reach the guest's
		// bundled filestash service (softnet forwards
		// projectIP:route.FilestashServePort into the guest — see
		// route.ReservedFilestash). Same failure mode as the
		// health route above: hard-fail. A missing reserved route
		// leaves filestash unreachable from the browser, which
		// isn't something to log and move past.
		if err := o.routes.ApplyReserved(req.Name, route.ReservedFilestash(req.Name, projectIP, o.cfg.TLD)); err != nil {
			return VMStartResponse{}, fmt.Errorf("register reserved filestash route: %w", err)
		}

		// Register preview.<project>.<cfg.TLD> → projectIP:8940 so
		// browsers reach the guest's devm preview server. Same
		// hard-fail rationale as the filestash route above.
		if err := o.routes.ApplyReserved(req.Name, route.ReservedPreview(req.Name, projectIP, o.cfg.TLD)); err != nil {
			return VMStartResponse{}, fmt.Errorf("register reserved preview route: %w", err)
		}
	}

	// The approved config's routes go in now, before provisioning,
	// so a first start's install()/startup() hooks can reach the
	// project's own hostnames. A refused start never gets here. A
	// hostname collision is the user's to fix: a warning, not a
	// failed start (installConfigRoutes).
	var warnings []string
	if o.routes != nil {
		warning, err := installConfigRoutes(ctx, o.routes, o.proxy, req.Name, approved)
		if err != nil {
			return VMStartResponse{}, fmt.Errorf("install routes: %w", err)
		}
		if warning != "" {
			warnings = append(warnings, warning)
		}
	}

	if o.cache != nil {
		o.cache.AddProject(req.Name)
		o.cache.SetMacCwd(req.Name, req.MacCwd)
		o.cache.SetApproveState(req.Name, approveSummary)
		o.cache.SetVMState(req.Name, VMRunning)
		o.cache.SetIronProxyHealth(req.Name, wire.ProxyHealth{Status: wire.ProxyOK})
		// Seed optimistically, same as SetIronProxyHealth above: the
		// listener bind above just succeeded (or failed non-fatally
		// and logged), so assume healthy rather than leaving the zero
		// value (false) until the next watchdog tick, up to
		// daemon.StateWatchdogInterval away.
		// The watchdog's next probe corrects this if the optimism was
		// wrong.
		o.cache.SetProxyListenerHealth(req.Name, true)
	}

	started = true
	return VMStartResponse{Cfg: approved, SecretHashes: secretHashesFromBindings(bindings), Warnings: warnings}, nil
}

// approvedConfig returns the project's approved config, with the folder
// and approval refusals startVM and applyIronProxy make. It changes
// nothing: the start checks it before touching any VM.
func (o *ProjectOps) approvedConfig(_ context.Context, name, macCwd string) (schema.Config, error) {
	unlock := o.locks.Lock(name)
	defer unlock()

	if err := folderBindingError(CheckFolderBinding(o.cfg, name, macCwd, DaemonFolderSkip)); err != nil {
		return schema.Config{}, err
	}
	approved, err := loadApprovedConfig(o.cfg, name, macCwd)
	if err := approvedConfigError(err); err != nil {
		return schema.Config{}, err
	}
	return approved, nil
}

// requireIronProxyState checks that this project's iron-proxy state
// exists; the start checks it before provisioning proceeds.
func (o *ProjectOps) requireIronProxyState(_ context.Context, name string) error {
	if _, ok := ironProxyState.get(name); !ok {
		return errors.New("iron-proxy state missing — has a start set this project up?")
	}
	return nil
}

// beginProvisioning flips a project's softnet control socket to
// ENFORCED-behavior (:80/:443 route to iron-proxy) and the egress
// policy authority to ModePassthrough — the provisioning window (apt,
// install:, templates, startup:) runs with iron-proxy already in the
// traffic path, gated only by the authority's passthrough mode rather
// than the real allowlist. Called post-RunBundle (the guest trust
// store already has the iron-proxy CA) and pre-RunUser. softnet boots
// LOCKED, so cold-start provisioning would otherwise run with no
// egress at all.
func (o *ProjectOps) beginProvisioning(_ context.Context, name string) error {
	unlock := o.locks.Lock(name)
	defer unlock()

	sock, ok := softnetState.get(name)
	if !ok {
		return errors.New("softnet control socket missing — has a start set this project up?")
	}

	policyAuthority.SetMode(name, ModePassthrough)

	// Full ForwardTargets on every push — setPolicy keeps the previous
	// endpoint on nil, so a partial push would silently clobber fields.
	openInfo, _ := ironProxyState.get(name)
	if err := newSoftnetClient(name, sock).setPolicy("FORWARDING", endpointFrom(name, openInfo, o.ntpPort, o.cfg.TLD)); err != nil {
		return fmt.Errorf("flip softnet enforced: %w", err)
	}
	return nil
}

// volumeSync establishes a mutagen sync session for every entity
// (volumes and repos alike) — the uniform half of workspace hydration
// — and returns the label of every session the project now expects.
// Called after beginProvisioning and before repoClone.
func (o *ProjectOps) volumeSync(ctx context.Context, name, macCwd string) ([]string, error) {
	unlock := o.locks.Lock(name)
	defer unlock()

	applying, err := startConfig(o.cfg, "volume sync", name)
	if err != nil {
		return nil, err
	}
	entities, err := BuildEntities(applying, macCwd)
	if err != nil {
		return nil, fmt.Errorf("build entities: %w", err)
	}

	mutagenBin, err := mutagenEnsureFn(o.cfg.RuntimeDir())
	if err != nil {
		return nil, fmt.Errorf("mutagen: extract binary: %w", err)
	}
	mutagenCLI := NewMutagenCLI(o.cfg, mutagenBin, nil)

	expectedLabels, err := SetupVolumesPhase(ctx, mutagenCLI, o.cfg, name, macCwd, entities,
		tartGuestExec(ctx, tart.NewGuestExec(o.tr), name, reconcile.GuestExecTimeout, reconcile.GuestScriptOutputLimit))
	if err != nil {
		return nil, fmt.Errorf("volume sync: %w", err)
	}
	// The monitor diffs observed sessions against this set from its
	// next tick. The start records it in the baseline it promotes;
	// a baseline already there is updated now, so a daemon restart
	// before that promotion, or a start that fails after this
	// point, still rehydrates the sessions mutagen now has. No
	// baseline is created here: a VM without one never finished a
	// start.
	o.cache.SetMutagenExpectedLabels(name, expectedLabels)
	snap, err := ReadStateSnapshot(o.cfg, name)
	if err != nil {
		return nil, fmt.Errorf("read baseline: %w", err)
	}
	if snap != nil {
		snap.ExpectedSessionLabels = expectedLabels
		if err := WriteStateSnapshot(o.cfg, name, *snap); err != nil {
			return nil, fmt.Errorf("record expected session labels: %w", err)
		}
	}
	return expectedLabels, nil
}

// repoClone runs a cold-start git clone, through iron-proxy, for every
// repo entity where the relevant sides are empty. Called after
// volumeSync — the mutagen sessions it establishes pick up the
// freshly-cloned guest content on their own.
func (o *ProjectOps) repoClone(ctx context.Context, name, macCwd string) error {
	unlock := o.locks.Lock(name)
	defer unlock()

	applying, err := startConfig(o.cfg, "repo clone", name)
	if err != nil {
		return err
	}
	entities, err := BuildEntities(applying, macCwd)
	if err != nil {
		return fmt.Errorf("build entities: %w", err)
	}

	// The repo URLs the baseline applied: on a VM with a baseline, a
	// repo already there gets a new origin only when its approved URL
	// changed; on one without, it always does.
	baseline, err := ReadStateSnapshot(o.cfg, name)
	if err != nil {
		return fmt.Errorf("read baseline: %w", err)
	}
	applied, err := appliedRepos(baseline, macCwd)
	if err != nil {
		return err
	}

	mutagenBin, err := mutagenEnsureFn(o.cfg.RuntimeDir())
	if err != nil {
		return fmt.Errorf("mutagen: extract binary: %w", err)
	}

	if err := SetupReposPhase(ctx, NewMutagenCLI(o.cfg, mutagenBin, nil), o.cfg, name, entities, applied,
		tartGuestExec(ctx, tart.NewGuestExec(o.tr), name, reconcile.GuestExecTimeout, reconcile.GuestScriptOutputLimit), guestGitCACertPath()); err != nil {
		return fmt.Errorf("repo clone: %w", err)
	}
	return nil
}

// endProvisioning flips the egress policy authority back to
// ModeRestricted — the real allowlist governs from here on. Called
// pre-RunEnforced. Softnet stays in ENFORCED-behavior (iron-proxy
// stays in the traffic path); the authority mode is the only gate
// this changes.
func (o *ProjectOps) endProvisioning(_ context.Context, name string) {
	unlock := o.locks.Lock(name)
	defer unlock()

	policyAuthority.SetMode(name, ModeRestricted)
}

// stopVM is stopVMLocked under the project lock.
func (o *ProjectOps) stopVM(ctx context.Context, name string, destroy bool) error {
	unlock := o.locks.Lock(name)
	defer unlock()
	return o.stopVMLocked(ctx, name, destroy)
}

// stopVMLocked flushes and pauses the project's mutagen sessions, then
// tears down what its start brought up. destroy also forgets the
// project's egress policy and drops its cache row. The caller holds the
// project lock.
func (o *ProjectOps) stopVMLocked(ctx context.Context, name string, destroy bool) error {
	defer egressPassthroughState.del(name)

	// Flush + pause this project's mutagen sessions before anything
	// below touches the guest's network or power state — mutagen's
	// transport is tart exec (see cmd/tart-mutagen-ssh), which needs
	// the guest running and reachable, and gracefulStopVM's in-guest
	// poweroff (further down) ends that. Best-effort: mutagen's own
	// journal handles a crash mid-flush, so a failure here just means
	// sessions resume unflushed on the next start instead of failing
	// the stop. The guest's agent is one end of every flush, so it
	// ends when ctx does, or when a session stops making progress:
	// the project lock is not held on it.
	if err := mutagenStopPhaseFn(ctx, o.cfg, name, vmRunningForFlush(ctx, o.tr, "stop", name)); err != nil {
		daemonlog.Errorf(ctx, "mutagen stop phase for %s: %v (continuing)", name, err)
	}

	// From here the stop tears the project down, and it finishes
	// even if its caller goes away: each step has its own bound, and
	// a stop cut short would skip the in-guest poweroff (`tart stop`
	// alone crashes the guest) or leave routes dialing a released IP.
	stopCtx := context.WithoutCancel(ctx)
	if err := o.tearDownProject(stopCtx, name, destroy); err != nil {
		return err
	}

	if o.cache != nil {
		if destroy {
			o.cache.RemoveProject(name)
		} else {
			o.cache.SetVMState(name, VMStopped)
			o.cache.SetIronProxyHealth(name, wire.ProxyHealth{Status: wire.ProxyMissing})
		}
	}
	return nil
}

// terminateSessions permanently terminates every mutagen session of the
// project. Session names are deterministic (SessionName), so a session
// that outlived its VM would be warm-attached by the next start, skipping
// the sync safety check, while mutagen kept redialing the deleted VM.
func (o *ProjectOps) terminateSessions(ctx context.Context, name string) error {
	mutagenBin, err := mutagenEnsureFn(o.cfg.RuntimeDir())
	if err != nil {
		return fmt.Errorf("mutagen: extract binary: %w", err)
	}
	return TeardownPhase(ctx, NewMutagenCLI(o.cfg, mutagenBin, nil), o.cfg, name)
}

// deleteVMLocked deletes the project's VM disk. Only a VM tart shows
// stopped is deleted: one still running, or whose state tart cannot
// report, keeps its disk. A VM already gone is success. The caller holds
// the project lock.
func (o *ProjectOps) deleteVMLocked(ctx context.Context, name string) error {
	vms, err := o.tr.List(ctx)
	if err != nil {
		return fmt.Errorf("check that VM %s is stopped before deleting its disk: %w; nothing was deleted", name, err)
	}
	for _, vm := range vms {
		if vm.Name == name && vm.Running {
			return fmt.Errorf("VM %s is still running after the daemon stopped it; its disk was not deleted", name)
		}
	}
	err = o.tr.Delete(ctx, name)
	if err == nil {
		return nil
	}
	if !strings.Contains(err.Error(), "does not exist") {
		return fmt.Errorf("tart delete %s: %w", name, err)
	}
	// "does not exist" is the end state wanted, but tart has said it of a
	// VM its list still showed: the list decides.
	vms, listErr := o.tr.List(ctx)
	if listErr != nil {
		return fmt.Errorf("tart delete %s said %q, and `tart list` could not confirm it: %w", name, err.Error(), listErr)
	}
	for _, vm := range vms {
		if vm.Name == name {
			return fmt.Errorf("tart delete %s said %q but `tart list` still shows this VM — refusing to pretend it's gone", name, err.Error())
		}
	}
	return nil
}

// vmStatus reports whether the project's VM exists, runs and finished
// provisioning, its IP, and whether its softnet speaks this daemon's
// contract.
func (o *ProjectOps) vmStatus(ctx context.Context, name string) (vmState, error) {
	key := supervisor.Key{ProjectID: name, Role: supervisor.RoleVM}
	state := o.sup.Status(key)

	resp := vmState{
		Present: state.Present,
		Running: state.Running,
		PID:     state.PID,
	}

	// tart is the authoritative source for "does this VM exist / is it
	// running" — the supervisor's key is (project, role) only, so
	// adoption across daemon restarts can re-attach to a PID from a
	// previous project run whose VM name no longer matches. Cross-check
	// the supervisor's claim against tart's list and let tart win.
	resp.Present = false
	resp.Running = false
	vms, err := o.tr.List(ctx)
	if err != nil {
		return vmState{}, fmt.Errorf("tart list: %w", err)
	}
	for _, vm := range vms {
		if vm.Name == name {
			resp.Present = true
			resp.Running = vm.Running
			break
		}
	}

	if resp.Present {
		baseline, err := ReadStateSnapshot(o.cfg, name)
		if err != nil {
			return vmState{}, fmt.Errorf("read baseline: %w", err)
		}
		resp.Provisioned = baseline != nil
	}

	if resp.Running {
		ip, _ := o.tr.IP(ctx, name)
		resp.IP = ip
	}

	if resp.Running {
		if sock, ok := softnetState.get(name); ok {
			projectDir := ""
			snap, err := ReadStateSnapshot(o.cfg, name)
			if err != nil {
				daemonlog.Errorf(ctx, "vm-status: snapshot read for %s: %v (continuing; the drift message names no folder)", name, err)
			} else if snap != nil {
				projectDir = snap.MacCwd
			}
			resp.SoftnetDrift = softnetDrift(name, sock, projectDir)
		}
	}
	return resp, nil
}

// applyIronProxy gives the project's iron-proxy the approved config:
// it respawns iron-proxy on the ports its on-disk config already uses,
// proves it ready and records the result in the baseline. Its callers
// are adopt-in-place and reconcile of a running VM, both of which need
// a project devm finished provisioning: one with a baseline and an
// iron-proxy config. Without a baseline it refuses (`devm start`
// recreates such a VM); a missing config beside a baseline is a broken
// invariant and fails loud. Any failure spawning iron-proxy, proving it
// ready, or persisting the snapshot leaves the snapshot untouched.
//
// The spawned iron-proxy reports a later crash into the state cache,
// and the health recorded here is what status reports, so a reconcile
// that heals a missing iron-proxy reads ok at once.
func (o *ProjectOps) applyIronProxy(ctx context.Context, req applyIronProxyRequest) (applyIronProxyResponse, error) {
	unlock := o.locks.Lock(req.Name)
	defer unlock()
	return o.applyIronProxyLocked(ctx, req)
}

// applyIronProxyLocked is applyIronProxy for a caller that holds the
// project lock.
func (o *ProjectOps) applyIronProxyLocked(ctx context.Context, req applyIronProxyRequest) (applyIronProxyResponse, error) {
	if err := folderBindingError(CheckFolderBinding(o.cfg, req.Name, req.MacCwd, DaemonFolderSkip)); err != nil {
		return applyIronProxyResponse{}, err
	}

	// Adopt-in-place reaches this without startVM, so this is where
	// its approval is checked: a guest can stop devm.target, clear its
	// provisioning marker and rewrite devm.yaml before the next start
	// adopts it.
	approved, err := loadApprovedConfig(o.cfg, req.Name, req.MacCwd)
	if err := approvedConfigError(err); err != nil {
		return applyIronProxyResponse{}, err
	}
	if req.RecordOrigin != nil && (approved.Files.Origin == nil || *approved.Files.Origin != *req.RecordOrigin) {
		return applyIronProxyResponse{}, &ConflictError{Err: fmt.Errorf("the folder's git origin approved for %s changed since this reconcile set the guest checkout to %q; run `devm reconcile` again to apply it", req.Name, *req.RecordOrigin)}
	}
	allowlist, bindings, err := egressPolicy(o.cfg, approved)
	if err := egressPolicyError(err); err != nil {
		return applyIronProxyResponse{}, err
	}
	hashes := secretHashesFromBindings(bindings)

	// Read before anything is spawned, so a refusal or a failed
	// read leaves no iron-proxy behind.
	baseline, err := ReadStateSnapshot(o.cfg, req.Name)
	if err != nil {
		return applyIronProxyResponse{}, fmt.Errorf("read baseline: %w", err)
	} else if baseline == nil {
		return applyIronProxyResponse{}, &ConflictError{Err: fmt.Errorf("%s never finished provisioning; run `devm start`, which recreates it from the approved config", req.Name)}
	}

	// Read the existing iron-proxy config for ports + loopback IP. The
	// dnsmasq inside the guest is already pointing at these ports;
	// we must preserve them or DNS silently breaks.
	cfgPath, err := IronProxyConfigPath(o.cfg, req.Name)
	if err != nil {
		return applyIronProxyResponse{}, fmt.Errorf("resolve config path: %w", err)
	}
	diskInfo, err := loadIronProxyInfoFromConfig(cfgPath)
	if err != nil {
		return applyIronProxyResponse{}, fmt.Errorf("read iron-proxy config: %w", err)
	}

	// Build fresh config on the SAME loopback IP + ports pulled from
	// the on-disk config above.
	newCfg := diskInfo.ironProxyPorts().listenOn(IronProxyConfig{
		DNSProxyIP: interceptedEgressIP,
		CACertPath: devmca.GuestCertPath(o.cfg),
		CAKeyPath:  devmca.GuestKeyPath(o.cfg),
		AllowList:  allowlist,
		Secrets:    ironSecrets(bindings),
	})

	// Is iron-proxy alive for this project right now? Determines
	// Revived in the response: config existed on disk, but no live
	// process, means this spawn is a revival rather than a restart.
	key := supervisor.Key{ProjectID: req.Name, Role: supervisor.RoleProxy}
	wasRunning := o.sup.Status(key).Running

	if err := stopIfPresent(ctx, o.sup, key); err != nil {
		return applyIronProxyResponse{}, fmt.Errorf("stop iron-proxy: %w", err)
	}

	// e2e-only delay hook: lets the e2e suite inject a pause between
	// the stop-gate above and the spawn below, wide enough for a test
	// to bind the target port out from under the about-to-spawn
	// iron-proxy (proves the readiness check below rejects it).
	// cfg.IsE2E() keeps prod daemons from ever touching the
	// filesystem for this.
	if o.cfg.IsE2E() {
		if data, err := os.ReadFile(ApplyIronProxyDelayHook(o.cfg)); err == nil {
			if ms, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && ms > 0 {
				time.Sleep(time.Duration(ms) * time.Millisecond)
			}
		}
	}

	if err := spawnIronProxyFn(ctx, o.cfg, o.sup, req.Name, newCfg, o.proxy, o.cache); err != nil {
		return applyIronProxyResponse{}, ironProxySpawnFailed(req.Name, newCfg, o.cfg, o.proxy, o.cache, err)
	}

	if err := proveIronProxyReady(ctx, o.sup, req.Name, newCfg, o.cfg, o.proxy, o.cache); err != nil {
		return applyIronProxyResponse{}, err
	}

	// Equal to the approved origin, checked above.
	origin := req.RecordOrigin
	if err := updateSnapshotAfterSpawn(o.cfg, req.Name, *baseline, hashes, approved.Network, bindings, origin); err != nil {
		return applyIronProxyResponse{}, fmt.Errorf("update snapshot: %w", err)
	}
	// Recorded after the snapshot, whose proxy version decides
	// between ok and stale.
	if o.cache != nil {
		o.cache.SetIronProxyHealth(req.Name, ComputeProxyHealth(o.cfg, o.sup, o.proxy, req.Name))
	}

	// Rehydrate ironProxyState from the same on-disk config so
	// requireIronProxyState keeps working for this project — it
	// reads loopback IP/ports/Docker from ironProxyState, not from
	// disk. Without this, a caller that reaches this with
	// an empty ironProxyState (the VM's own process was never
	// (re)started here, e.g. adopt-in-place after `devm stop`
	// tore the previous iron-proxy down with it) would spawn a
	// healthy iron-proxy yet still fail the very next
	// requireIronProxyState check. Mirrors AdoptIronProxies'
	// daemon-restart rehydration (ironproxy_discover.go).
	//
	// Merge onto the existing registry entry rather than overwrite
	// it with diskInfo — iron-proxy's on-disk YAML only carries
	// its HTTP/HTTPS/DNS ports, not ProjectIP or the guest-origin
	// listener pair, both of which live only in the registry. Start
	// from the existing entry and overlay just the fields diskInfo
	// actually knows, mirroring startVM's own merge: a
	// field added to projectInfo later is preserved by default
	// instead of needing its own carry-forward line here.
	info, _ := ironProxyState.get(req.Name)
	diskInfo.ironProxyPorts().recordIn(&info)
	ironProxyState.put(req.Name, info)

	snap, err := ReadStateSnapshot(o.cfg, req.Name)
	if err != nil {
		return applyIronProxyResponse{}, fmt.Errorf("read baseline: %w", err)
	}

	// Fold the reverse-hairpin surface into the live registry +
	// peers index from the persisted snapshot: this applies
	// only egress policy, so the ingress surface stays what the
	// provisioned baseline (snap.Cfg) declares. The cross-project
	// validator fires loud before any mutation so a snapshot whose
	// peer_services reference an unknown or self-named project
	// never reaches setPeers.
	if snap != nil {
		if err := validatePeerServicesCrossProject(req.Name, snap.Cfg.PeerServices, KnownProjectNamesForWatchdog(o.cfg)); err != nil {
			return applyIronProxyResponse{}, &BadRequestError{Err: err}
		}
		info, _ = ironProxyState.get(req.Name)
		info.MacPorts = macPortsForProject(snap.Cfg, req.Name, o.proxy)
		ironProxyState.put(req.Name, info)
		peersState.setPeers(req.Name, projectIDsFromPeerServices(snap.Cfg.PeerServices))
	}

	// Adopt-in-place calls this directly and never startVM, so no
	// project IP may have been bound for this project this daemon
	// lifetime. Binding the operator's address here converges the
	// adopted VM to the same ingress state as a cold start, instead of
	// leaving it unreachable until an explicit stop + restart. Called
	// after the put above so bindProjectIP merges onto the entry that
	// already holds the HTTP/HTTPS/DNS ports.
	projectIP := req.ProjectIP
	bindProjectIP(req.Name, projectIP)

	// Adopt-in-place never calls startVM, so this project's
	// guest-origin listener pair may never have been started this
	// daemon lifetime — nothing is listening on the other end of
	// softnet's `.test` hairpin. Start it here too, mirroring
	// startVM: idempotent (a live pair is left untouched
	// and its existing ports returned), and its ports are recorded
	// in the registry before any endpoint push can read them. proxy
	// is nil only in tests that don't exercise this path; production
	// always wires one (host_runner.go). The browser-facing :80/:443 pair is
	// the operator's, bound once its view sees the project running.
	if o.proxy != nil {
		guestHTTPPort, guestHTTPSPort, gerr := o.proxy.StartGuestOriginListeners(req.Name, projectIP)
		if gerr != nil {
			return applyIronProxyResponse{}, fmt.Errorf("start guest-origin listeners: %w", gerr)
		}
		info, _ = ironProxyState.get(req.Name)
		info.GuestHTTPPort = guestHTTPPort
		info.GuestHTTPSPort = guestHTTPSPort
		ironProxyState.put(req.Name, info)
	}

	// Adopt-in-place also never went through startVM's
	// softnetState.put, so the daemon's in-memory
	// projectID -> softnet-control-socket map has no entry for
	// this project either — beginProvisioning fails
	// ("softnet control socket missing") on the very next call, and
	// the expose-map push below silently no-ops instead of actually
	// reaching softnet (see pushExposeMap's softnetState.get check
	// in expose.go).
	// SoftnetControlSock is a pure function of
	// (cfg.RuntimeDir(), projectID) — deterministic, no
	// filesystem/process lookup needed — so this re-registration
	// mirrors exactly what startVM and discoverSoftnet
	// (the daemon-restart rehydration path) already do to
	// populate the same map.
	softnetState.put(req.Name, SoftnetControlSock(o.cfg, req.Name))

	// Push the ingress expose map from the project's provisioned
	// baseline, for the same reason as the peers above. Independent
	// of egress policy; non-fatal like startVM's push
	// because adopt-in-place must not fail just because ingress
	// couldn't be pushed (e.g. a cross-project port-claim
	// collision). Skipped when there's no persisted cfg yet —
	// nothing to expose.
	if snap != nil {
		if err := pushExposeMap(req.Name, computeExposeMap(snap.Cfg, projectIP)); err != nil {
			daemonlog.Errorf(ctx, "host: apply-iron-proxy: push expose map for %s: %v", req.Name, err)
		}
		if err := pushTestHosts(req.Name, computeDirectTestHosts(snap.Cfg)); err != nil {
			daemonlog.Errorf(ctx, "host: apply-iron-proxy: push test hosts for %s: %v", req.Name, err)
		}
	}

	// The approved config's routes, installed as startVM installs
	// them: adopt-in-place provisions next, and its hooks may reach
	// the project's own hostnames.
	var warnings []string
	if o.proxy != nil {
		warning, err := installConfigRoutes(ctx, o.proxy.routes, o.proxy, req.Name, approved)
		if err != nil {
			return applyIronProxyResponse{}, fmt.Errorf("install routes: %w", err)
		}
		if warning != "" {
			warnings = append(warnings, warning)
		}
	}

	return applyIronProxyResponse{
		Revived:      !wasRunning,
		Cfg:          approved,
		SecretHashes: hashes,
		Warnings:     warnings,
	}, nil
}

// flushProject flushes all of a project's sync sessions for a start
// (purpose), under the project lock as every other flush runs: a stop
// or start cannot pause or resume a session between the flush's read
// of it and its reconnect.
func (o *ProjectOps) flushProject(ctx context.Context, name string, purpose FlushProjectPurpose) error {
	if purpose != FlushForInitialSync && purpose != FlushBeforeTeardownPurpose {
		return &BadRequestError{Err: fmt.Errorf("unknown purpose %q", purpose)}
	}
	cli, err := flushCLIFn(o.cfg)
	if err != nil {
		return err
	}

	unlock := o.locks.Lock(name)
	defer unlock()
	switch purpose {
	case FlushForInitialSync:
		err = FlushAll(ctx, cli, name)
	case FlushBeforeTeardownPurpose:
		err = FlushBeforeTeardown(ctx, cli, name, vmRunningForFlush(ctx, o.tr, "start", name))
	}
	return err
}

// sshBundleFields produces the four SSH blobs install.sh needs to stage
// the client-side ssh feature in the guest, from cfg. startVM must have
// run first — that's when the per-project jump key and listeners get
// created and ProjectSnapshot has JumpPort/BridgePort to splice in.
func (o *ProjectOps) sshBundleFields(_ context.Context, cfg schema.Config) (devmbundle.SSHBundleFields, error) {
	if o.proxy == nil {
		return devmbundle.SSHBundleFields{}, errors.New("ssh bundle fields: proxy not wired")
	}
	return computeSSHBundleFields(cfg, o.cfg.RuntimeDir(), o.proxy)
}

// setSSHAuthSock stores the Mac's SSH_AUTH_SOCK on the proxy server;
// empty sock clears it. The agent-bridge reads it at ServeConn time to
// dial the Mac's ssh-agent. See ProxySSHAuthSockResolver for why this
// has to come from the CLI rather than the daemon's own environment.
func (o *ProjectOps) setSSHAuthSock(_ context.Context, sock string) error {
	if o.proxy == nil {
		return errors.New("proxy server not configured")
	}
	o.proxy.SetUserSSHAuthSock(sock)
	return nil
}

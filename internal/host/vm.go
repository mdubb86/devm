package host

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mdubb86/devm/internal/caenv"
	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/softnet"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/mdubb86/devm/internal/wire"
)

// SecretBinding is one resolved, host-scoped secret: resolveSecretBindings
// reads Value from the on-disk secret store. Hosts is the injection
// scope from network.allow and the repos' clone hosts.
type SecretBinding struct {
	Name  string   `json:"name"`
	Value string   `json:"value"`
	Hosts []string `json:"hosts,omitempty"`
}

// interceptedEgressIP is the address the guest sees for every allow-listed
// egress destination — iron-proxy answers DNS with it; timesyncd sends
// NTP to it. Chosen from RFC 5737 "documentation" space so it can never
// collide with a real destination. Under ENFORCED policy, softnet forwards
// outbound TCP:80/443/UDP:123 to iron-proxy / the daemon's SNTP responder
// purely by destination port, regardless of destination IP, so traffic
// addressed to this address reaches the right service.
const interceptedEgressIP = "192.0.2.1"

// VMStartRequest is what startVM is asked to start. It carries no
// config: the daemon applies the config parsed from the project's
// approved snapshot (loadApprovedConfig), and derives the allowlist,
// secrets and VM resources from it.
type VMStartRequest struct {
	Name string
	// MacCwd is the project's Mac-side working directory absolute path.
	MacCwd string
	// ProjectIP is the project's 127.42/16 loopback IP, which the
	// operator allocated. Every ingress listener binds on it.
	ProjectIP string
}

// VMStartResponse is what startVM brought up.
type VMStartResponse struct {
	// Cfg is the approved config this start applied — what the start
	// goes on to provision.
	Cfg schema.Config
	// SecretHashes are the hashes of the secret values this start gave
	// iron-proxy, which the start records in the provisioned baseline.
	SecretHashes map[string]string
	// Warnings are failures the user fixes that did not fail the start
	// (a route whose hostname another project holds).
	Warnings []string
}

// vmOverrides are the VM resources a config overrides; nil is devm's
// default (schema.DefaultDiskSizeGB, DefaultMemoryMB, DefaultCPU).
type vmOverrides struct {
	DiskGB   *int
	MemoryMB *int
	CPUCount *int
}

// vmResources returns the VM overrides c declares: disk size in GB,
// memory in MB and CPU count.
func vmResources(c schema.Config) (vmOverrides, error) {
	var o vmOverrides
	if c.Disk != nil {
		gb, err := schema.ParseDiskSize(*c.Disk)
		if err != nil {
			return vmOverrides{}, fmt.Errorf("parse disk: %w", err)
		}
		o.DiskGB = &gb
	}
	if c.Memory != nil {
		mb, err := schema.ParseMemorySize(*c.Memory)
		if err != nil {
			return vmOverrides{}, fmt.Errorf("parse memory: %w", err)
		}
		o.MemoryMB = &mb
	}
	o.CPUCount = c.Cpu
	return o, nil
}

// vmResourceTargets is what a start sets the VM's memory and CPUs to:
// each override, else devm's default.
func vmResourceTargets(o vmOverrides) (memoryMB, cpus int) {
	memoryMB, cpus = schema.DefaultMemoryMB, schema.DefaultCPU
	if o.MemoryMB != nil {
		memoryMB = *o.MemoryMB
	}
	if o.CPUCount != nil {
		cpus = *o.CPUCount
	}
	return memoryMB, cpus
}

// setVMResources sets the stopped VM name's memory and CPUs.
func setVMResources(ctx context.Context, tr *tart.Tart, name string, memoryMB, cpus int) error {
	if err := tr.SetMemory(ctx, name, memoryMB); err != nil {
		return fmt.Errorf("tart set --memory: %w", err)
	}
	if err := tr.SetCPU(ctx, name, cpus); err != nil {
		return fmt.Errorf("tart set --cpu: %w", err)
	}
	return nil
}

// vmState is a project's VM as ProjectOps.vmStatus reads it;
// the host call VMStatus answers it as hostv1.VMStatusResponse.
type vmState struct {
	Present bool
	Running bool
	// Provisioned is whether a start finished provisioning the VM: the
	// project has a baseline. A present VM that is not provisioned is
	// recreated by the next start, whatever its guest reports.
	Provisioned  bool
	PID          int
	IP           string
	SoftnetDrift *wire.SoftnetDriftInfo
}

// waitVMExecReady runs `true` in the guest until it exits 0 or timeout
// passes. The Tart Guest Agent inside the VM takes a few seconds to
// register a listener after `tart run`; until it does, the guest command
// fails with a transport error.
//
// Each attempt is bounded by a per-attempt context timeout so a single
// hung guest command (which can happen under system load when the guest
// agent socket is slow) doesn't consume the whole budget.
func waitVMExecReady(ctx context.Context, guest guestexec.GuestExec, vmName string, timeout time.Duration) error {
	const perAttemptTimeout = 3 * time.Second
	deadline := time.Now().Add(timeout)
	attempt := 0
	for time.Now().Before(deadline) {
		attempt++
		attemptCtx, cancel := context.WithTimeout(ctx, perAttemptTimeout)
		code, err := guest.Run(attemptCtx, vmName, guestexec.Command{Argv: []string{"true"}})
		cancel()
		if err == nil && code == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(1 * time.Second):
		}
	}
	return fmt.Errorf(
		"timeout waiting for vm %s to become exec-ready (%d attempts over %s)",
		vmName, attempt, timeout,
	)
}

// vmStopper is the subset of *tart.Tart that gracefulStopVM needs.
type vmStopper interface {
	Exec(ctx context.Context, name string, argv []string) tart.ExecResult
	List(ctx context.Context) ([]tart.VM, error)
}

// ShutdownGraceTimeout bounds how long a stop waits for the guest to power
// itself off before the caller force-terminates it.
const ShutdownGraceTimeout = 45 * time.Second

// RequiredConsecutiveFailures is how many `tart exec` probes in a row must
// fail before gracefulStopVM treats the guest as down (see its poll loop).
const RequiredConsecutiveFailures = 3

// gracefulStopVM asks the guest to power itself off cleanly and waits for
// the VM to leave the running state. `tart stop` crashes the guest instead
// of shutting it down (cirruslabs/tart#582, #659), which leaves docker
// `--restart` containers stuck "created" on the next boot; an in-guest
// `systemctl poweroff` lets systemd stop services cleanly so docker records
// them as running-on-boot. Best-effort: on timeout the caller force-
// terminates the VM via the supervisor. Callers go through
// stopVMProcess, which disables the supervisor's restart of the VM's
// tart-run process first.
func gracefulStopVM(ctx context.Context, tr vmStopper, name string) {
	ctx, cancel := context.WithTimeout(ctx, ShutdownGraceTimeout)
	defer cancel()

	// systemctl queues the shutdown and returns; the guest-agent connection
	// then drops as the VM goes down, so ignore the exec result. Bound it so
	// a hung agent can't consume the whole grace window.
	execCtx, execCancel := context.WithTimeout(ctx, 10*time.Second)
	_ = tr.Exec(execCtx, name, []string{"sudo", "systemctl", "poweroff"})
	execCancel()

	// Poll for the guest actually going down. Once the guest halts, `tart
	// run` exits and `tart list` reports the VM stopped, typically within
	// ~2s of the poweroff, under --net-softnet too (pinned by
	// e2e/test_tart_contract_17_guest_poweroff.py); the List check below
	// is the path that returns. The guest-agent probe is a backstop: once
	// the guest halts, `tart exec` fails ("is not running"). Require
	// RequiredConsecutiveFailures failures in a row before declaring the
	// guest down: a single transient agent hiccup — or even two, e.g. host
	// contention while `systemctl poweroff` is mid-flush of docker's
	// storage layers — can otherwise read as "halted" and trigger an
	// ungraceful force-stop on a guest that's still very much alive, the
	// crash-style stop this whole function exists to avoid.
	// Pathologically a longer stall could still misread as down; the
	// ShutdownGraceTimeout cap plus the caller's supervisor force-stop
	// remain the backstop for that case.
	consecutiveExecFailures := 0
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		if vms, err := tr.List(ctx); err == nil && !vmRunning(vms, name) {
			return
		}

		probeCtx, probeCancel := context.WithTimeout(ctx, 3*time.Second)
		result := tr.Exec(probeCtx, name, []string{"true"})
		probeCancel()
		if result.ExitCode != 0 {
			consecutiveExecFailures++
			if consecutiveExecFailures >= RequiredConsecutiveFailures {
				return
			}
		} else {
			consecutiveExecFailures = 0
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// stopVMProcess stops a project's VM, the one way devm does: it never
// sends a booted guest a bare SIGTERM.
//
//  1. It disables the supervisor's restart of the VM's tart-run process.
//     The in-guest poweroff below makes `tart run` exit on its own;
//     without this, the supervisor reads that exit as a crash and boots
//     a new guest, which gracefulStopVM's poll then waits out to the
//     full ShutdownGraceTimeout. A process waiting out a crash backoff
//     is likewise never run again.
//  2. It powers the guest off from the inside (gracefulStopVM): `tart
//     stop` crashes the guest rather than shutting it down
//     (cirruslabs/tart#582, #659), so systemd never stops services and
//     docker leaves its `--restart` containers stuck "created" on the
//     next boot.
//  3. It has the supervisor end whatever is left of the tart-run
//     process: a fast no-op once the poweroff made it exit, a SIGTERM
//     (then SIGKILL) if the guest did not power off within the grace
//     window. ErrNotFound means the supervisor holds no VM process for
//     the project, which is fine.
func stopVMProcess(ctx context.Context, sup *supervisor.Supervisor, tr vmStopper, name string) error {
	key := supervisor.Key{ProjectID: name, Role: supervisor.RoleVM}
	sup.DisableRestart(key)
	gracefulStopVM(ctx, tr, name)
	if err := sup.Stop(ctx, key); err != nil && !errors.Is(err, supervisor.ErrNotFound) {
		return err
	}
	return nil
}

// stopVMProcessFn is the stopVMProcess a project teardown runs; a test
// replaces it.
var stopVMProcessFn = stopVMProcess

// vmCrashCallback builds the supervisor.Spawn onUnexpectedExit hook
// for a project's VM: the instant the tart-run process dies without
// DisableRestart having been called first (a real crash, not the
// graceful poweroff path in stopVM), the cache's VMState flips to
// stopped AND the daemon err log gets a loud note.
//
// The log line is the diagnostic trail a field report asked for: a
// macOS-OOM-killed VM leaves no entry in the GUEST journal (the
// journal just stops mid-command), and no entry in `tart list`
// output — the VM simply disappears. The operator's only
// recoverable signal is a timestamped host-side note recorded
// *before* the daemon has a chance to lose it on its own restart.
//
// cache may be nil (tests that don't wire one).
func vmCrashCallback(cache *StateCache, name string) func() bool {
	return func() bool {
		daemonlog.Errorf(daemonlog.WithProject(context.Background(), name), "host: VM %s exited unexpectedly (not via stopVM) — likely a host-side kill (OOM?) or tart crash; the guest's own journal will typically not record this", name)
		if cache != nil {
			cache.SetVMState(name, VMStopped)
		}
		return true
	}
}

// vmRunning reports whether the named VM appears running in a `tart list`.
func vmRunning(vms []tart.VM, name string) bool {
	for _, v := range vms {
		if v.Name == name {
			return v.Running
		}
	}
	return false
}

// passthroughExpired is told each time a window closes at its expiry:
// a test's signal. It does nothing in the daemon.
var passthroughExpired = func(name string) {}

// egressWindowLocks serializes, per project, opening a passthrough
// window, closing it, and its expiry. Closing and expiry never take the
// project lock: they touch only the policy authority and the window
// state, and the project lock can be held by a bundle refresh the guest
// asked for, so waiting on it would keep egress open past what the user
// granted. The guest never takes this lock: it cannot open a window,
// only ask for one. Opening takes it after the project lock.
var egressWindowLocks = NewProjectLocks()

// armPassthroughRestoreTimer schedules the policy authority to be
// restored to ModeRestricted after d, the bound
// `devm passthrough open [dur]` (or the default) puts on a
// supervised window. Installing it via egressPassthroughState.setTimer
// stops+replaces whatever restore timer was already pending for name,
// so repeated passthroughs (or a close in between) never leave two
// timers racing.
//
// The callback runs on its own goroutine (time.AfterFunc, not
// inline), so taking egressWindowLocks here is not nested under the
// opener's hold of it. It re-checks egressPassthroughState right
// before flipping the mode — by the time it fires, the project may
// have been stopped, torn down, or closed early by `devm passthrough
// close`, all of which call del/stopTimer and so would have already
// cancelled this timer; the re-check is therefore belt-and-suspenders
// against the timer having fired the instant before a racing
// cancellation.
func armPassthroughRestoreTimer(name string, d time.Duration) {
	// Forward-declare t so the closure captures the variable in scope;
	// value assigned by time.AfterFunc's return below. Callback checks
	// e.restore == t under the lock — pointer-identity check that
	// guarantees a stale callback (one whose Stop lost the race with
	// its own fire, replaced mid-AfterFunc by a newer setTimer) exits
	// before touching the authority.
	var t *time.Timer
	t = time.AfterFunc(d, func() {
		unlock := egressWindowLocks.Lock(name)
		defer unlock()

		e, ok := egressPassthroughState.get(name)
		if !ok || e.restore != t {
			return // restricted/stopped/torn down since open, or superseded by a newer timer
		}
		policyAuthority.SetMode(name, ModeRestricted)
		egressPassthroughState.del(name)
		passthroughExpired(name)
	})
	egressPassthroughState.setTimer(name, t)
}

// shutdownSoftnet asks projectID's softnet child to exit, over its control
// socket, if the daemon has one recorded. Best-effort and silent when there
// is nothing to shut down (projectID's VM was never started, or stopVM
// already ran for it) — an unregistered project is the normal case for one
// whose softnet, if any, is already gone.
//
// This exists because softnet is not a process the daemon spawns/tracks
// directly: `tart run --net-softnet` forks it internally as its own child,
// so it's invisible to supervisor.Supervisor (which only knows about the
// `tart run` process itself, registered under supervisor.RoleVM). Stopping
// that process does not reliably stop softnet too — see the shutdown()
// doc comment in softnet_control.go for why — so without this call softnet
// outlives its owning VM as an orphan, still holding the project's bound
// 127.42.0.N port for the next cold-start to collide with.
func shutdownSoftnet(ctx context.Context, projectID string) {
	sock, ok := softnetState.get(projectID)
	if !ok {
		return
	}
	err := newSoftnetClient(projectID, sock).shutdown()
	if err == nil {
		return
	}
	if isSoftnetAlreadyGone(err) {
		daemonlog.Infof(ctx, "host: stop: softnet for %s already gone (control socket unreachable: %v) — nothing to shut down", projectID, err)
		return
	}
	daemonlog.Errorf(ctx, "host: stop: softnet shutdown for %s: %v", projectID, err)
}

// isSoftnetAlreadyGone reports whether err from a softnet control
// shutdown means softnet is not running — a missing control socket
// (softnet never finished starting, or already cleaned up on exit)
// or a refused connection (socket inode lingering but listener dead).
// Either case means "the shutdown goal is already met"; the caller
// treats it as benign instead of a daemon error.
func isSoftnetAlreadyGone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)
}

// stopIfPresent stops whatever the supervisor holds for k: a process
// this daemon spawned (running, down between runs, or ended) or a live
// one adopted from the previous daemon. The supervisor refuses to spawn
// over a key it holds, so every spawn that replaces a process calls
// this first.
func stopIfPresent(ctx context.Context, sup *supervisor.Supervisor, k supervisor.Key) error {
	if !sup.Status(k).Present {
		return nil
	}
	return sup.Stop(ctx, k)
}

// tcpPort and udpPort are host port numbers found free on one protocol.
// They are distinct types so a port probed on one protocol cannot be
// handed to a listener of the other without an explicit conversion.
type (
	tcpPort int
	udpPort int
)

// listenAddr is where iron-proxy listens on, or softnet dials, this port.
func (p tcpPort) listenAddr() string { return ironProxyListenAddr(int(p)) }

// listenAddr is where iron-proxy listens on, or softnet dials, this port.
func (p udpPort) listenAddr() string { return ironProxyListenAddr(int(p)) }

// ironProxyPorts are the host ports one iron-proxy instance listens on,
// all on softnet.HostLoopIP, each typed by the protocol iron-proxy binds
// it with. HTTP and HTTPS are TCP listeners; the DNS server
// listens on UDP only (pinned by e2e/test_iron_contract_11). A port free
// on TCP says nothing about the same number on UDP, and another
// process's UDP socket there makes iron-proxy exit on its DNS bind.
type ironProxyPorts struct {
	HTTP, HTTPS tcpPort
	DNS         udpPort
}

// listenOn returns c with its listen addresses set from p. It is
// the only code that sets an IronProxyConfig's listen addresses, so no
// caller pairs one port with another's listener.
func (p ironProxyPorts) listenOn(c IronProxyConfig) IronProxyConfig {
	c.HTTPListen = p.HTTP.listenAddr()
	c.HTTPSListen = p.HTTPS.listenAddr()
	c.DNSListen = p.DNS.listenAddr()
	return c
}

// recordIn stores p in info's recorded port fields.
func (p ironProxyPorts) recordIn(info *projectInfo) {
	info.HTTPPort = int(p.HTTP)
	info.HTTPSPort = int(p.HTTPS)
	info.DNSPort = int(p.DNS)
}

// ironProxyPorts returns the iron-proxy ports recorded in info.
func (info projectInfo) ironProxyPorts() ironProxyPorts {
	return ironProxyPorts{
		HTTP:  tcpPort(info.HTTPPort),
		HTTPS: tcpPort(info.HTTPSPort),
		DNS:   udpPort(info.DNSPort),
	}
}

func pickIronProxyPorts() (ironProxyPorts, error) {
	var p ironProxyPorts
	var err error
	if p.HTTP, err = pickTCPPort(); err != nil {
		return ironProxyPorts{}, fmt.Errorf("pick http port: %w", err)
	}
	if p.HTTPS, err = pickTCPPort(); err != nil {
		return ironProxyPorts{}, fmt.Errorf("pick https port: %w", err)
	}
	if p.DNS, err = pickUDPPort(); err != nil {
		return ironProxyPorts{}, fmt.Errorf("pick dns port: %w", err)
	}
	return p, nil
}

// pickTCPPort and pickUDPPort return a free ephemeral port of their
// protocol on softnet.HostLoopIP, the host iron-proxy binds (see
// ironProxyListenAddr). iron-proxy is a child process, so it can only be
// handed a number: the probe socket closes before the child binds, and
// another process can take the port in that window. Listeners the
// daemon binds itself use listenGuestAPI's bind-and-keep shape instead.
func pickTCPPort() (tcpPort, error) {
	l, err := net.Listen("tcp", net.JoinHostPort(softnet.HostLoopIP, "0"))
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return tcpPort(l.Addr().(*net.TCPAddr).Port), nil
}

func pickUDPPort() (udpPort, error) {
	c, err := net.ListenPacket("udp", net.JoinHostPort(softnet.HostLoopIP, "0"))
	if err != nil {
		return 0, err
	}
	defer c.Close()
	return udpPort(c.LocalAddr().(*net.UDPAddr).Port), nil
}

// listenGuestAPI binds a project's guest-API listener on an ephemeral
// port of softnet.HostLoopIP, where softnet forwards guest
// 192.168.127.1:81 (endpointFrom), and returns it with its port. The
// listener is kept open, so no other process can take the port between
// choosing it and serving on it.
func listenGuestAPI() (net.Listener, int, error) {
	ln, err := net.Listen("tcp", net.JoinHostPort(softnet.HostLoopIP, "0"))
	if err != nil {
		return nil, 0, err
	}
	return limitListener(ln, make(chan struct{}, guestAPIMaxConns)), ln.Addr().(*net.TCPAddr).Port, nil
}

// prependPathEnv returns env with dir prepended to the existing PATH
// entry, or a new PATH entry appended if env has none. Used to put the
// softnet symlink's directory ahead of the tart child's normal $PATH so
// `tart run --net-softnet` resolves it before any other binary literally
// named "softnet". Mutates and returns env in place.
func prependPathEnv(env []string, dir string) []string {
	for i, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			env[i] = "PATH=" + dir + ":" + strings.TrimPrefix(kv, "PATH=")
			return env
		}
	}
	return append(env, "PATH="+dir)
}

// tartGuestExec returns a RunScript that runs script inside name as
// root through guest (`sudo -n bash -s`, script on stdin) — the
// transport SetupVolumesPhase/SetupReposPhase need for their guest-side
// scans, clones, and mirror-dir checks. Each script is killed at
// timeout (reconcile.GuestExecTimeout in production), or when ctx ends,
// and fails with a *tart.OutputLimitError past stdoutLimit bytes of
// stdout (reconcile.GuestScriptOutputLimit in production) or
// tart.ExecOutputLimit of stderr.
func tartGuestExec(ctx context.Context, guest guestexec.GuestExec, name string, timeout time.Duration, stdoutLimit int64) RunScript {
	return func(script string) (stdout, stderr string, exitCode int, err error) {
		execCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		root := "root"
		so, se := tart.NewLimitedBuffer("stdout", stdoutLimit), tart.NewLimitedBuffer("stderr", tart.ExecOutputLimit)
		code, err := guest.Run(execCtx, name, guestexec.Command{
			Argv: []string{"bash", "-s"}, User: &root,
			Stdin: strings.NewReader(script), Stdout: so, Stderr: se,
		})
		for _, b := range []*tart.LimitedBuffer{so, se} {
			if over := b.Err(); over != nil {
				return so.String(), se.String(), -1, over
			}
		}
		return so.String(), se.String(), code, err
	}
}

// guestGitCACertPath returns the guest-side CA bundle path git trusts
// for a proxied clone — the merged system trust store devm exports as
// GIT_SSL_CAINFO (see internal/caenv's "SSL_CERT_FILE trap" warning
// against pointing at the raw devm.crt instead of the merged bundle).
func guestGitCACertPath() string {
	for _, v := range caenv.Vars {
		if v.Key == "GIT_SSL_CAINFO" {
			return v.Value
		}
	}
	return ""
}

// endpointFrom builds the loopback softnet Endpoint for a project's
// stashed projectInfo and the daemon's SNTP responder port. Every
// setPolicy push — CLI-driven or daemon-restart reconcile — goes through
// this builder so the wire shape is always complete: setPolicy keeps the
// previous endpoint on a nil push, so a caller building a partial Endpoint
// by hand would silently clobber whichever fields it left zero.
//
// GuestHTTP/GuestHTTPS are left "" when the corresponding port is 0
// (the guest-origin listener pair hasn't bound yet) rather than
// resolved through ironProxyListenAddr, which would otherwise produce
// "127.0.0.1:0" — a value that dials nothing but isn't empty either, so
// softnet's ft.GuestHTTP != "" deny guard can never fire on it. An
// empty string is unambiguous: softnet denies guest-originated `.test`
// traffic cleanly instead of the guest hanging on a dial to :0.
func endpointFrom(projectID string, info projectInfo, ntpPort int, tld string) *Endpoint {
	ports := info.ironProxyPorts()
	e := &Endpoint{
		HTTP:  ports.HTTP.listenAddr(),
		HTTPS: ports.HTTPS.listenAddr(),
		DNS:   ports.DNS.listenAddr(),
		NTP:   ironProxyListenAddr(ntpPort),
	}
	if info.GuestHTTPPort != 0 {
		e.GuestHTTP = ironProxyListenAddr(info.GuestHTTPPort)
	}
	if info.GuestHTTPSPort != 0 {
		e.GuestHTTPS = ironProxyListenAddr(info.GuestHTTPSPort)
	}
	if info.GuestAPIPort != 0 {
		e.GuestAPI = ironProxyListenAddr(info.GuestAPIPort)
	}
	// MacPorts and PeerHairpins are the two reverse-hairpin fields:
	// MacPorts rides on info (set at config-apply from
	// cfg.MacServices), and PeerHairpins is resolved live against the
	// peers index + ironProxyState so a dependent's rebind picks up
	// the fresh guest-origin ports without a stale map in-flight.
	// Empty maps / nil slices are omitempty on the wire.
	if len(info.MacPorts) > 0 {
		e.MacPorts = append([]int(nil), info.MacPorts...)
	}
	if ph := peersState.peerHairpinsFor(projectID, ironProxyState, tld); len(ph) > 0 {
		e.PeerHairpins = ph
	}
	return e
}

// projectInfo is the daemon's per-project state registry, keyed by
// projectID in ironProxyState (kept its historical variable name for
// diff hygiene). A daemon restart rebuilds it: AdoptIronProxies reads
// the ports back from iron-proxy's config and takes ProjectIP from the
// operator's addresses.
type projectInfo struct {
	HTTPPort  int
	HTTPSPort int
	DNSPort   int

	// PolicySocket is the unix socket path the running iron-proxy dials
	// for policy decisions — the grpc transform's target as recorded in
	// its on-disk config. Adoption serves the TransformService at exactly
	// this path (the config is the one source of truth for where the
	// proxy dials); empty when the config couldn't be read, in which case
	// adoption falls back to deriving the path.
	PolicySocket string

	// GuestHTTPPort / GuestHTTPSPort are the daemon's guest-origin listener
	// pair for this project — where softnet forwards `.test` traffic.
	// In-memory only: the listeners die with the daemon, so a restart
	// rebinds a fresh pair and re-pushes it (see rebindProjectListeners).
	GuestHTTPPort  int
	GuestHTTPSPort int

	// GuestAPIPort is the daemon's per-project guest-API HTTP listener
	// — where softnet forwards guest TCP 192.168.127.1:81. One mux
	// serves every devm → Mac call: /pop, /propose, /passthrough,
	// /refresh-bundle, /recipes/*. In-memory only, set at startVM
	// and cleared at stopVM via closeGuestAPIListener.
	GuestAPIPort int

	// ProjectIP is the project's allocated 127.42/16 loopback IP. All
	// ingress listeners (softnet direct ports, softnet SSH, daemon HTTP
	// proxy) bind on this IP. The operator allocates it; startVM,
	// applyIronProxy, adopt and SetProjectAddress bind it, and stopVM
	// clears it (unbindProjectIPAndRoutes).
	// Empty when the project is stopped.
	ProjectIP string

	// MacPorts is the set of Mac loopback ports this project's VM is
	// allowed to reach, extracted from the project's declared
	// mac_services at config-apply. Softnet's egress forwarder consults
	// this via ForwardTargets.MacPorts (threaded through endpointFrom)
	// to permit traffic to <name>.host.test:<port>. Nil / empty when the
	// project declares none.
	MacPorts []int
}

type projectInfoStore struct {
	mu sync.Mutex
	m  map[string]projectInfo
	// onChange, when set, is called with the project after each write
	// to its entry, once the lock is released. It is set under mu:
	// ironProxyState outlives any one host a test stands up.
	onChange func(project string)
}

func newIronProxyStore() *projectInfoStore {
	return &projectInfoStore{m: make(map[string]projectInfo)}
}

func (s *projectInfoStore) setOnChange(fn func(project string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onChange = fn
}

func (s *projectInfoStore) put(projectID string, info projectInfo) {
	s.mu.Lock()
	s.m[projectID] = info
	onChange := s.onChange
	s.mu.Unlock()
	if onChange != nil {
		onChange(projectID)
	}
}

func (s *projectInfoStore) get(projectID string) (projectInfo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[projectID]
	return v, ok
}

func (s *projectInfoStore) del(projectID string) {
	s.mu.Lock()
	delete(s.m, projectID)
	onChange := s.onChange
	s.mu.Unlock()
	if onChange != nil {
		onChange(projectID)
	}
}

// keys returns every project id currently tracked. Used by
// discoverSoftnet to walk the projects AdoptIronProxies has just
// rehydrated on daemon restart and rebuild softnetState for each.
func (s *projectInfoStore) keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.m))
	for k := range s.m {
		out = append(out, k)
	}
	return out
}

var ironProxyState = newIronProxyStore()

// bindProjectIP records ip, the address the operator allocated, as
// projectID's in ironProxyState.
func bindProjectIP(projectID, ip string) {
	info, _ := ironProxyState.get(projectID)
	info.ProjectIP = ip
	ironProxyState.put(projectID, info)
}

// unbindProjectIPAndRoutes is how stopVM, and a failed address move,
// give up projectID's IP: it drops the project's user routes, whose
// proxied ones dial the IP, then clears the IP. The operator releases
// an address only once the host reports it unbound, so no other project
// is given the IP while one of those routes still points at it. The LAN
// dispatcher routes by Host header alone, so such a route would reach
// the IP's new owner. The next start, or the next address move,
// installs the approved config's routes again.
// routes is nil only in tests that do not exercise routing.
func unbindProjectIPAndRoutes(ctx context.Context, routes *route.Routes, proxy *ProxyServer, projectID string) {
	if routes != nil {
		if err := dropUserRoutesFn(ctx, routes, proxy, projectID); err != nil {
			daemonlog.Errorf(ctx, "host: unbind project ip: drop the routes of %s: %v (continuing)", projectID, err)
		}
	}
	info, ok := ironProxyState.get(projectID)
	if ok && info.ProjectIP != "" {
		info.ProjectIP = ""
		ironProxyState.put(projectID, info)
	}
}

// isZeroProjectInfo reports whether info is the structural zero value.
// A hand-written check is required because projectInfo now carries a
// MacPorts []int slice, and slices aren't comparable with ==.
func isZeroProjectInfo(info projectInfo) bool {
	return info.HTTPPort == 0 && info.HTTPSPort == 0 &&
		info.DNSPort == 0 && info.PolicySocket == "" &&
		info.GuestHTTPPort == 0 && info.GuestHTTPSPort == 0 &&
		info.GuestAPIPort == 0 && info.ProjectIP == "" &&
		len(info.MacPorts) == 0
}

package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/devmbundle"
	"github.com/mdubb86/devm/internal/devmca"
	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/hostinfo"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/ironproxy"
	"github.com/mdubb86/devm/internal/provision"
	"github.com/mdubb86/devm/internal/reconcile"
	"github.com/mdubb86/devm/internal/render"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/wire"
)

// startOps are the project operations a start runs. *ProjectOps
// implements them; tests use a fake.
type startOps interface {
	approvedConfig(ctx context.Context, name, macCwd string) (schema.Config, error)
	vmStatus(ctx context.Context, name string) (vmState, error)
	startVM(ctx context.Context, req VMStartRequest) (VMStartResponse, error)
	applyIronProxy(ctx context.Context, req applyIronProxyRequest) (applyIronProxyResponse, error)
	requireIronProxyState(ctx context.Context, name string) error
	beginProvisioning(ctx context.Context, name string) error
	volumeSync(ctx context.Context, name, macCwd string) ([]string, error)
	repoClone(ctx context.Context, name, macCwd string) error
	flushProject(ctx context.Context, name string, purpose FlushProjectPurpose) error
	endProvisioning(ctx context.Context, name string)
	stopVM(ctx context.Context, name string, destroy bool) error
	lockProject(name string) func()
	destroyProjectSteps() []stopStep
	sshBundleFields(ctx context.Context, cfg schema.Config) (devmbundle.SSHBundleFields, error)
	setSSHAuthSock(ctx context.Context, sock string) error
}

var _ startOps = (*ProjectOps)(nil)

// startRunner runs `devm start` for a project in the daemon.
type startRunner struct {
	ops   startOps
	guest guestexec.GuestExec
	ident identity.Config
	// fingerprint is the daemon's Build.Fingerprint
	// (CurrentBundleFingerprint), stamped into the baseline the start
	// writes so the next reconcile does not see the bundle as drifted.
	fingerprint string
}

// rollbackStepTimeout bounds each step of a failed start's rollback. The
// rollback runs on its own contexts: a cancelled start still cleans up.
const rollbackStepTimeout = 30 * time.Second

// run runs one start to the end. Every event goes to emit, never from two
// goroutines at once; the returned result is also emitted last. ctx is
// the start's own context: when it ends, the start stops, rolls back as a
// failed start, and returns CANCELLED.
func (s *startRunner) run(ctx context.Context, req *hostv1.StartProjectRequest, emit func(*hostv1.StartEvent)) *hostv1.StartResult {
	var mu sync.Mutex
	r := &startRun{
		startRunner: s,
		name:        req.GetProject(),
		macCwd:      req.GetMacCwd(),
		req:         req,
		emit: func(ev *hostv1.StartEvent) {
			mu.Lock()
			defer mu.Unlock()
			emit(ev)
		},
	}
	err := r.start(ctx)
	res := &hostv1.StartResult{State: hostv1.StartState_START_STATE_SUCCEEDED}
	if err != nil {
		res.State = hostv1.StartState_START_STATE_FAILED
		if r.cancelled(ctx) {
			res.State = hostv1.StartState_START_STATE_CANCELLED
		}
		msg := err.Error()
		if errors.Is(err, errApproveRequired) {
			msg = approveRequiredMessage(err)
		}
		res.Error = &msg
		if r.stage != "" {
			stage := r.stage
			res.Stage = &stage
		}
		// A cancel is the user's call, and a refusal the user resolves
		// is theirs to fix; a cleanup that failed is neither.
		daemonFailure := res.State == hostv1.StartState_START_STATE_FAILED && !userRefusal(err)
		if daemonFailure || r.rollbackFailed {
			daemonlog.Errorf(ctx, "start: %s: %s at %q: %v", r.name, res.State, r.stage, err)
		} else {
			daemonlog.Infof(ctx, "start: %s: %s at %q: %v", r.name, res.State, r.stage, err)
		}
	} else {
		daemonlog.Infof(ctx, "start: %s: succeeded", r.name)
	}
	r.emit(&hostv1.StartEvent{Event: &hostv1.StartEvent_Result{Result: res}})
	return res
}

// startRun is one start's state.
type startRun struct {
	*startRunner
	name   string
	macCwd string
	req    *hostv1.StartProjectRequest
	emit   func(*hostv1.StartEvent)
	// stage is the label of the last step emitted.
	stage string
	// rollbackFailed is whether a failure's rollback left something
	// undone; the result's error carries what.
	rollbackFailed bool
	// cancelledAtFailure records, once a failure's rollback begins,
	// whether the start had been cancelled by then. A cancel that lands
	// during the rollback of an earlier failure does not make it a
	// cancelled start.
	cancelledAtFailure *bool
}

// cancelled reports whether the start ended because it was cancelled.
func (r *startRun) cancelled(ctx context.Context) bool {
	if r.cancelledAtFailure != nil {
		return *r.cancelledAtFailure
	}
	return ctx.Err() != nil
}

func (r *startRun) step(ctx context.Context, label string) {
	r.stage = label
	daemonlog.Infof(ctx, "start: %s: %s", r.name, label)
	r.emit(&hostv1.StartEvent{Event: &hostv1.StartEvent_Step{Step: &hostv1.Step{Label: label}}})
}

func (r *startRun) line(text string) {
	r.emit(&hostv1.StartEvent{Event: &hostv1.StartEvent_Line{Line: &hostv1.OutputLine{Text: text}}})
}

func (r *startRun) warnings(ctx context.Context, warnings []string) {
	for _, w := range warnings {
		daemonlog.Infof(ctx, "start: %s: warning: %s", r.name, w)
		r.emit(&hostv1.StartEvent{Event: &hostv1.StartEvent_Warning{Warning: &hostv1.Warning{Text: w}}})
	}
}

// start decides how to bring the project up — warm, adopt in place,
// recreate, recover a dirty VM, or cold start — and does it. What it
// provisions comes from the daemon's approval (cold start, adopt) or the
// applied baseline (already provisioned), never the working copy, which
// the guest can rewrite.
func (r *startRun) start(ctx context.Context) error {
	// Checked before anything touches the VM.
	stepTimeoutSeconds, err := installStepTimeout(r.req.InstallStepTimeoutSeconds)
	if err != nil {
		return err
	}

	r.step(ctx, "starting up")
	vmStatus, err := r.ops.vmStatus(ctx, r.name)
	if err != nil {
		return fmt.Errorf("query vm status: %w", err)
	}
	daemonlog.Infof(ctx, "start: %s: vm status: present=%v running=%v provisioned=%v", r.name, vmStatus.Present, vmStatus.Running, vmStatus.Provisioned)

	// A VM that already had a disk when the start began is one devm
	// committed to on an earlier start — its disk holds real, provisioned
	// state. Any failure in the cold-start / adopt-in-place tail must
	// leave that disk in place rather than delete it, so a transient
	// daemon-side error doesn't wipe out the user's work. A VM torn down
	// below resets this: the cold start that follows is truly fresh, and
	// a failure deletes what it created.
	preserveOnFail := vmStatus.Present

	// A VM with no baseline never finished provisioning, and its guest
	// can claim otherwise (start devm.target, write the first-boot
	// marker, clear the in-progress one). A cold start or an adopt on
	// that disk would keep its disk size and image and could skip
	// install and docker, while the baseline it writes claims the
	// approved config. It is recreated from the approved config instead,
	// and its guest is not asked anything.
	recreate := vmStatus.Present && !vmStatus.Provisioned
	dirty := false
	if !recreate && vmStatus.Running {
		// The VM process is up, but that alone doesn't say whether it's
		// provisioned. devm.target gates access until provisioning's
		// service-start phase succeeds. Retried on a transport error: a
		// flake here would misread a warm VM as not provisioned and
		// re-provision it.
		provisioned, err := r.guestTest(ctx, "probe devm.target", "systemctl", "is-active", "devm.target")
		if err != nil {
			return err
		}
		if provisioned {
			return r.alreadyProvisioned(ctx)
		}
		// /run/devm/provisioning is written before the composed script
		// starts and removed when it finishes: its presence means an
		// earlier provisioning run was interrupted and left the guest in
		// an unknown intermediate state.
		dirty, err = r.guestTest(ctx, "probe the provisioning marker", "test", "-f", "/run/devm/provisioning")
		if err != nil {
			return err
		}
	}

	// Every path from here changes a VM. A config the start would refuse
	// is refused first, so no VM is booted, adopted or torn down over it.
	// startVM and applyIronProxy load the approval again, and what they
	// return is what gets provisioned.
	approved, err := r.ops.approvedConfig(ctx, r.name, r.macCwd)
	if err != nil {
		return err
	}
	if err := RejectReservedHostname(approved, r.ident.TLD); err != nil {
		return err
	}

	switch {
	case recreate:
		r.step(ctx, "recreating (never finished provisioning)")
		if err := r.teardownVM(ctx); err != nil {
			return fmt.Errorf("tear down unprovisioned vm: %w", err)
		}
		preserveOnFail = false
	case vmStatus.Running && dirty:
		// Never provision onto a dirty slate: tear down and fall through
		// to a fresh cold start.
		r.step(ctx, "recovering (teardown + fresh start)")
		if err := r.teardownVM(ctx); err != nil {
			return fmt.Errorf("teardown dirty vm: %w", err)
		}
		preserveOnFail = false
	case vmStatus.Running:
		// Running with devm.target down and no interrupted provisioning,
		// on a VM devm provisioned before: started outside devm, e.g. a
		// direct `tart run` after `devm stop`. Adopt it in place: it is
		// already up and exec-ready, so it skips startVM, which is also
		// what normally spawns the project's iron-proxy; applyIronProxy
		// revives it. The daemon refuses unless devm.yaml matches its
		// approval, and answers with the approved config, which is what
		// gets provisioned.
		r.step(ctx, "adopting running vm")
		resp, err := r.ops.applyIronProxy(ctx, applyIronProxyRequest{Name: r.name, MacCwd: r.macCwd, ProjectIP: r.req.GetProjectIp()})
		if err != nil {
			return fmt.Errorf("ensure iron-proxy for adopt-in-place: %w", err)
		}
		if err := RejectReservedHostname(resp.Cfg, r.ident.TLD); err != nil {
			return r.teardownOnFail(ctx, err, preserveOnFail)
		}
		// The adopted VM was started by the user and nothing has been
		// provisioned on it: a failure to publish the socket leaves it
		// running.
		if err := r.publishSSHAuthSock(ctx, resp.Cfg); err != nil {
			return err
		}
		r.warnings(ctx, resp.Warnings)
		return r.provision(ctx, resp.Cfg, resp.SecretHashes, stepTimeoutSeconds, preserveOnFail)
	}

	// Cold start: the VM was stopped, or one was just torn down above.
	r.step(ctx, "starting vm")
	resp, err := r.ops.startVM(ctx, VMStartRequest{Name: r.name, MacCwd: r.macCwd, ProjectIP: r.req.GetProjectIp()})
	if err != nil {
		return fmt.Errorf("start vm: %w", err)
	}
	if err := RejectReservedHostname(resp.Cfg, r.ident.TLD); err != nil {
		return r.teardownOnFail(ctx, err, preserveOnFail)
	}
	if err := r.publishSSHAuthSock(ctx, resp.Cfg); err != nil {
		return r.teardownOnFail(ctx, err, preserveOnFail)
	}

	r.step(ctx, "waiting for vm ready")
	if err := waitVMExecReady(ctx, r.guest, r.name, 60*time.Second); err != nil {
		return r.teardownOnFail(ctx, fmt.Errorf("vm did not become ready: %w", err), preserveOnFail)
	}

	r.warnings(ctx, resp.Warnings)
	return r.provision(ctx, resp.Cfg, resp.SecretHashes, stepTimeoutSeconds, preserveOnFail)
}

// installStepTimeout returns the install()/startup() step timeout the
// request asks for: render.DefaultStepTimeoutSeconds when unset,
// otherwise a positive whole number of seconds.
func installStepTimeout(seconds *int32) (int, error) {
	if seconds == nil {
		return render.DefaultStepTimeoutSeconds, nil
	}
	if *seconds <= 0 {
		return 0, wire.InvalidInstallStepTimeout(strconv.Itoa(int(*seconds)))
	}
	return int(*seconds), nil
}

// guestTest runs argv in the guest, retrying once on a transport error,
// and reports whether it exited 0. Any exit is an answer; an
// unreachable guest is an error.
func (r *startRun) guestTest(ctx context.Context, what string, argv ...string) (bool, error) {
	code, err := guestexec.RunRetryTransport(ctx, r.guest, r.name, guestexec.Command{Argv: argv})
	if err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	return code == 0, nil
}

// publishSSHAuthSock hands the daemon's agent bridge the CLI's
// SSH_AUTH_SOCK when cfg lists ssh: aliases, so a guest-side ssh-agent
// connection can be served. The system-domain daemon can't reach the
// aqua session's agent socket itself; the CLI inherits it and is the one
// who knows.
func (r *startRun) publishSSHAuthSock(ctx context.Context, cfg schema.Config) error {
	if r.req.SshAuthSock == nil || cfg.SSH == nil || len(*cfg.SSH) == 0 {
		return nil
	}
	if err := r.ops.setSSHAuthSock(ctx, *r.req.SshAuthSock); err != nil {
		return fmt.Errorf("publish SSH_AUTH_SOCK: %w", err)
	}
	return nil
}

// alreadyProvisioned finishes a start of a VM that is running and
// provisioned (devm.target active): there is nothing to provision.
func (r *startRun) alreadyProvisioned(ctx context.Context) error {
	baseline, err := ReadStateSnapshot(r.ident, r.name)
	if err != nil {
		return fmt.Errorf("read the baseline of %s: %w", r.name, err)
	}
	if baseline == nil {
		return fmt.Errorf("%s is provisioned but has no baseline", r.name)
	}
	if err := r.publishSSHAuthSock(ctx, baseline.Cfg); err != nil {
		return err
	}
	// Re-assert the restricted egress authority mode, even though this
	// VM should already be restricted from its own start. Idempotent.
	r.ops.endProvisioning(ctx, r.name)
	// hostService.StartProject runs a start only once the start
	// registry admits it, one per project, so no other start of this
	// project is running: a config-being-applied record is one an
	// interrupted start left. Clearing it sends guest requests back to
	// the provisioned baseline, and lets reconcile, which refuses while
	// the record exists, work again.
	if err := ClearApplyingConfig(r.ident, r.name); err != nil {
		return fmt.Errorf("clear config being applied: %w", err)
	}
	r.step(ctx, "ready")
	return nil
}

// provision runs the provisioning tail shared by cold start (after
// startVM and the readiness wait) and adopt-in-place (the VM is already
// running and exec-ready). Any failure tears the VM down unless it's a
// post-install failure, in which case the VM is kept running for in-place
// debugging.
//
// Sequence: RunBundle (extracts /opt/devm and installs the CA iron-proxy
// needs to MITM a guest git clone, offline, still under LOCKED),
// beginProvisioning (softnet ENFORCED-behavior + authority passthrough),
// volumeSync (mutagen sessions for every entity), repoClone (cold-start
// guest git clone through the now CA-trusted iron-proxy), the initial
// sync flush, RunUser (packages/install:/docker/templates/startup:),
// endProvisioning (authority restricted), RunEnforced (services +
// devm.target) — the last two in that order so services never come up
// except under the project's real allowlist.
//
// secretHashes come from the same startVM or applyIronProxy response as
// cfg; the baseline records them and the request's address, so a daemon
// restart before the next reconcile can restore the project.
func (r *startRun) provision(ctx context.Context, cfg schema.Config, secretHashes map[string]string, stepTimeoutSeconds int, preserveOnFail bool) error {
	fail := func(msg string, err error) error {
		return r.teardownOnFail(ctx, fmt.Errorf("%s: %w", msg, err), preserveOnFail)
	}
	caPEM, err := os.ReadFile(devmca.GuestCertPath(r.ident))
	if err != nil {
		return fail("read CA root", err)
	}
	keys, err := ensureProjectSSHKeys(r.ident, cfg.Project.Name)
	if err != nil {
		return r.teardownOnFail(ctx, err, preserveOnFail)
	}

	// A precondition check: this project's iron-proxy state must exist
	// before provisioning proceeds.
	if err := r.ops.requireIronProxyState(ctx, cfg.Project.Name); err != nil {
		return fail("check iron-proxy state", err)
	}

	// Package drift for an existing VM: diff the baseline's packages
	// against the config so the boot script converges apt in its open
	// window. No baseline (a fresh VM) installs the full list anyway. A
	// baseline that does not parse stops the start and keeps the disk:
	// it is never a reason to delete the VM.
	var pkgAdds, pkgRemoves []string
	baseline, err := ReadStateSnapshot(r.ident, cfg.Project.Name)
	if err != nil {
		return r.teardownOnFail(ctx, fmt.Errorf("read baseline: %w", err), true)
	}
	if baseline != nil {
		pkgAdds, pkgRemoves = reconcile.PackageDrift(baseline.Cfg, cfg)
	}

	// Record the config being provisioned before the guest runs
	// anything: install() may call `devm snapshot restore`, and the
	// snapshot routes and guest gates answer from this record while it
	// exists. It is not the provisioned baseline — that is promoted below
	// only once provisioning succeeds, so a failed start leaves every
	// diff against what the guest actually has. teardownOnFail and the
	// post-install-failure return clear it.
	if err := WriteApplyingConfig(r.ident, cfg.Project.Name, cfg); err != nil {
		return fail("record config being applied", err)
	}

	// The guest mirrors the Mac's zone when it resolves; provisioning
	// does not depend on it.
	macTz, err := hostinfo.ResolveMacTimezone()
	if err != nil {
		daemonlog.Errorf(ctx, "start: %s: resolve mac timezone: %v (continuing; the guest stays at UTC)", r.name, err)
	}
	// Rendered once: the bundle ships this map and the baseline records
	// it, so the baseline is exactly what the guest was given.
	templates, err := render.RenderTemplatesByBasename(cfg, r.macCwd, r.ident.RuntimeDir(), cfg.Project.Name)
	if err != nil {
		return fail("render templates", err)
	}
	prov := &provision.Provisioner{
		Guest:               r.guest,
		VMName:              r.name,
		Cfg:                 cfg,
		CARootPEM:           caPEM,
		SSHAuthorizedPubkey: keys.authPub,
		SSHHostPriv:         keys.hostPriv,
		SSHHostPub:          keys.hostPub,
		WorkspaceVMPath:     r.macCwd,
		MacCwd:              r.macCwd,
		TLD:                 r.ident.TLD,
		DaemonRuntimeDir:    r.ident.RuntimeDir(),
		Templates:           templates,
		StepTimeoutSeconds:  stepTimeoutSeconds,
		PackageAdds:         pkgAdds,
		PackageRemoves:      pkgRemoves,
		MacTimezone:         macTz,
	}
	if cfg.SSH != nil && len(*cfg.SSH) > 0 {
		f, err := r.ops.sshBundleFields(ctx, cfg)
		if err != nil {
			return fail("fetch ssh bundle fields", err)
		}
		prov.SSHClientConfig = f.ClientConfig
		prov.SSHJumpClientPriv = f.JumpClientPriv
		prov.SSHKnownHostsAppend = f.KnownHostsAppend
		prov.SSHAgentBridgeUnit = f.AgentBridgeUnit
	}
	r.step(ctx, "provisioning")
	guestLine := func(_, line string) { r.line(line) }

	// RunBundle runs first, offline, still under LOCKED: the guest's
	// trust store must have the CA iron-proxy needs to MITM a guest git
	// clone before iron-proxy comes into the traffic path at all.
	if err := prov.RunBundle(ctx, guestLine); err != nil {
		return fail("provision bundle", err)
	}

	// softnet boots LOCKED. Flip it to ENFORCED-behavior and the egress
	// authority to passthrough now that the guest trusts the CA.
	if err := r.ops.beginProvisioning(ctx, r.name); err != nil {
		return fail("begin provisioning", err)
	}

	r.line("::devm:stage:volume-sync::")
	expectedSessionLabels, err := r.ops.volumeSync(ctx, r.name, r.macCwd)
	if err != nil {
		return fail("volume sync", err)
	}

	// Runs after volume sync so the mutagen sessions already established
	// pick up the freshly-cloned guest content on their own.
	r.line("::devm:stage:repo-clone::")
	if err := r.ops.repoClone(ctx, r.name, r.macCwd); err != nil {
		return fail("repo clone", err)
	}

	// install:/startup: read the workspace: wait for every session's
	// initial sync to settle so they don't race a converging first sync.
	if err := r.ops.flushProject(ctx, r.name, FlushForInitialSync); err != nil {
		return fail("wait for initial sync", err)
	}

	// User-phase failures (apt/install:/docker/templates/startup:) tear
	// down: the user's fix belongs in devm.yaml.
	if err := prov.RunUser(ctx, guestLine); err != nil {
		return fail("provision", err)
	}

	// Restrict the egress authority BEFORE services or devm.target come
	// up: services must never start except under the project's real
	// allowlist.
	r.ops.endProvisioning(ctx, r.name)

	if err := prov.RunEnforced(ctx, guestLine); err != nil {
		// A service-phase failure leaves the VM running for in-place
		// debugging: the user's fix is in devm.yaml, not in the VM. An
		// enforce-phase failure (devm's own enforcement broken) still
		// tears down.
		if provision.IsPostInstallFailure(err) {
			daemonlog.Infof(ctx, "start: %s: post-install failure; keeping the VM: %v", r.name, err)
			r.clearApplyingConfig(ctx)
			return fmt.Errorf("provision: %w", err)
		}
		return fail("provision", err)
	}

	// Promote the baseline now that provisioning is fully green, then
	// drop the config-being-applied record so guest requests answer from
	// it. Without a new baseline devm either treats the VM as never
	// provisioned or keeps going by the earlier one, so a failure here
	// fails the start; the VM and the record are kept.
	snap := StateSnapshot{
		Cfg:                   cfg,
		TemplateContents:      templates,
		SecretHashes:          secretHashes,
		ProxyVersion:          ironproxy.EmbeddedSha256(),
		MacCwd:                r.macCwd,
		BundleFingerprint:     r.fingerprint,
		ExpectedSessionLabels: expectedSessionLabels,
	}
	if err := WriteStateSnapshot(r.ident, cfg.Project.Name, snap); err != nil {
		return baselineWriteFailed(cfg.Project.Name, baseline != nil, err)
	}
	r.clearApplyingConfig(ctx)
	r.step(ctx, "ready")
	return nil
}

// baselineWriteFailed is the error of a start that provisioned name but
// could not record the applied config. A failed write leaves any earlier
// baseline in place, so what devm holds next depends on whether name had
// one.
func baselineWriteFailed(name string, hadBaseline bool, err error) error {
	if hadBaseline {
		return fmt.Errorf("%s is provisioned and running, but devm could not record the applied config: %w; "+
			"devm still holds the config applied before this start and treats it as the applied config "+
			"until a cold start records the new one: fix the cause, then run `devm stop`, then `devm start`", name, err)
	}
	return fmt.Errorf("%s is provisioned and running, but devm could not record the applied config: %w; "+
		"until a start records it, devm treats the VM as never provisioned: fix the cause, then run `devm start`, which recreates it", name, err)
}

// rollbackCtx is a fresh context for one rollback step, keeping ctx's
// values (the project the log binds) but not its cancel: the start's
// own may already be cancelled.
func rollbackCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), rollbackStepTimeout)
}

// teardownVM runs the steps of a teardown that undo the VM — stop it,
// terminate its sync sessions, delete it and remove its baseline — and
// none of those that end the project. The fresh VM that may follow is
// not provisioned until its own start finishes.
func (r *startRun) teardownVM(ctx context.Context) error {
	unlock := r.ops.lockProject(r.name)
	defer unlock()
	steps := r.ops.destroyProjectSteps()[:vmTeardownSteps]
	// Never interrupted: a rollback finishes even when the start was
	// cancelled. Each step has its own bound instead.
	stepCtx := func() (context.Context, context.CancelFunc) { return rollbackCtx(ctx) }
	_, _, err := runSteps(context.WithoutCancel(ctx), r.name, steps, stepCtx, func(string) {}, func(text string) {
		daemonlog.Errorf(ctx, "start: %s: teardown: %s", r.name, text)
	})
	return err
}

// teardownOnFail rolls back a start that failed with cause, and returns
// cause joined with any rollback failure.
func (r *startRun) teardownOnFail(ctx context.Context, cause error, preserve bool) error {
	if r.cancelledAtFailure == nil {
		cancelled := ctx.Err() != nil
		r.cancelledAtFailure = &cancelled
	}
	daemonlog.Infof(ctx, "start: %s: failed: %v; rolling back (preserve disk: %v)", r.name, cause, preserve)
	if err := r.rollback(ctx, preserve); err != nil {
		r.rollbackFailed = true
		return errors.Join(cause, err)
	}
	return cause
}

// rollback undoes a failed start and returns what it could not undo. It
// flushes the project's sessions first, so writes a failed
// install()/startup() made to the workspace reach the Mac before the
// guest side goes. preserve stops the VM with its disk intact, as `devm
// stop` does: a VM that held a provisioned disk when the start began
// keeps it. Otherwise the VM is torn down, so a failed fresh start
// leaves nothing half-created. Egress is restricted first: a start that
// failed inside its provisioning window leaves the project restricted
// even when a later rollback step fails.
func (r *startRun) rollback(ctx context.Context, preserve bool) error {
	restrictCtx, cancelRestrict := rollbackCtx(ctx)
	r.ops.endProvisioning(restrictCtx, r.name)
	cancelRestrict()

	// Guest requests go back to the provisioned baseline.
	r.clearApplyingConfig(ctx)

	flushCtx, cancel := rollbackCtx(ctx)
	defer cancel()
	if err := r.ops.flushProject(flushCtx, r.name, FlushBeforeTeardownPurpose); err != nil {
		daemonlog.Errorf(flushCtx, "start: %s: flush sessions before teardown: %v (continuing)", r.name, err)
	}

	if preserve {
		// Stopped, not destroyed: the sessions are paused, not
		// terminated, so the next start resumes them rather than running
		// the in-sync guard against a workspace the failed run may have
		// changed.
		stopCtx, cancel := rollbackCtx(ctx)
		defer cancel()
		if err := r.ops.stopVM(stopCtx, r.name, false); err != nil {
			return fmt.Errorf("stop VM %s: %w", r.name, err)
		}
		return nil
	}
	if err := r.teardownVM(ctx); err != nil {
		return fmt.Errorf("tear the VM down: %w", err)
	}
	return nil
}

// clearApplyingConfig drops the config-being-applied record when the
// start ends. A failure is logged, not returned: the start's outcome is
// already decided.
func (r *startRun) clearApplyingConfig(ctx context.Context) {
	if err := ClearApplyingConfig(r.ident, r.name); err != nil {
		daemonlog.Errorf(ctx, "start: %s: clear config being applied: %v", r.name, err)
	}
}

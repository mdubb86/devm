package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/devmca"
	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/projectdir"
	"github.com/mdubb86/devm/internal/reconcile"
	"github.com/mdubb86/devm/internal/render"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/shellquote"
	"github.com/mdubb86/devm/internal/snapshot"
	"github.com/mdubb86/devm/internal/sshkeys"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/mdubb86/devm/internal/wire"
)

// orphanWarning is the operator-facing warning for one orphan row from
// discoverOrphans. Reconcile and `devm status` both use it, so they
// emit identical wording. A directory whose name devm
// cannot manage gets a by-hand removal instruction instead of a
// `devm snapshot clear` that would refuse it.
func orphanWarning(cfg identity.Config, projectID string, m snapshot.Meta) string {
	if m.InvalidName {
		dir := filepath.Join(cfg.RuntimeDir(), projectID, projectdir.Snapshots, m.ArchiveName)
		return fmt.Sprintf("snapshot directory %q is not a valid snapshot name, so devm will not read or clear it; remove it by hand: rm -r %s", m.ArchiveName, shellquote.Quote(dir))
	}
	return fmt.Sprintf("snapshot %q orphaned (no yaml entry); run 'devm snapshot clear %s' or re-add to yaml", m.ArchiveName, m.ArchiveName)
}

// collectOrphanWarnings scans the project's snapshots directory and
// returns one warning string per orphan archive dir, plus logs each
// one at info level so a daemon-log reader sees it even when the
// response is discarded. Returns nil, nil when nothing is orphaned.
// A scan error is reported back verbatim: the caller decides whether
// to surface it (reconcile swallows it into the logs and continues —
// orphan surfacing is advisory).
func collectOrphanWarnings(ctx context.Context, cfg identity.Config, projectID string) ([]string, error) {
	orphans, err := discoverDeclaredOrphans(cfg, projectID)
	if err != nil {
		return nil, err
	}
	if len(orphans) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(orphans))
	for _, m := range orphans {
		daemonlog.Infof(ctx, "snapshot %s: orphaned (no yaml entry, invalid name: %t); project=%s", m.ArchiveName, m.InvalidName, projectID)
		out = append(out, orphanWarning(cfg, projectID, m))
	}
	return out, nil
}

// reconcileResult is what one reconcile of a project's approved config
// did and found.
type reconcileResult struct {
	Applied []reconcile.Change
	// CrossWiredAddress is the project's address when a foreign sshd
	// answers it there; the operator moves the project off it.
	CrossWiredAddress *string
	// AppliedIronProxy carries changes in BucketEgressRestart, and each
	// KindOriginChange also on Applied, whose egress the reconcile has
	// NOT applied: respawning iron-proxy (ProjectOps.applyIronProxy)
	// applies them. The reconcile never writes SecretHashes for these
	// changes; only a successful respawn does that. Empty for a VM that
	// is not running, whose egress changes are on Pending.
	AppliedIronProxy []reconcile.Change
	TeardownRequired []reconcile.Change
	// SandboxState is "running", "stopped", or "absent" (no VM). For a
	// VM that is absent, or stopped with no baseline, nothing is
	// diffed and every change list is empty: the next start creates (or
	// recreates) the VM from the whole approved config.
	SandboxState string
	// Pending carries the live-, egress- and restart-bucket changes of
	// a stopped VM, recorded but NOT applied: its next `devm start` cold
	// start applies them. Empty for a running VM, where live changes
	// appear in Applied.
	Pending []reconcile.Change
	// Warnings are non-fatal operator-facing messages emitted alongside
	// a successful reconcile. Current producers: one entry per orphan
	// snapshot archive dir (a <projectID>/snapshots/<name>/ with no
	// matching `snapshots:` entry) telling the operator to run
	// `devm snapshot clear <name>` or re-add it to yaml, and a route
	// that could not be installed. Any real failure elsewhere in
	// reconcile still refuses the whole call.
	Warnings []string
}

// ApplyLiver is the daemon-internal contract for applying live changes
// inside the guest. Real impl calls reconcile.ApplyLive; tests use a
// fake to skip shelling out.
//
// identCfg feeds reconcile.ApplyLive's mutagen-session branch
// (KindRepoChange/KindVolumeChange): it scopes mirror paths and the
// mutagen data dir to this daemon's identity.
type ApplyLiver interface {
	ApplyLive(ctx context.Context, changes []reconcile.Change, cfg schema.Config, templates map[string]string, repoRoot, daemonRuntimeDir, vmName string, caPEM, sshAuthPub, sshHostPriv, sshHostPub []byte, identCfg identity.Config) error
}

// realApplyLiver adapts reconcile.ApplyLive to the interface.
type realApplyLiver struct{ tr *tart.Tart }

func (r *realApplyLiver) ApplyLive(ctx context.Context, changes []reconcile.Change, cfg schema.Config, templates map[string]string, repoRoot, daemonRuntimeDir, vmName string, caPEM, sshAuthPub, sshHostPriv, sshHostPub []byte, identCfg identity.Config) error {
	mutagenBin, err := mutagenEnsureFn(identCfg.RuntimeDir())
	if err != nil {
		return fmt.Errorf("apply live: mutagen: extract binary: %w", err)
	}
	mutagenCLI := NewMutagenCLI(identCfg, mutagenBin, mutagen.OSExec)
	// A KindNetworkAdd/Remove change dispatches through the
	// AllowlistSetter reconcile.ApplyLive is given. reconcile.ApplyLive
	// can't construct one itself: internal/reconcile can't import
	// internal/host (this package already imports reconcile), so
	// AllowlistSetter is declared there as a local interface and
	// satisfied here by inProcessAllowlistSetter.
	return reconcile.ApplyLive(ctx, r.tr, vmName, changes, cfg, templates, repoRoot, daemonRuntimeDir, caPEM, sshAuthPub, sshHostPriv, sshHostPub, mutagenCLI, identCfg, inProcessAllowlistSetter{}, guestRepos{cli: mutagenCLI})
}

// guestRepos satisfies reconcile.GuestRepos with the code a start
// uses on a repo checkout in the guest.
type guestRepos struct {
	cli *mutagen.CLI
}

func (g guestRepos) CheckOnceSynced(ctx context.Context, exec reconcile.RunScript, projectID, label, guestPath, macMirror string) error {
	return checkRepoOnceSynced(ctx, g.cli, projectID, RunScript(exec), &SessionEntity{Label: label, GuestPath: guestPath}, macMirror)
}

func (g guestRepos) SetOrigin(ctx context.Context, exec reconcile.RunScript, label, guestPath, url string) error {
	return setOriginInGuest(ctx, RunScript(exec), &SessionEntity{Label: label, GuestPath: guestPath, Repo: &SessionRepoInfo{URL: url}})
}

// inProcessAllowlistSetter satisfies reconcile.AllowlistSetter for
// reconcile-triggered allowlist writes. A reconcile holds the project's
// lock across the ApplyLive call this setter is reached from, so
// SetAllowlist here does NOT re-acquire it. It sets policyAuthority
// only: the reconcile records the network change in the
// baseline with the rest of the reconcile (mergeLiveApplied), and only
// once all of it succeeded, so a later failure leaves the change pending
// and the baseline holds network.allow as declared, never the derived
// hosts. This is the only production implementer of
// reconcile.AllowlistSetter.
type inProcessAllowlistSetter struct{}

func (inProcessAllowlistSetter) SetAllowlist(ctx context.Context, name string, c schema.Config) error {
	allowlist, err := egressAllowlist(c)
	if err != nil {
		return err
	}
	policyAuthority.SetAllowlist(name, allowlist)
	return nil
}

// TartLister is the subset of *tart.Tart a reconcile uses to
// check VM running state before deciding whether to apply live changes.
type TartLister interface {
	List(ctx context.Context) ([]tart.VM, error)
}

// reconciler applies a project's approved config to its VM: the live
// changes in place, the egress changes by respawning iron-proxy, and
// reports what only a restart or a recreate applies. RunService builds
// one; ReconcileProject runs it.
type reconciler struct {
	cfg      identity.Config
	cache    *StateCache
	locks    *ProjectLocks
	starts   *StartStopRegistry
	apply    ApplyLiver
	packages PackagesApplier
	tr       TartLister
	sup      *supervisor.Supervisor
	// proxy is nil only in tests that do not exercise routing.
	proxy *ProxyServer
	// ironProxy respawns iron-proxy with the approved config.
	ironProxy ironProxyApplier
	// guest lists the guest's terminal sessions a recreate would hang
	// up.
	guest guestexec.GuestExec
}

// ironProxyApplier gives a project's iron-proxy the approved config
// (ProjectOps.applyIronProxyLocked); the caller holds the project lock.
type ironProxyApplier interface {
	applyIronProxyLocked(ctx context.Context, req applyIronProxyRequest) (applyIronProxyResponse, error)
}

// projectSSHKeys are a project's ssh keys: the key the guest authorizes
// and the guest sshd's host key.
type projectSSHKeys struct {
	authPub, hostPriv, hostPub []byte
}

// ensureProjectSSHKeys returns project's ssh keys, generating any that
// are missing.
func ensureProjectSSHKeys(cfg identity.Config, project string) (projectSSHKeys, error) {
	authPub, err := sshkeys.EnsureProjectKeypair(cfg, project)
	if err != nil {
		return projectSSHKeys{}, fmt.Errorf("ensure project ssh keypair: %w", err)
	}
	hostPriv, hostPub, err := sshkeys.EnsureProjectHostKey(cfg, project)
	if err != nil {
		return projectSSHKeys{}, fmt.Errorf("ensure project ssh host key: %w", err)
	}
	return projectSSHKeys{authPub: authPub, hostPriv: hostPriv, hostPub: hostPub}, nil
}

// lockForReconcile takes name's project lock for a reconcile, which is
// refused while the project's start runs. A start takes the lock only
// for each of its steps, so one that began while the reconcile waited
// for the lock is checked for again once the reconcile holds it:
// running between the start's steps, the reconcile would change the VM
// under it.
func (rc *reconciler) lockForReconcile(name string) (unlock func(), err error) {
	refusal := &ConflictError{Err: errors.New(StartRunningRefusal(name))}
	if rc.starts.startActive(name) {
		return nil, refusal
	}
	unlock = rc.locks.Lock(name)
	if rc.starts.startActive(name) {
		unlock()
		return nil, refusal
	}
	return unlock, nil
}

// reconcileLocked diffs name's approved config against its baseline,
// applies the live changes to a running VM and advances the baseline,
// and returns what it applied and what is left. macCwd is the project's
// Mac folder, where its devm.yaml lives. A refusal the user resolves is
// a *ConflictError or *PreconditionError; anything else is a failure.
// The caller holds the project lock.
//
// cache is read for the current bundle fingerprint so ComputeAllChanges
// can emit KindBundleRefresh when the stored snapshot's
// BundleFingerprint has drifted from what the daemon would stamp now.
func (rc *reconciler) reconcileLocked(ctx context.Context, name, macCwd string, keys projectSSHKeys) (reconcileResult, error) {
	cfg := rc.cfg

	// A start records the config it is applying until it finishes,
	// and guest requests are answered from that record meanwhile. A
	// reconcile now would advance only the baseline, so a gate it
	// closes would stay open. A start clears it when it ends; one it
	// could not clear stays until the next `devm start` clears it.
	if applying, err := ReadApplyingConfig(cfg, name); err != nil {
		return reconcileResult{}, fmt.Errorf("read config being applied: %w", err)
	} else if applying != nil {
		return reconcileResult{}, &ConflictError{Err: fmt.Errorf("a start of %s is in progress or was interrupted; run `devm start` to finish it, then reconcile", name)}
	}

	// The folder belongs to the project set up or approved there;
	// see BindFolder. Nothing is approved here: a project with no
	// approval is refused until `devm approve`.
	if err := folderBindingError(CheckFolderBinding(cfg, name, macCwd, DaemonFolderSkip)); err != nil {
		return reconcileResult{}, err
	}

	// What this reconcile applies is the config parsed from the
	// approved bytes, never the working copy: the guest can rewrite the
	// synced devm.yaml at any moment.
	approved, err := loadApprovedConfig(cfg, name, macCwd)
	if err := approvedConfigError(err); err != nil {
		return reconcileResult{}, err
	}
	// The config passed approval: the folder is this project's now
	// (a folder teardown released is bound again here).
	if err := folderBindingError(BindFolder(cfg, name, macCwd, DaemonFolderSkip)); err != nil {
		return reconcileResult{}, err
	}
	_, bindings, err := egressPolicy(cfg, approved)
	if err := egressPolicyError(err); err != nil {
		return reconcileResult{}, err
	}
	newSecretHashes := secretHashesFromBindings(bindings)

	// Check VM state. If not running, don't apply anything — changes
	// get picked up at next cold-start's provisioner bundle pipe.
	vms, err := rc.tr.List(ctx)
	if err != nil {
		return reconcileResult{}, fmt.Errorf("tart list: %w", err)
	}
	exists, running := false, false
	for _, vm := range vms {
		if vm.Name == name {
			exists, running = true, vm.Running
			break
		}
	}

	// The baseline is the config the last start provisioned and
	// later reconciles advanced.
	oldSnap, err := ReadStateSnapshot(cfg, name)
	if err != nil {
		return reconcileResult{}, fmt.Errorf("read state: %w", err)
	}

	// Without a VM, or without a baseline, there is nothing to diff:
	// the next start creates the VM, or recreates one that never
	// finished provisioning, from the whole approved config. A diff
	// against the zero config would offer to recreate a VM over the
	// project's own name.
	if !running && (!exists || oldSnap == nil) {
		state := "stopped"
		if !exists {
			state = "absent"
		}
		return reconcileResult{SandboxState: state, Warnings: orphanWarnings(ctx, cfg, name)}, nil
	}
	// A running VM with no baseline never finished a devm start: a
	// first start whose services stage failed keeps its VM, and a VM
	// can be started outside devm. Reconciling it would apply a diff
	// against the zero config and replace the project's routes with
	// the zero config's none. The next start recreates it.
	if running && oldSnap == nil {
		return reconcileResult{}, &ConflictError{Err: fmt.Errorf("%s is running but devm never finished provisioning it, so there is no applied config to reconcile; run `devm start`, which recreates it from the approved config", name)}
	}
	base := oldSnap.Cfg
	lastAppliedTemplates := oldSnap.TemplateContents
	oldSecretHashes := oldSnap.SecretHashes
	storedBundleFingerprint := oldSnap.BundleFingerprint
	// Carried forward unless this reconcile creates or terminates a
	// mutagen session, which re-derives it below.
	expectedSessionLabels := oldSnap.ExpectedSessionLabels

	changes, err := reconcile.ComputeAllChanges(
		base, approved, macCwd, cfg.RuntimeDir(), lastAppliedTemplates,
		oldSecretHashes, newSecretHashes,
		storedBundleFingerprint, CurrentBundleFingerprint(rc.cache),
	)
	if err != nil {
		return reconcileResult{}, fmt.Errorf("diff: %w", err)
	}

	// Orphan surfacing: a snapshot archive dir with no matching
	// `snapshots:` entry becomes a non-fatal warning. Fail-loud would
	// break the reconcile loop for operators who've just removed an
	// entry; the archive bytes are still on disk and still restorable
	// out-of-band, so this is information, not a failure. A scan
	// failure is logged and ignored for the same reason — the rest of
	// reconcile has nothing to gain from refusing on a readdir error.
	// What counts as declared is the applied config the snapshot
	// routes honour: snapshot entries change only on a restart.
	warnings := orphanWarnings(ctx, cfg, name)

	// Partition into live, iron-proxy-restart, and VM-cycle changes.
	// A stopped VM's next cold start renders iron-proxy from the
	// approved config and applies its restart-bucket changes, so
	// those are pending with the live ones; only a teardown-bucket
	// change needs a recreate. Nothing touches iron-proxy, the
	// project IP or routes for a VM that is off.
	//
	// An origin change is live (the guest checkout's origin) and, on
	// a running VM, also an iron-proxy change: the repo's credential
	// moves to the new origin's host only when iron-proxy is
	// respawned with it, and that respawn records the origin.
	var live, ironProxy, teardown []reconcile.Change
	for _, c := range changes {
		switch {
		case c.Bucket() == reconcile.BucketLive:
			live = append(live, c)
			if c.Kind == reconcile.KindOriginChange && running {
				ironProxy = append(ironProxy, c)
			}
		case c.Bucket() == reconcile.BucketEgressRestart && running:
			ironProxy = append(ironProxy, c)
		case c.Bucket() == reconcile.BucketEgressRestart, c.Bucket() == reconcile.BucketRestartVM && !running:
			live = append(live, c)
		default:
			teardown = append(teardown, c)
		}
	}

	// Self-heal: a running VM whose iron-proxy is missing or stale
	// gets a synthetic KindIronProxyDown change appended, even when
	// the config diff itself is empty. This rides the AppliedIronProxy
	// path, which respawns iron-proxy. Gated on running: a stopped VM
	// has no live iron-proxy to heal.
	if running {
		if ComputeProxyHealth(cfg, rc.sup, rc.proxy, name).Status != wire.ProxyOK {
			ironProxy = append(ironProxy, reconcile.Change{Kind: reconcile.KindIronProxyDown})
		}
	}

	// SSH-endpoint verify: a running project's :22 must be answered by
	// its own guest sshd. A foreign host key means the ProjectIP is
	// cross-wired — a listener outside daemon state (typically an
	// orphaned VM's softnet) owns the bind. The reconcile reports the
	// address and carries on there; the operator then moves the project
	// to a fresh one. Only a definitive key MISMATCH is reported: a
	// failed or non-SSH handshake can be a booting guest or a wedged
	// sshd, where a move would churn addresses for nothing — those log
	// loudly and stay put.
	var crossWired *string
	if running {
		if info, ok := ironProxyState.get(name); ok && info.ProjectIP != "" {
			addr := info.ProjectIP
			verr := verifySSHHostKey(sshVerifyAddr(addr), keys.hostPub, sshVerifyTimeout)
			var mismatch *sshHostKeyMismatchError
			switch {
			case verr == nil:
				// healthy
			case errors.As(verr, &mismatch):
				daemonlog.Errorf(ctx, "host: reconcile: %s is cross-wired (%v); reporting it for a move", name, verr)
				crossWired = &addr
			default:
				daemonlog.Errorf(ctx, "host: reconcile: ssh endpoint check for %s inconclusive (not healing): %v", name, verr)
			}
		}
	}

	if !running {
		// Skip apply + snapshot write; return classification only.
		// The next cold start applies what is on Pending. A teardown
		// change needs a recreate, which the CLI offers: a start
		// keeps the disk.
		return reconcileResult{
			TeardownRequired: teardown,
			SandboxState:     "stopped",
			Pending:          live,
			Warnings:         warnings,
		}, nil
	}

	// Apply live changes. On failure, return error and don't
	// touch the snapshot — same as if the request never happened.
	if len(live) > 0 {
		caPEM, err := os.ReadFile(devmca.GuestCertPath(cfg))
		if err != nil {
			return reconcileResult{}, fmt.Errorf("read CA root: %w", err)
		}
		// Packages converge first: a template installer applied in the
		// same reconcile may invoke binaries the new packages provide.
		// Package changes stay in `live` for the snapshot merge below;
		// ApplyLive has no case for them and skips them.
		//
		// snapCfg is `base` (the OLD snapshot cfg), not approved: the
		// applier rebuilds and restores the iron-proxy config the
		// running proxy currently reflects — the last-applied state.
		// Pending egress changes computed in this same reconcile are
		// applied afterwards by the iron-proxy respawn
		// (AppliedIronProxy), not here.
		var pkgAdds, pkgRemoves []string
		for _, c := range live {
			switch c.Kind {
			case reconcile.KindPackageAdd:
				pkgAdds = append(pkgAdds, c.Key)
			case reconcile.KindPackageRemove:
				pkgRemoves = append(pkgRemoves, c.Key)
			}
		}
		if len(pkgAdds)+len(pkgRemoves) > 0 {
			if err := rc.packages.ApplyPackages(ctx, name, base, macCwd, pkgAdds, pkgRemoves); err != nil {
				return reconcileResult{}, fmt.Errorf("apply packages: %w", err)
			}
		}
		// Rendered once: a piped bundle ships this map, and the
		// baseline records it, so the baseline is exactly what the
		// guest was given.
		templates, err := render.RenderTemplatesByBasename(approved, macCwd, cfg.RuntimeDir(), name)
		if err != nil {
			return reconcileResult{}, fmt.Errorf("render templates: %w", err)
		}
		if err := rc.apply.ApplyLive(ctx, live, approved, templates, macCwd, cfg.RuntimeDir(), name, caPEM, keys.authPub, keys.hostPriv, keys.hostPub, cfg); err != nil {
			return reconcileResult{}, fmt.Errorf("apply live: %w", err)
		}
		// Snapshot merge rule (§Decisions.9): merge only the
		// live-applied fields onto old_cfg so pending teardown
		// changes keep re-surfacing.
		merged := mergeLiveApplied(base, approved, live)
		// A live reconcile that created or terminated mutagen
		// sessions re-derives the expected session labels from the
		// config it leaves applied, with volumeSync's formula,
		// so the monitor neither misses a new session nor reports a
		// removed one as missing.
		if liveMutatesMutagenSessions(live) {
			// Labels do not depend on the origin, which merged keeps
			// at the baseline's (none, for a baseline recorded before
			// origins were approved) until iron-proxy applies it.
			labelled := merged
			labelled.Files.Origin = approved.Files.Origin
			entities, err := BuildEntities(&labelled, macCwd)
			if err != nil {
				return reconcileResult{}, fmt.Errorf("build entities for expected session labels: %w", err)
			}
			expectedSessionLabels = ExpectedSessionLabelsFromEntities(entities)
			rc.cache.SetMutagenExpectedLabels(name, expectedSessionLabels)
		}
		// A piped bundle gave the guest exactly templates; with no
		// pipe the guest keeps the installers the baseline records.
		// Any change to a rendering is a template change, which
		// pipes, so the two cases cover every reconcile.
		mergedTemplates := oldSnap.TemplateContents
		if reconcile.PipesBundle(live) {
			mergedTemplates = templates
		}
		// projectIP is read once here: it feeds the expose-map push.
		var projectIP string
		if info, ok := ironProxyState.get(name); ok {
			projectIP = info.ProjectIP
		}

		// Ingress: re-push softnet's expose map from the current cfg so
		// a live service/port change adds or drops host listeners.
		// Independent of egress policy. Pushed BEFORE the snapshot write
		// so a push failure leaves the baseline untouched — the
		// "on failure, don't touch the snapshot" contract — and the
		// user's retry re-attempts the (idempotent, fully declarative)
		// push instead of silently skipping it against an advanced
		// baseline.
		if err := pushExposeMap(name, computeExposeMap(approved, projectIP)); err != nil {
			return reconcileResult{}, fmt.Errorf("push expose map: %w", err)
		}
		if err := pushTestHosts(name, computeDirectTestHosts(approved)); err != nil {
			return reconcileResult{}, fmt.Errorf("push test hosts: %w", err)
		}
		if rc.proxy != nil {
			warning, err := installConfigRoutes(ctx, rc.proxy.routes, rc.proxy, name, merged)
			if err != nil {
				return reconcileResult{}, fmt.Errorf("install routes: %w", err)
			}
			if warning != "" {
				warnings = append(warnings, warning)
			}
		}
		// The baseline advances in place: what this reconcile did
		// not apply (the iron-proxy version the start stamped, for
		// one) is kept.
		advanced := *oldSnap
		advanced.Cfg = merged
		advanced.TemplateContents = mergedTemplates
		advanced.MacCwd = macCwd
		advanced.BundleFingerprint = CurrentBundleFingerprint(rc.cache)
		advanced.ExpectedSessionLabels = expectedSessionLabels
		if err := WriteStateSnapshot(cfg, name, advanced); err != nil {
			return reconcileResult{}, fmt.Errorf("write state: %w", err)
		}
	} else if rc.proxy != nil {
		warning, err := installConfigRoutes(ctx, rc.proxy.routes, rc.proxy, name, base)
		if err != nil {
			return reconcileResult{}, fmt.Errorf("install routes: %w", err)
		}
		if warning != "" {
			warnings = append(warnings, warning)
		}
	}

	return reconcileResult{
		Applied:           live,
		CrossWiredAddress: crossWired,
		AppliedIronProxy:  ironProxy,
		TeardownRequired:  teardown,
		SandboxState:      "running",
		Warnings:          warnings,
	}, nil
}

// orphanWarnings is collectOrphanWarnings for a reconcile, which
// reports a failed scan and carries on: orphan surfacing is advisory.
func orphanWarnings(ctx context.Context, cfg identity.Config, projectID string) []string {
	warnings, err := collectOrphanWarnings(ctx, cfg, projectID)
	if err != nil {
		daemonlog.Errorf(ctx, "host: reconcile: orphan scan for %s failed (continuing): %v", projectID, err)
	}
	return warnings
}

// liveMutatesMutagenSessions reports whether applied carries any
// change that live-reconcile routes through applyMutagenSessionChange
// — i.e. a change that creates or terminates a mutagen sync session
// and therefore invalidates the previously stamped
// ExpectedSessionLabels. KindVolumeChange covers volume add / remove /
// retarget; KindRepoChange covers a repo label rename or primary
// toggle. Other BucketLive kinds (env, path, template, …) don't touch
// the session set, so this is a no-op for them and the stored
// expected-labels list carries forward unchanged.
func liveMutatesMutagenSessions(applied []reconcile.Change) bool {
	for _, c := range applied {
		switch c.Kind {
		case reconcile.KindVolumeChange, reconcile.KindRepoChange:
			return true
		}
	}
	return false
}

// mergeLiveApplied returns a cfg that equals old_cfg except in the
// exact fields represented by the applied Change list — those come
// from new_cfg. Pending teardown-required fields on the same service
// (or elsewhere) MUST stay at their old_cfg values so they keep
// re-surfacing on subsequent reconciles.
//
// Granularity: env is by-key (top-level or per-service); path is
// wholesale; network by-list-membership; per-service subfield changes
// touch ONLY that subfield on the service; repos and commands (both
// live inside Config.Repos) and volumes are wholesale on their
// respective top-level map.
func mergeLiveApplied(old, new schema.Config, applied []reconcile.Change) schema.Config {
	merged := old
	// A piped bundle gave the guest new's devm.sh and devm.me.sh, and
	// its templates were rendered from new's files. The origin is not
	// among them: only the iron-proxy respawn that applies it records
	// it.
	if reconcile.PipesBundle(applied) {
		origin := merged.Files.Origin
		merged.Files = new.Files
		merged.Files.Origin = origin
	}
	// Copy service map before mutating so we don't alias old_cfg's map.
	if len(applied) > 0 {
		copied := make(map[string]schema.Service, merged.Services.Len())
		for k, v := range merged.Services.Entries {
			copied[k] = v
		}
		merged.Services = schema.OrderedMap[schema.Service]{
			Entries: copied,
			Order:   append([]string(nil), merged.Services.Order...),
		}
	}

	for _, c := range applied {
		switch c.Kind {
		case reconcile.KindEnvAdd, reconcile.KindEnvRemove, reconcile.KindEnvChange:
			if c.Service == "" {
				// Global env change.
				merged.Env = new.Env
			} else {
				// Per-service env change — replace only that service's Env map.
				svc, _ := merged.Services.Get(c.Service)
				if newSvc, ok := new.Services.Get(c.Service); ok {
					svc.Env = newSvc.Env
				} else {
					// Service was removed in new_cfg; drop it from merged too.
					merged.Services.Delete(c.Service)
					continue
				}
				merged.Services.Set(c.Service, svc)
			}
		case reconcile.KindOriginChange:
			// Recorded by the iron-proxy respawn once iron-proxy runs
			// with it (applyIronProxyRequest.RecordOrigin), so a failed
			// respawn leaves the change pending.
		case reconcile.KindPathChange:
			merged.Path = new.Path
		case reconcile.KindGuestGateChange:
			merged.Guest = new.Guest
		case reconcile.KindCronAdd, reconcile.KindCronRemove, reconcile.KindCronChange:
			merged.Cron = new.Cron
		case reconcile.KindNetworkAdd, reconcile.KindNetworkRemove:
			merged.Network = new.Network
		case reconcile.KindRepoChange, reconcile.KindCommandsChange:
			// Both live inside Config.Repos; wholesale replace covers both.
			merged.Repos = new.Repos
		case reconcile.KindVolumeChange:
			merged.Volumes = new.Volumes
		case reconcile.KindTemplateChange:
			svc, _ := merged.Services.Get(c.Service)
			if newSvc, ok := new.Services.Get(c.Service); ok {
				svc.Templates = newSvc.Templates
			} else {
				merged.Services.Delete(c.Service)
				continue
			}
			merged.Services.Set(c.Service, svc)
		case reconcile.KindServiceExecChange:
			svc, _ := merged.Services.Get(c.Service)
			if newSvc, ok := new.Services.Get(c.Service); ok {
				svc.ExecFunc = newSvc.ExecFunc
				svc.ExecArgv = newSvc.ExecArgv
				merged.Services.Set(c.Service, svc)
			}
		case reconcile.KindServiceRestartChange:
			svc, _ := merged.Services.Get(c.Service)
			if newSvc, ok := new.Services.Get(c.Service); ok {
				svc.Restart = newSvc.Restart
				merged.Services.Set(c.Service, svc)
			}
		case reconcile.KindServiceAfterChange:
			svc, _ := merged.Services.Get(c.Service)
			if newSvc, ok := new.Services.Get(c.Service); ok {
				svc.After = newSvc.After
				merged.Services.Set(c.Service, svc)
			}
		case reconcile.KindServiceWorkdirChange:
			svc, _ := merged.Services.Get(c.Service)
			if newSvc, ok := new.Services.Get(c.Service); ok {
				svc.WorkDir = newSvc.WorkDir
				merged.Services.Set(c.Service, svc)
			}
		case reconcile.KindServiceUserChange:
			svc, _ := merged.Services.Get(c.Service)
			if newSvc, ok := new.Services.Get(c.Service); ok {
				svc.User = newSvc.User
				merged.Services.Set(c.Service, svc)
			}
		case reconcile.KindServiceSystemdOverrideChange:
			svc, _ := merged.Services.Get(c.Service)
			if newSvc, ok := new.Services.Get(c.Service); ok {
				svc.Systemd = newSvc.Systemd
				merged.Services.Set(c.Service, svc)
			}
		case reconcile.KindServiceHostnameChange:
			svc, _ := merged.Services.Get(c.Service)
			if newSvc, ok := new.Services.Get(c.Service); ok {
				svc.Hostname = newSvc.Hostname
				merged.Services.Set(c.Service, svc)
			}
		case reconcile.KindServiceDirectChange:
			svc, _ := merged.Services.Get(c.Service)
			if newSvc, ok := new.Services.Get(c.Service); ok {
				svc.Direct = newSvc.Direct
				merged.Services.Set(c.Service, svc)
			} else {
				merged.Services.Delete(c.Service)
			}
		case reconcile.KindPortAdd, reconcile.KindPortRemove, reconcile.KindPortChange:
			svc, _ := merged.Services.Get(c.Service)
			if newSvc, ok := new.Services.Get(c.Service); ok {
				svc.Port = newSvc.Port
				svc.BindIP = newSvc.BindIP
				merged.Services.Set(c.Service, svc)
			}
		case reconcile.KindPackageAdd, reconcile.KindPackageRemove:
			merged.Packages = new.Packages
		}
	}
	return merged
}

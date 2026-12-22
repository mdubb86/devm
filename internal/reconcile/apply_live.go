package reconcile

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/devmbundle"
	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/guestpath"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
)

// ApplyLive runs every BucketLive change through the corresponding
// operation. Non-LIVE changes in the slice are skipped silently (caller
// is expected to handle them via the recreate path).
//
// Template changes are coalesced — any number of KindTemplateChange
// entries trigger a SINGLE invocation of the in-sandbox dispatcher,
// which re-runs every installer (cheap; identical content is an
// idempotent atomic rewrite). Any env, path, commands, or template
// change re-builds the devmbundle from cfg + repoRoot and pipes it into
// the guest at /opt/devm/ before the dispatcher runs, so the sandbox
// always executes the latest rendered content — nothing is written to
// the host workspace. A commands change rides this same rebuild because
// the commands manifest that backs the guest's `run <name>` dispatcher
// is written into every bundle rebuild alongside env/templates. Path
// changes ride the same rebuild as env changes because
// render.RenderEtcEnvironment folds cfg.Path into /etc/environment's PATH= line
// (there's no separate path-only artifact to pipe).
// A BucketRestartVM change (e.g. KindMemoryChange, or any repo or
// volume change) is NOT live-applied — the caller routes it through the
// recreate path (VM stop + cold start) instead. For each changed
// template, this function logs a "consuming services may need restart"
// record. identCfg supplies the TLD the bundle renders with.
//
// A KindOriginChange sets the guest checkout's origin to the newly
// approved one (applyOriginChanges); the credential's new host is the
// iron-proxy respawn's, which the reconcile handler dispatches.
//
// KindNetworkAdd/KindNetworkRemove entries are batched: any number of
// them in one call dispatch a SINGLE applyNetworkChange, handing
// allowlistClient cfg, from which it sets the whole allowlist cfg
// applies rather than a delta summed from the individual changes. The
// allowlist is derived daemon-side, by the same function an iron-proxy
// spawn and recoverProjectState use, so every path gives the authority
// the same set.
//
// templates are cfg's template installers by basename, rendered by the
// caller, which records the same map as the baseline's when the bundle
// is piped.
//
// Returns the first error encountered; later changes are not attempted
// after a failure so the snapshot stays coherent on retry.
func ApplyLive(ctx context.Context, tr *tart.Tart, vmName string, changes []Change, cfg schema.Config, templates map[string]string, repoRoot, daemonRuntimeDir string, caPEM, sshAuthPub, sshHostPriv, sshHostPub []byte, identCfg identity.Config, allowlistClient AllowlistSetter, repos GuestRepos) error {
	var templateChanges []Change
	var originChanges []Change
	var networkChangesPresent bool
	for _, c := range changes {
		if c.Bucket() != BucketLive {
			continue
		}
		switch c.Kind {
		case KindPortAdd, KindPortRemove, KindPortChange:
			// No guest-side action needed: host<->guest port publishing is
			// softnet's ingress listeners, reconciled off the merged config
			// snapshot elsewhere — not applied here.
		case KindTemplateChange:
			templateChanges = append(templateChanges, c)
		case KindEnvAdd, KindEnvRemove, KindEnvChange, KindPathChange, KindCommandsChange,
			KindCronAdd, KindCronRemove, KindCronChange, KindBundleRefresh,
			KindScriptAdd, KindScriptRemove, KindScriptChange:
			// The bundle rebuild below (PipesBundle) applies these.
		case KindGuestGateChange:
			// Nothing runs in the guest: the daemon's guest-request gates
			// read the applied config, which the snapshot merge updates.
		case KindServiceDirectChange:
			// Ingress for direct services is pushed to softnet's
			// declarative expose map by the daemon, not applied in-guest.
		case KindOriginChange:
			originChanges = append(originChanges, c)
		case KindNetworkAdd, KindNetworkRemove:
			// Batched: any number of KindNetworkAdd/Remove entries in this
			// change set dispatch as ONE applyNetworkChange call carrying
			// cfg's full new allowlist — the PolicyAuthority's Set API
			// takes the whole list atomically, so there's no per-change
			// incremental add/remove to apply here.
			networkChangesPresent = true
		}
	}

	if PipesBundle(changes) {
		// Rebuild the bundle and pipe it into the guest at /opt/devm/ —
		// same mechanism the provisioner uses at cold-start. Nothing is
		// written to the host workspace; with-devm-env sources the new
		// /etc/environment on every subsequent exec, and (for template changes) the
		// dispatcher below reads the freshly-piped installers. Running
		// shells keep their old env until they re-exec — hence BucketLive.
		in, err := devmbundle.BuildInputFor(cfg, templates, repoRoot, daemonRuntimeDir, identCfg.TLD, caPEM, sshAuthPub, sshHostPriv, sshHostPub)
		if err != nil {
			return fmt.Errorf("apply_live: build bundle input: %w", err)
		}
		tar, err := devmbundle.Build(in)
		if err != nil {
			return fmt.Errorf("apply_live: build bundle: %w", err)
		}
		if err := pipeBundle(ctx, tr, vmName, tar); err != nil {
			return err
		}
	}

	if len(templateChanges) > 0 {
		// Single dispatcher invocation re-runs all installers already piped
		// in above. Wrapper sources /etc/environment (sets $WORKSPACE etc.)
		// and cd's into the workspace before exec'ing the dispatcher, which
		// itself reads the fixed /opt/devm/templates path.
		if err := runTemplateDispatcher(ctx, tr, vmName); err != nil {
			return err
		}
		// A "you might need to restart your service" hint.
		for _, c := range templateChanges {
			// Structural invariants (same as the rest of the Change contract):
			//   add    -> Old == "" && New != ""
			//   change -> Old != "" && New != ""
			//   remove -> Old != "" && New == ""
			if c.New == "" {
				// removed: the on-disk artifact in the sandbox persists.
				daemonlog.Warnf(ctx,
					"template %s removed from config; sandbox file persists until recreate.",
					c.Detail)
				continue
			}
			action := "updated"
			if c.Old == "" {
				action = "installed"
			}
			daemonlog.Warnf(ctx,
				"template %s (service %s) %s; restart consuming services in the shell if needed.",
				c.Detail, c.Service, action)
		}
	}

	if len(originChanges) > 0 {
		exec := tartScriptExec(ctx, tart.NewGuestExec(tr), vmName, GuestExecTimeout, tart.ExecOutputLimit)
		if err := applyOriginChanges(ctx, exec, repos, repoRoot, originChanges); err != nil {
			return err
		}
	}

	if networkChangesPresent {
		if err := applyNetworkChange(ctx, allowlistClient, vmName, cfg); err != nil {
			return fmt.Errorf("apply network change: %w", err)
		}
	}

	return nil
}

// guestInstallTimeout bounds the bundle pipe and the template
// dispatcher; a var so a test can shorten it.
var guestInstallTimeout = devmbundle.GuestInstallTimeout

// pipeBundle pipes tar into vmName and runs its install.sh, killing the
// tart exec at guestInstallTimeout or when ctx ends.
func pipeBundle(ctx context.Context, tr *tart.Tart, vmName string, tar []byte) error {
	pipeCtx, cancel := context.WithTimeout(ctx, guestInstallTimeout)
	defer cancel()
	r := tr.ExecStdin(pipeCtx, vmName,
		bytes.NewReader(tar),
		[]string{"bash", "-e", "-o", "pipefail", "-c", devmbundle.GuestInstallScript},
	)
	if r.Err != nil {
		return fmt.Errorf("apply_live: pipe bundle: %w", r.Err)
	}
	if r.ExitCode != 0 {
		// ExecStdin reports a killed exec as exit -1 with no reason, so
		// the context says whether the deadline or the caller ended it.
		if err := pipeCtx.Err(); err != nil {
			return fmt.Errorf("apply_live: pipe bundle: %w", err)
		}
		return fmt.Errorf("apply_live: pipe bundle: exit %d (stderr: %s)", r.ExitCode, r.Stderr)
	}
	return nil
}

// runTemplateDispatcher runs the bundle's template installers in
// vmName, killing the tart exec at guestInstallTimeout or when ctx ends.
func runTemplateDispatcher(ctx context.Context, tr *tart.Tart, vmName string) error {
	execCtx, cancel := context.WithTimeout(ctx, guestInstallTimeout)
	defer cancel()
	r := tr.ExecWithRetry(execCtx, vmName, []string{guestpath.Wrapper, "bash", guestpath.Dispatcher})
	if r.Err != nil {
		return fmt.Errorf("apply_live: install-templates: %w", r.Err)
	}
	if r.ExitCode != 0 {
		if err := execCtx.Err(); err != nil {
			return fmt.Errorf("apply_live: install-templates: %w", err)
		}
		return fmt.Errorf("apply_live: install-templates: exit %d (stderr: %s)", r.ExitCode, r.Stderr)
	}
	return nil
}

// AllowlistSetter is ApplyLive's daemon-authority seam for
// KindNetworkAdd/KindNetworkRemove. Declared locally because
// internal/reconcile can't import internal/host without
// a cycle (host already imports reconcile for Change/ApplyLive).
// Production implementer: host.inProcessAllowlistSetter, which sets
// the policy authority directly (no HTTP); the caller records the
// change in the baseline.
// Also a testing seam: tests substitute a fake to observe batched dispatch.
type AllowlistSetter interface {
	// SetAllowlist sets name's policy allowlist to the one cfg applies,
	// derived where an iron-proxy spawn derives it.
	SetAllowlist(ctx context.Context, name string, cfg schema.Config) error
}

// GuestRepos does to a repo checkout in the guest what a start does,
// with start's code, which lives in internal/host; declared here
// for the same reason as AllowlistSetter. Production implementer:
// host.guestRepos.
type GuestRepos interface {
	// SetOrigin sets origin of the repo at guestPath to url, for a
	// re-approved git origin (KindOriginChange).
	SetOrigin(ctx context.Context, exec guestexec.RunScript, label, guestPath, url string) error
}

// applyNetworkChange batches every KindNetworkAdd/KindNetworkRemove
// entry in one ApplyLive call into a single full-allowlist replacement
// from cfg.
// The Set API takes the whole list atomically — incremental add/remove
// isn't a thing at the PolicyAuthority layer.
func applyNetworkChange(ctx context.Context, client AllowlistSetter, projectID string, cfg schema.Config) error {
	return client.SetAllowlist(ctx, projectID, cfg)
}

// PipesBundle reports whether ApplyLive rebuilds the bundle from cfg and
// pipes it into the guest for changes: an env, path, commands, cron,
// template or script change, or bundle drift (KindBundleRefresh,
// the daemon's own blobs). The guest then has cfg's devm.sh and
// devm.me.sh (cfg.Files).
func PipesBundle(changes []Change) bool {
	for _, c := range changes {
		if c.Bucket() != BucketLive {
			continue
		}
		switch c.Kind {
		case KindEnvAdd, KindEnvRemove, KindEnvChange, KindPathChange, KindCommandsChange,
			KindCronAdd, KindCronRemove, KindCronChange, KindBundleRefresh,
			KindTemplateChange,
			KindScriptAdd, KindScriptRemove, KindScriptChange:
			return true
		}
	}
	return false
}

// tartScriptExec is the guestexec.RunScript for a live origin change: it
// runs each script in vmName through guest with bash -e -o pipefail,
// kills it at timeout or when ctx ends, and fails it with a
// *tart.OutputLimitError past stdoutLimit bytes of stdout or
// tart.ExecOutputLimit of stderr.
func tartScriptExec(ctx context.Context, guest guestexec.GuestExec, vmName string, timeout time.Duration, stdoutLimit int64) guestexec.RunScript {
	return func(script string) (string, string, int, error) {
		execCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		so, se := tart.NewLimitedBuffer("stdout", stdoutLimit), tart.NewLimitedBuffer("stderr", tart.ExecOutputLimit)
		code, err := guest.Run(execCtx, vmName, guestexec.Command{
			Argv:  []string{"bash", "-e", "-o", "pipefail"},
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

// GuestExecTimeout is the host's bound on each script a start's repo
// stage or a live origin change runs in the guest, past which the tart
// exec is killed: the guest is not trusted to return, and the project's
// lock is held while the host waits. The longest such script is a clone through
// iron-proxy; thirty minutes fits a clone of a very large repo.
const GuestExecTimeout = 30 * time.Minute

// applyOriginChanges sets the origin of each changed url-less repo's
// checkout in the guest to the newly approved origin. The checkout is
// the one the baseline applied (c.RepoBefore), at its label under the
// guest home; macCwd resolves the label of a repo with neither label
// nor url, as the host's RepoEntities does.
func applyOriginChanges(ctx context.Context, exec guestexec.RunScript, repos GuestRepos, macCwd string, changes []Change) error {
	for _, c := range changes {
		if c.RepoBefore == nil {
			return fmt.Errorf("apply_live: origin change for repo %q: missing its entry", c.Key)
		}
		label := c.RepoBefore.ResolveLabel(macCwd)
		if err := repos.SetOrigin(ctx, exec, label, filepath.Join(schema.GuestHomeDir, label), c.New); err != nil {
			return fmt.Errorf("apply_live: origin change for repo %q: %w", c.Key, err)
		}
	}
	return nil
}

// derefOrEmpty returns *s, or "" when s is nil.
func derefOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

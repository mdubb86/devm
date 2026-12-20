package reconcile

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mdubb86/devm/internal/caenv"
	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/devmbundle"
	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/guesthost"
	"github.com/mdubb86/devm/internal/guestpath"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/shellquote"
	"github.com/mdubb86/devm/internal/syncguard"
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
// (there's no separate path-only artifact to pipe). A KindRepoChange
// mutation ALSO rides this rebuild — a label rename or primary toggle
// changes the guestPath commands.json records and/or the $WORKSPACE
// /etc/environment folds in, so without it a rename leaves the guest's
// `run <name>` dispatcher and $WORKSPACE pointed at the old path.
// A BucketRestartVM change (e.g. KindMemoryChange) is NOT live-applied —
// the caller routes it through the recreate path (VM stop + cold start)
// instead. For each changed template, this function logs a "consuming
// services may need restart" record.
//
// KindRepoChange/KindVolumeChange entries ALSO route through
// applyMutagenSessionChange, which needs a live mutagen daemon
// (mutagenCLI) and the daemon's identity (identCfg, for runtime-dir-scoped
// mirror paths and TLD).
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
func ApplyLive(ctx context.Context, tr *tart.Tart, vmName string, changes []Change, cfg schema.Config, templates map[string]string, repoRoot, daemonRuntimeDir string, caPEM, sshAuthPub, sshHostPriv, sshHostPub []byte, mutagenCLI *mutagen.CLI, identCfg identity.Config, allowlistClient AllowlistSetter, repos GuestRepos) error {
	var templateChanges []Change
	var mutagenChanges []Change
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
		case KindRepoChange:
			// A repo mutation (label rename, primary toggle, ...) changes
			// the guestPath commands.json records and/or $WORKSPACE in
			// /etc/environment, so it needs the same bundle rebuild as an
			// env/path/commands change, ON TOP OF its mutagen session
			// update below.
			mutagenChanges = append(mutagenChanges, c)
		case KindVolumeChange:
			mutagenChanges = append(mutagenChanges, c)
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

	if len(mutagenChanges) > 0 {
		exec := tartScriptExec(ctx, tart.NewGuestExec(tr), vmName, GuestExecTimeout, GuestScriptOutputLimit)
		for _, c := range mutagenChanges {
			if err := applyMutagenSessionChange(ctx, exec, mutagenCLI, identCfg, vmName, repos, c); err != nil {
				return err
			}
		}
	}

	if len(originChanges) > 0 {
		exec := tartScriptExec(ctx, tart.NewGuestExec(tr), vmName, GuestExecTimeout, GuestScriptOutputLimit)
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
// KindNetworkAdd/KindNetworkRemove. Declared locally — mirroring RunScript above —
// because internal/reconcile can't import internal/host without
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
	// CheckOnceSynced waits for label's sync session to fill the guest
	// from the Mac mirror at macMirror, then checks with the guest's
	// git that the repo at guestPath is a healthy checkout. The Mac
	// never reads a repo in a mirror the guest writes.
	CheckOnceSynced(ctx context.Context, exec RunScript, projectID, label, guestPath, macMirror string) error
	// SetOrigin sets origin of the repo at guestPath to url: for a repo
	// added live, whose checkout already there (a kept Mac mirror, or
	// one the guest kept) may carry an older URL, and for a re-approved
	// git origin (KindOriginChange).
	SetOrigin(ctx context.Context, exec RunScript, label, guestPath, url string) error
}

// applyNetworkChange batches every KindNetworkAdd/KindNetworkRemove
// entry in one ApplyLive call into a single full-allowlist replacement
// from cfg.
// The Set API takes the whole list atomically — incremental add/remove
// isn't a thing at the PolicyAuthority layer.
func applyNetworkChange(ctx context.Context, client AllowlistSetter, projectID string, cfg schema.Config) error {
	return client.SetAllowlist(ctx, projectID, cfg)
}

// RunScript runs a script inside the guest; see syncguard.RunScript.
type RunScript = syncguard.RunScript

// PipesBundle reports whether ApplyLive rebuilds the bundle from cfg and
// pipes it into the guest for changes: an env, path, commands, cron,
// template, script or repo change, or bundle drift (KindBundleRefresh,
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
			KindTemplateChange, KindRepoChange,
			KindScriptAdd, KindScriptRemove, KindScriptChange:
			return true
		}
	}
	return false
}

// tartScriptExec is the RunScript for a live repo or volume change: it
// runs each script in vmName through guest with bash -e -o pipefail,
// kills it at timeout or when ctx ends, and fails it with a
// *tart.OutputLimitError past stdoutLimit bytes of stdout or
// tart.ExecOutputLimit of stderr.
func tartScriptExec(ctx context.Context, guest guestexec.GuestExec, vmName string, timeout time.Duration, stdoutLimit int64) RunScript {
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

// GuestExecTimeout is the host's bound on each script a repo or volume
// change runs in the guest, past which the tart exec is killed: the
// guest is not trusted to return, and the project's lock is held while
// the host waits. The longest such script is a clone through
// iron-proxy; thirty minutes fits a clone of a very large repo.
const GuestExecTimeout = 30 * time.Minute

// GuestScriptOutputLimit bounds what the host keeps of a repo or volume
// script's stdout, past which the script fails; its stderr is bounded
// by tart.ExecOutputLimit. The
// largest is the in-sync guard's listing of a guest directory, one
// record per entry, ignored ones included (internal/syncguard); 256 MiB
// is a couple of million entries, more than a large repo with its
// installed dependencies.
const GuestScriptOutputLimit = 256 << 20

// mirrorDirFn is the test-injection seam for the Mac-side mirror
// directory ensure step every session setup needs. Production mirrors
// host.ensureMirrorDir's mkdir-mode-0700 semantics exactly;
// duplicated here (rather than imported) for the same import-cycle
// reason as RunScript above.
var mirrorDirFn = defaultMirrorDir

// resolveMirrorPath resolves label's current Mac mirror path through
// the same mirrorDirFn seam setupSingleSession uses (ensuring the dir
// exists as a side effect), so a test's fake mirror-dir factory
// governs every mirror-path computation in this file, not just the
// session-setup one.
func resolveMirrorPath(cfg identity.Config, projectID, label string) (string, error) {
	path, _, err := mirrorDirFn(cfg, projectID, label)
	return path, err
}

func defaultMirrorDir(cfg identity.Config, projectID, label string) (path string, wasEmpty bool, err error) {
	path = filepath.Join(cfg.RuntimeDir(), projectID, label)
	if err := os.MkdirAll(path, 0700); err != nil {
		return "", false, fmt.Errorf("mkdir mirror dir %s: %w", path, err)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return "", false, fmt.Errorf("read mirror dir %s: %w", path, err)
	}
	return path, len(entries) == 0, nil
}

// mutagenSessionsDir is where per-project generated sync config yaml
// files live — mirrors host.mutagenSessionsDir.
func mutagenSessionsDir(cfg identity.Config) string {
	return filepath.Join(cfg.RuntimeDir(), "mutagen", "sessions")
}

// guestGitCACertPath returns the guest-side CA bundle path git trusts
// for a proxied clone — mirrors host.guestGitCACertPath.
// caenv.Vars is the single source of truth for this value; this just
// indexes into it.
func guestGitCACertPath() string {
	for _, v := range caenv.Vars {
		if v.Key == "GIT_SSL_CAINFO" {
			return v.Value
		}
	}
	return ""
}

// secondaryRepoLabel is schema.RepoConfig.ResolveLabel for the repos a
// live apply touches. Those are secondaries, which schema validation
// requires to carry a URL, so no Mac cwd is needed; a repo with neither
// a label nor a URL is the primary, which a live apply never changes,
// and is refused rather than given a label derived from nothing.
func secondaryRepoLabel(r schema.RepoConfig) (string, error) {
	if r.Label == nil && r.URL == nil {
		return "", errors.New("apply_live: repo has neither label nor url — the primary repo is not changed live")
	}
	return r.ResolveLabel(""), nil
}

// repoVolumeEnabled reports whether r's `volume:` flag is on, applying
// the same secondary-repo default (nil == false, opt-in) BuildEntities
// uses for non-primary entries.
func repoVolumeEnabled(r schema.RepoConfig) bool {
	return r.Volume != nil && *r.Volume
}

// applyOriginChanges sets the origin of each changed url-less repo's
// checkout in the guest to the newly approved origin. The checkout is
// the one the baseline applied (c.RepoBefore), at its label under the
// guest home; macCwd resolves the label of a repo with neither label
// nor url, as BuildEntities does.
func applyOriginChanges(ctx context.Context, exec RunScript, repos GuestRepos, macCwd string, changes []Change) error {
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

// ---------- guest-side scripts ----------

// ensureGuestDir guarantees guestPath exists and is owned by devm —
// mirrors host.ensureGuestDirScript.
func ensureGuestDir(exec RunScript, guestPath string) error {
	script := fmt.Sprintf(
		"sudo install -d -o devm -g devm %s\nsudo -u devm mkdir -p %s\n",
		shellquote.Quote(filepath.Dir(guestPath)),
		shellquote.Quote(guestPath),
	)
	_, stderr, exitCode, err := exec(script)
	if err != nil {
		return fmt.Errorf("ensure guest dir %s: %w", guestPath, err)
	}
	if exitCode != 0 {
		return fmt.Errorf("ensure guest dir %s: exit %d: %s", guestPath, exitCode, strings.TrimSpace(stderr))
	}
	return nil
}

// moveGuestDir runs `sudo -u devm mv oldPath newPath` in the guest,
// creating newPath's parent first (root, so the mv can land outside
// devm's existing tree).
func moveGuestDir(exec RunScript, oldPath, newPath string) error {
	script := fmt.Sprintf(
		"sudo install -d -o devm -g devm %s\nsudo -u devm mv %s %s\n",
		shellquote.Quote(filepath.Dir(newPath)),
		shellquote.Quote(oldPath),
		shellquote.Quote(newPath),
	)
	_, stderr, exitCode, err := exec(script)
	if err != nil {
		return fmt.Errorf("mv guest dir %s -> %s: %w", oldPath, newPath, err)
	}
	if exitCode != 0 {
		return fmt.Errorf("mv guest dir %s -> %s: exit %d: %s", oldPath, newPath, exitCode, strings.TrimSpace(stderr))
	}
	return nil
}

// tokenPlaceholderFor returns the __DEVM_SECRET_<name>__ placeholder
// iron-proxy's secrets transform substitutes on the wire — mirrors
// host.tokenPlaceholderFor.
func tokenPlaceholderFor(secretName string) string {
	return "__DEVM_SECRET_" + secretName + "__"
}

// cloneRepoInGuest runs `git clone` inside the guest as the devm user.
// Mirrors host.CloneRepoInGuest exactly — same shape, same
// constraints — but lives here because internal/reconcile can't import
// internal/host without a cycle. Keep the two in lockstep.
//
// Guest egress is transparently routed through iron-proxy by softnet
// (:80 → ft.HTTP, :443 → ft.HTTPS under PolicyForwarding) so git just
// clones normally; NO HTTP_PROXY. When a secret is configured,
// iron-proxy sees the http.extraheader with the placeholder token and
// substitutes the resolved secret on the wire. GIT_SSL_CAINFO points
// at iron-proxy's MITM root cert so git trusts the intercepted TLS.
//
// When secretName is empty (public repo), the extraheader is omitted
// entirely — sending a well-formed Basic auth header with a bogus
// token makes hosts like github.com reject the clone even for public
// reads.
func cloneRepoInGuest(exec RunScript, url, secretName, guestTargetPath, guestCACertPath string) error {
	var configOpts string
	if secretName != "" {
		authRaw := "x-access-token:" + tokenPlaceholderFor(secretName)
		authB64 := base64.StdEncoding.EncodeToString([]byte(authRaw))
		extraHeader := "Authorization: Basic " + authB64
		configOpts = "-c " + shellquote.Quote("http.extraheader="+extraHeader) + " "
	}
	script := fmt.Sprintf(`sudo -u devm bash -c %s`, shellquote.Quote(fmt.Sprintf(`set -e
export GIT_SSL_CAINFO=%s
git clone --quiet %s%s %s
`,
		guestCACertPath,
		configOpts,
		shellquote.Quote(url),
		shellquote.Quote(guestTargetPath),
	)))

	stdout, stderr, exitCode, err := exec(script)
	if err != nil {
		return fmt.Errorf("git clone %s: %w", url, err)
	}
	if exitCode != 0 {
		return fmt.Errorf("git clone %s: exit %d: %s", url, exitCode, strings.TrimSpace(stderr+stdout))
	}
	return nil
}

// ---------- session setup / teardown ----------

// repoCloneSpec carries the git provenance a cold-start clone needs.
// nil on a sessionSpec means the entity is a pure volume.
type repoCloneSpec struct {
	URL             string
	Secret          string
	GuestCACertPath string
}

// sessionSpec is one mirrored path getting its own mutagen sync
// session — the apply-live analogue of host.SessionEntity.
type sessionSpec struct {
	Label     string
	GuestPath string
	Ignore    []string
	Repo      *repoCloneSpec
}

// retireUnlabeledSession ends label's session
// (mutagen.CLI.RetireUnlabeled) if an earlier devm made it, without
// labels: a session with label's session name that syncs with
// projectID's guest and carries no project label; configured says
// whether label's content stays synced after this change
// (mutagen.CLI.RetireUnlabeled). The next start
// retires the project's other unlabeled sessions; a live change retires
// only the one it is about to replace or end, so the rest keep syncing.
// A session that cannot be resumed or flushed is left in place
// (*mutagen.UnlabeledSessionError).
func retireUnlabeledSession(ctx context.Context, cli *mutagen.CLI, projectID, label string, configured bool) error {
	all, err := cli.SyncList(ctx, "")
	if err != nil {
		return fmt.Errorf("list sessions for %s: %w", label, err)
	}
	name := mutagen.SessionName(projectID, label)
	for _, s := range mutagen.UnlabeledSessions(all, projectID) {
		if s.Name != name {
			continue
		}
		daemonlog.Infof(ctx, "mutagen setup %s: session %s (%s) carries no labels: ending it (configured=%v), to create it again with labels", projectID, s.Name, s.ID, configured)
		if err := cli.RetireUnlabeled(ctx, s, configured); err != nil {
			return err
		}
	}
	return nil
}

// terminateSessionIfExists flushes and terminates projectID's session
// for label, if one exists, labelled or made by an earlier devm without
// labels. configured is false when the change drops label's content
// from the sync (a removal), true when it syncs it again elsewhere (a
// new ignore list, path or label). A no-op when no such session exists
// (e.g. removing a repo that was never volume:true).
func terminateSessionIfExists(ctx context.Context, cli *mutagen.CLI, projectID, label string, configured bool) error {
	if err := retireUnlabeledSession(ctx, cli, projectID, label, configured); err != nil {
		return err
	}
	existing, err := cli.FindSession(ctx, projectID, label)
	if err != nil {
		return fmt.Errorf("list sessions for %s: %w", label, err)
	}
	if existing == nil {
		return nil
	}
	if err := cli.Flush(ctx, *existing); err != nil {
		return fmt.Errorf("flush session %s: %w", label, err)
	}
	if err := cli.SyncTerminate(ctx, existing.ID); err != nil {
		return fmt.Errorf("terminate session %s: %w", label, err)
	}
	return nil
}

// removeMirrorIfEmpty removes label's Mac mirror dir when a
// removed repo/volume's mirror holds nothing — pure housekeeping, not
// required for correctness (a stale empty dir is harmless). A
// non-empty mirror is left alone: it may hold content the mutagen
// session never finished syncing back to the guest before the entry
// was removed, and this isn't the place to silently discard it — the
// daemon's project-purge path is what unconditionally clears mirrors.
func removeMirrorIfEmpty(cfg identity.Config, projectID, label string) error {
	mirror, err := resolveMirrorPath(cfg, projectID, label)
	if err != nil {
		return fmt.Errorf("resolve mac mirror for %s: %w", label, err)
	}
	entries, err := os.ReadDir(mirror)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read mac mirror %s: %w", mirror, err)
	}
	if len(entries) != 0 {
		return nil
	}
	if err := os.Remove(mirror); err != nil {
		return fmt.Errorf("rm mac mirror %s: %w", mirror, err)
	}
	return nil
}

// cloneOneRepoIfEmpty is apply_live's analogue of
// host.cloneOneRepoIfEmpty: a repo entity is git-cloned iff both
// the Mac mirror and the guest side are currently empty. A repo that
// came from the mirror is checked in the guest once synced
// (GuestRepos.CheckOnceSynced). It reports whether either side already
// held a checkout, which is then kept. A pure volume (spec.Repo == nil)
// is a no-op. Called after setupSingleSession for every entity under
// the live-reconcile path.
func cloneOneRepoIfEmpty(ctx context.Context, exec RunScript, repos GuestRepos, cfg identity.Config, projectID string, spec sessionSpec) (present bool, err error) {
	if spec.Repo == nil {
		return false, nil
	}
	macMirror, _, err := mirrorDirFn(cfg, projectID, spec.Label)
	if err != nil {
		return false, fmt.Errorf("mutagen setup %s: ensure mac mirror: %w", spec.Label, err)
	}
	macEmpty, err := syncguard.MacEmpty(macMirror)
	if err != nil {
		return false, fmt.Errorf("mutagen setup %s: %w", spec.Label, err)
	}
	guestEmpty, err := syncguard.GuestEmpty(exec, spec.GuestPath)
	if err != nil {
		return false, fmt.Errorf("mutagen setup %s: %w", spec.Label, err)
	}
	if !macEmpty {
		return true, repos.CheckOnceSynced(ctx, exec, projectID, spec.Label, spec.GuestPath, macMirror)
	}
	if !guestEmpty {
		return true, nil
	}
	return false, cloneRepoInGuest(exec, spec.Repo.URL, spec.Repo.Secret, spec.GuestPath, spec.Repo.GuestCACertPath)
}

// setUpSession sets up spec's session and, for a repo, clones into it
// when both sides are empty. A repo here is one the baseline already
// applied, so a checkout already there keeps its origin.
func setUpSession(ctx context.Context, exec RunScript, repos GuestRepos, cli *mutagen.CLI, cfg identity.Config, projectID string, spec sessionSpec) error {
	if err := setupSingleSession(ctx, exec, cli, cfg, projectID, spec); err != nil {
		return err
	}
	_, err := cloneOneRepoIfEmpty(ctx, exec, repos, cfg, projectID, spec)
	return err
}

// setupSingleSession brings spec's mutagen sync session up to date —
// the apply-live analogue of host.SetupVolumesPhase for exactly
// one entity: ensures both sides' mirror dirs exist, retires the
// entity's session if an earlier devm made it without labels
// (retireUnlabeledSession), then resumes the session if it exists and
// is paused, or else runs the in-sync guard and creates a fresh
// session. Clone-if-empty for a repo entity is handled separately by
// cloneOneRepoIfEmpty, called by every caller right after this returns
// nil.
func setupSingleSession(ctx context.Context, exec RunScript, cli *mutagen.CLI, cfg identity.Config, projectID string, spec sessionSpec) error {
	macMirror, _, err := mirrorDirFn(cfg, projectID, spec.Label)
	if err != nil {
		return fmt.Errorf("mutagen setup %s: ensure mac mirror: %w", spec.Label, err)
	}

	if err := ensureGuestDir(exec, spec.GuestPath); err != nil {
		return fmt.Errorf("mutagen setup %s: %w", spec.Label, err)
	}

	if err := retireUnlabeledSession(ctx, cli, projectID, spec.Label, true); err != nil {
		return fmt.Errorf("mutagen setup %s: %w", spec.Label, err)
	}
	existing, err := cli.FindSession(ctx, projectID, spec.Label)
	if err != nil {
		return fmt.Errorf("mutagen setup %s: list sessions: %w", spec.Label, err)
	}
	if existing != nil {
		if existing.Paused {
			if err := cli.SyncResume(ctx, existing.ID); err != nil {
				return fmt.Errorf("mutagen setup %s: resume session: %w", spec.Label, err)
			}
		}
		return nil
	}

	// No session exists, so nothing writes the mirror while the guard
	// reads it.
	sessionCfg := mutagen.ComposeConfig(spec.Ignore)
	guard, err := syncguard.Check(macMirror, spec.GuestPath, sessionCfg.Ignores, exec)
	if err != nil {
		return fmt.Errorf("mutagen setup %s: %w", spec.Label, err)
	}
	daemonlog.Infof(ctx, "mutagen: guard %s: mac=%d guest=%d hashed=%d conflicts=%d",
		spec.Label, guard.MacEntries, guard.GuestEntries, guard.Hashed, len(guard.Conflicts))
	if !guard.OK() {
		daemonlog.Errorf(ctx, "mutagen: guard rejected %s: %s", spec.Label, guard.Reason())
		return fmt.Errorf("in-sync guard failed for %s: %s", spec.Label, guard.Reason())
	}

	configPath := mutagen.ConfigFilePath(mutagenSessionsDir(cfg), projectID, spec.Label)
	if err := mutagen.WriteConfigFile(configPath, sessionCfg); err != nil {
		return fmt.Errorf("mutagen setup %s: write session config: %w", spec.Label, err)
	}

	beta := "devm@" + guesthost.For(projectID) + ":" + spec.GuestPath
	if _, err := cli.SyncCreate(ctx, projectID, spec.Label, macMirror, beta, configPath, nil); err != nil {
		return fmt.Errorf("mutagen setup %s: create session: %w", spec.Label, err)
	}
	return nil
}

// recreateSessionWithIgnore terminates label's existing session (if
// any) and re-creates it with a freshly composed ignore list — used
// by both the volume and repo Field="ignore"/"Ignore" mutation
// branches. repo is nil for a volume.
func recreateSessionWithIgnore(ctx context.Context, exec RunScript, repos GuestRepos, cli *mutagen.CLI, cfg identity.Config, projectID, label, guestPath string, ignore []string, repo *repoCloneSpec) error {
	if err := terminateSessionIfExists(ctx, cli, projectID, label, true); err != nil {
		return err
	}
	spec := sessionSpec{
		Label: label, GuestPath: guestPath, Ignore: ignore, Repo: repo,
	}
	return setUpSession(ctx, exec, repos, cli, cfg, projectID, spec)
}

// ensureRepoClonedInGuest is the flow for a Volume:false repo added
// live: no mirror, no mutagen session — just guarantee the guest has a
// clone. A checkout the guest already has gets its origin set, as on a
// start for a repo not in the baseline.
func ensureRepoClonedInGuest(ctx context.Context, exec RunScript, repos GuestRepos, repo schema.RepoConfig, label, guestPath, guestCACertPath string) error {
	if err := ensureGuestDir(exec, guestPath); err != nil {
		return fmt.Errorf("cold-start clone %s: %w", guestPath, err)
	}
	guestEmpty, err := syncguard.GuestEmpty(exec, guestPath)
	if err != nil {
		return fmt.Errorf("cold-start clone %s: %w", guestPath, err)
	}
	if !guestEmpty {
		return repos.SetOrigin(ctx, exec, label, guestPath, derefOrEmpty(repo.URL))
	}
	if err := cloneRepoInGuest(exec, derefOrEmpty(repo.URL), repo.Secret, guestPath, guestCACertPath); err != nil {
		return fmt.Errorf("cold-start clone %s: %w", guestPath, err)
	}
	return nil
}

// ---------- volume change dispatch ----------

func applyVolumeChange(ctx context.Context, exec RunScript, repos GuestRepos, cli *mutagen.CLI, cfg identity.Config, projectID string, change Change) error {
	switch change.Op {
	case OpAdd:
		vol, ok := change.NewValue.(schema.Volume)
		if !ok {
			return fmt.Errorf("apply_live: volume add %q: missing new value", change.Key)
		}
		spec := sessionSpec{
			Label: vol.ResolveLabel(), GuestPath: vol.Path, Ignore: vol.Ignore,
		}
		return setUpSession(ctx, exec, repos, cli, cfg, projectID, spec)

	case OpRemove:
		vol, ok := change.OldValue.(schema.Volume)
		if !ok {
			return fmt.Errorf("apply_live: volume remove %q: missing old value", change.Key)
		}
		label := vol.ResolveLabel()
		if err := terminateSessionIfExists(ctx, cli, projectID, label, false); err != nil {
			return err
		}
		return removeMirrorIfEmpty(cfg, projectID, label)

	case OpMutate:
		before, after := change.VolumeBefore, change.VolumeAfter
		if before == nil || after == nil {
			return fmt.Errorf("apply_live: volume mutate %q.%s: missing before/after snapshot", change.Key, change.Field)
		}
		switch change.Field {
		case "path":
			return moveVolumeGuestPath(ctx, exec, repos, cli, cfg, projectID, *before, *after)
		case "label":
			return renameVolumeLabel(ctx, exec, repos, cli, cfg, projectID, *before, *after)
		case "ignore":
			label := (*after).ResolveLabel()
			return recreateSessionWithIgnore(ctx, exec, repos, cli, cfg, projectID, label, after.Path, after.Ignore, nil)
		}
	}
	return nil
}

// moveVolumeGuestPath handles Field="path": terminate the old session,
// mv the guest dir to its new location, then re-run the setup flow at
// the (usually unchanged) resolved label. The Mac mirror dir is keyed
// by label, not path, so it never needs to move here.
func moveVolumeGuestPath(ctx context.Context, exec RunScript, repos GuestRepos, cli *mutagen.CLI, cfg identity.Config, projectID string, before, after schema.Volume) error {
	oldLabel := before.ResolveLabel()
	if err := terminateSessionIfExists(ctx, cli, projectID, oldLabel, true); err != nil {
		return err
	}
	if err := moveGuestDir(exec, before.Path, after.Path); err != nil {
		return fmt.Errorf("apply_live: volume path change %q: %w", oldLabel, err)
	}
	newLabel := after.ResolveLabel()
	spec := sessionSpec{
		Label: newLabel, GuestPath: after.Path, Ignore: after.Ignore,
	}
	return setUpSession(ctx, exec, repos, cli, cfg, projectID, spec)
}

// renameVolumeLabel handles Field="label": terminate the old session,
// mv the Mac mirror dir to the new label's slot (the guest dir is
// untouched — a volume's guest Path is independent of its label), then
// re-run the setup flow at the new label.
func renameVolumeLabel(ctx context.Context, exec RunScript, repos GuestRepos, cli *mutagen.CLI, cfg identity.Config, projectID string, before, after schema.Volume) error {
	oldLabel := before.ResolveLabel()
	newLabel := after.ResolveLabel()
	if oldLabel == newLabel {
		return nil
	}
	if err := terminateSessionIfExists(ctx, cli, projectID, oldLabel, true); err != nil {
		return err
	}
	oldMirror, err := resolveMirrorPath(cfg, projectID, oldLabel)
	if err != nil {
		return fmt.Errorf("apply_live: resolve mac mirror for %s: %w", oldLabel, err)
	}
	newMirror := filepath.Join(filepath.Dir(oldMirror), newLabel)
	if err := os.Rename(oldMirror, newMirror); err != nil {
		return fmt.Errorf("apply_live: mv mac mirror %s -> %s: %w", oldMirror, newMirror, err)
	}
	spec := sessionSpec{
		Label: newLabel, GuestPath: after.Path, Ignore: after.Ignore,
	}
	return setUpSession(ctx, exec, repos, cli, cfg, projectID, spec)
}

// ---------- repo change dispatch ----------

func applyRepoChange(ctx context.Context, exec RunScript, cli *mutagen.CLI, cfg identity.Config, projectID, guestCACertPath string, repos GuestRepos, change Change) error {
	switch change.Op {
	case OpAdd:
		repo, ok := change.NewValue.(schema.RepoConfig)
		if !ok {
			return fmt.Errorf("apply_live: repo add %q: missing new value", change.Key)
		}
		label, err := secondaryRepoLabel(repo)
		if err != nil {
			return err
		}
		guestPath := filepath.Join(schema.GuestHomeDir, label)
		if !repoVolumeEnabled(repo) {
			return ensureRepoClonedInGuest(ctx, exec, repos, repo, label, guestPath, guestCACertPath)
		}
		spec := sessionSpec{
			Label: label, GuestPath: guestPath, Ignore: repo.Ignore,
			Repo: &repoCloneSpec{
				URL: derefOrEmpty(repo.URL), Secret: repo.Secret,
				GuestCACertPath: guestCACertPath,
			},
		}
		if err := setupSingleSession(ctx, exec, cli, cfg, projectID, spec); err != nil {
			return err
		}
		present, err := cloneOneRepoIfEmpty(ctx, exec, repos, cfg, projectID, spec)
		if err != nil || !present {
			return err
		}
		// The repo is not in the baseline, so a checkout already there
		// (its kept Mac mirror, or the guest's) may carry an older URL.
		return repos.SetOrigin(ctx, exec, label, guestPath, spec.Repo.URL)

	case OpRemove:
		repo, ok := change.OldValue.(schema.RepoConfig)
		if !ok {
			return fmt.Errorf("apply_live: repo remove %q: missing old value", change.Key)
		}
		if !repoVolumeEnabled(repo) {
			return nil
		}
		label, err := secondaryRepoLabel(repo)
		if err != nil {
			return err
		}
		if err := terminateSessionIfExists(ctx, cli, projectID, label, false); err != nil {
			return err
		}
		return removeMirrorIfEmpty(cfg, projectID, label)

	case OpMutate:
		before, after := change.RepoBefore, change.RepoAfter
		if before == nil || after == nil {
			return fmt.Errorf("apply_live: repo mutate %q.%s: missing before/after snapshot", change.Key, change.Field)
		}
		switch change.Field {
		case "Label":
			return renameRepoLabel(ctx, exec, repos, cli, cfg, projectID, guestCACertPath, *before, *after)
		case "Volume":
			return toggleRepoVolume(ctx, exec, repos, cli, cfg, projectID, guestCACertPath, *before, *after)
		case "Ignore":
			if !repoVolumeEnabled(*after) {
				return nil
			}
			label, err := secondaryRepoLabel(*after)
			if err != nil {
				return err
			}
			return recreateSessionWithIgnore(ctx, exec, repos, cli, cfg, projectID, label, filepath.Join(schema.GuestHomeDir, label), after.Ignore,
				&repoCloneSpec{
					URL: derefOrEmpty(after.URL), Secret: after.Secret,
					GuestCACertPath: guestCACertPath,
				})
		case "Primary":
			// Primary election is a validation-time concern (schema
			// picks/rejects a primary before this ever runs) — no guest
			// or mutagen-session action follows from it alone.
			return nil
		}
	}
	return nil
}

// renameRepoLabel handles Field="Label": terminate the old session (if
// volume:true), mv the guest clone dir (a repo's guest path IS
// label-derived, unlike a volume's), mv the Mac mirror dir if one
// exists, then re-run the setup flow at the new label.
func renameRepoLabel(ctx context.Context, exec RunScript, repos GuestRepos, cli *mutagen.CLI, cfg identity.Config, projectID, guestCACertPath string, before, after schema.RepoConfig) error {
	oldLabel, err := secondaryRepoLabel(before)
	if err != nil {
		return err
	}
	newLabel, err := secondaryRepoLabel(after)
	if err != nil {
		return err
	}
	if oldLabel == newLabel {
		return nil
	}

	volumeAfter := repoVolumeEnabled(after)
	if repoVolumeEnabled(before) {
		if err := terminateSessionIfExists(ctx, cli, projectID, oldLabel, true); err != nil {
			return err
		}
	}

	oldGuestPath := filepath.Join(schema.GuestHomeDir, oldLabel)
	newGuestPath := filepath.Join(schema.GuestHomeDir, newLabel)
	if err := moveGuestDir(exec, oldGuestPath, newGuestPath); err != nil {
		return fmt.Errorf("apply_live: repo label rename %q -> %q: %w", oldLabel, newLabel, err)
	}

	if !volumeAfter {
		return nil
	}

	oldMirror, err := resolveMirrorPath(cfg, projectID, oldLabel)
	if err != nil {
		return fmt.Errorf("apply_live: resolve mac mirror for %s: %w", oldLabel, err)
	}
	newMirror := filepath.Join(filepath.Dir(oldMirror), newLabel)
	if err := os.Rename(oldMirror, newMirror); err != nil {
		return fmt.Errorf("apply_live: mv mac mirror %s -> %s: %w", oldMirror, newMirror, err)
	}

	spec := sessionSpec{
		Label: newLabel, GuestPath: newGuestPath, Ignore: after.Ignore,
		Repo: &repoCloneSpec{
			URL: derefOrEmpty(after.URL), Secret: after.Secret,
			GuestCACertPath: guestCACertPath,
		},
	}
	return setUpSession(ctx, exec, repos, cli, cfg, projectID, spec)
}

// toggleRepoVolume handles Field="Volume": true->false tears the
// mutagen session and its Mac mirror down (the guest clone is
// untouched — it keeps working as a plain, unmirrored checkout);
// false->true runs the same setup flow as a repo OpAdd, against the
// repo's already-existing guest clone.
func toggleRepoVolume(ctx context.Context, exec RunScript, repos GuestRepos, cli *mutagen.CLI, cfg identity.Config, projectID, guestCACertPath string, before, after schema.RepoConfig) error {
	wasOn := repoVolumeEnabled(before)
	isOn := repoVolumeEnabled(after)
	if wasOn == isOn {
		return nil
	}
	label, err := secondaryRepoLabel(after)
	if err != nil {
		return err
	}

	if wasOn && !isOn {
		if err := terminateSessionIfExists(ctx, cli, projectID, label, false); err != nil {
			return err
		}
		mirror, err := resolveMirrorPath(cfg, projectID, label)
		if err != nil {
			return fmt.Errorf("apply_live: resolve mac mirror for %s: %w", label, err)
		}
		if err := os.RemoveAll(mirror); err != nil {
			return fmt.Errorf("apply_live: rm mac mirror %s: %w", mirror, err)
		}
		return nil
	}

	guestPath := filepath.Join(schema.GuestHomeDir, label)
	spec := sessionSpec{
		Label: label, GuestPath: guestPath, Ignore: after.Ignore,
		Repo: &repoCloneSpec{
			URL: derefOrEmpty(after.URL), Secret: after.Secret,
			GuestCACertPath: guestCACertPath,
		},
	}
	return setUpSession(ctx, exec, repos, cli, cfg, projectID, spec)
}

// applyMutagenSessionChange dispatches one BucketLive
// KindRepoChange/KindVolumeChange onto the mutagen session lifecycle:
// setting up, tearing down, or recreating exactly the one session (or,
// for a Volume:false repo, the plain guest clone) the change affects.
// repos checks a repo that came from a Mac mirror, and sets the origin of a
// checkout already there for a repo added live.
func applyMutagenSessionChange(ctx context.Context, exec RunScript, cli *mutagen.CLI, cfg identity.Config, projectID string, repos GuestRepos, change Change) error {
	guestCACertPath := guestGitCACertPath()

	switch change.Kind {
	case KindVolumeChange:
		return applyVolumeChange(ctx, exec, repos, cli, cfg, projectID, change)
	case KindRepoChange:
		return applyRepoChange(ctx, exec, cli, cfg, projectID, guestCACertPath, repos, change)
	}
	return nil
}

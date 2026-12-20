package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/mdubb86/devm/internal/bundlerefresh"
	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/devmbundle"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
)

// ErrNoStateSnapshot is returned by RefreshGuestBundle when the project
// has no stored StateSnapshot — the VM has never been started, so there
// is no baseline cfg to rebuild the bundle from. The HTTP handler
// dispatches this precondition to 412 Precondition Failed via errors.Is
// rather than string-matching the error message.
var ErrNoStateSnapshot = errors.New("no state snapshot")

// bundleCatchupPerProjectTimeout caps how long the startup drift sweep
// waits on any one project's guest-agent pipe. A wedged guest agent
// past this deadline is skipped so the sweep can move on to the next
// project. It bounds only the pipe into the guest: the bundle is built
// locally first, outside the deadline, so a slow build cannot be
// mistaken for a wedged guest.
//
// var, not const, so the timeout-path test can shorten it — the
// production default is the only value ever set at runtime.
var bundleCatchupPerProjectTimeout = 60 * time.Second

// guestRefreshTimeout bounds the pipe into the guest for a refresh the
// guest asks for (`devm upgrade`). The handler holds the project's lock
// while the guest runs install.sh, so the host, not the guest, decides
// when the wait ends, and a user's command waits behind it for at most
// this long. It is shorter than a reconcile's bound
// (devmbundle.GuestInstallTimeout): a refresh that needs longer fails,
// and `devm reconcile` ships the same bundle. A var so a test can
// shorten it. The guest's `devm upgrade` waits longer
// (bundlerefresh.ClientTimeout).
var guestRefreshTimeout = bundlerefresh.PipeTimeout

// RefreshSummary describes the outcome of a bundle refresh. Returned
// from RefreshGuestBundle so callers (the HTTP handler, and through it
// the devm CLI) can present a consistent summary.
type RefreshSummary struct {
	ProjectID      string `json:"project_id"`
	OldFingerprint string `json:"old_fingerprint"`
	NewFingerprint string `json:"new_fingerprint"`
	GuestDevmBytes int    `json:"guest_devm_bytes"`
}

// RefreshGuestBundle rebuilds the provisioning bundle for projectID
// from the last-applied cfg (StateSnapshot.Cfg — approve-gate safe;
// see the spec's approve-gate section) and pipes it into the
// running VM via the same tart-exec-stdin path apply_live already
// uses for reconcile-driven bundle rebuilds. Writes back an updated
// StateSnapshot with the new BundleFingerprint on success.
//
// Errors from the tart exec surface directly and leave the snapshot
// untouched — a next reconcile / devm upgrade will retry.
//
// Not approve-gated: the caller is asking to refresh what the daemon
// would ship anyway. The gate lives on the config that gets rendered
// into the bundle; RefreshGuestBundle uses the already-approved cfg
// stored in the snapshot, so nothing un-reviewed can reach the guest.
//
// The pipe into the guest ends at guestRefreshTimeout or when ctx ends.
func RefreshGuestBundle(ctx context.Context, cfg identity.Config, cache *StateCache, tr *tart.Tart, projectID string) (RefreshSummary, error) {
	b, err := buildGuestBundleRefresh(cfg, projectID)
	if err != nil {
		return RefreshSummary{}, err
	}
	pctx, cancel := context.WithTimeout(ctx, guestRefreshTimeout)
	defer cancel()
	return b.pipe(pctx, cfg, cache, tr, projectID)
}

// guestBundleRefresh is a bundle built for a refresh and not yet piped
// into the guest.
type guestBundleRefresh struct {
	snap           *StateSnapshot
	tar            []byte
	guestDevmBytes int
}

// buildGuestBundleRefresh reads projectID's last-applied snapshot and
// builds its provisioning bundle locally.
func buildGuestBundleRefresh(cfg identity.Config, projectID string) (*guestBundleRefresh, error) {
	snap, err := ReadStateSnapshot(cfg, projectID)
	if err != nil {
		return nil, fmt.Errorf("refresh-bundle: read state: %w", err)
	}
	if snap == nil {
		return nil, fmt.Errorf("refresh-bundle: %w: for %q — VM must be started first via `devm start`", ErrNoStateSnapshot, projectID)
	}

	// Resolve daemon runtime dir + per-project material the bundle
	// installer needs. Everything downstream that reads on-disk CA /
	// SSH files uses cfg.RuntimeDir() as the root.
	if err := cfg.EnsureRuntimeDir(); err != nil {
		return nil, fmt.Errorf("refresh-bundle: runtime dir: %w", err)
	}
	daemonRuntimeDir := cfg.RuntimeDir()
	// The commands manifest is rendered against the project folder the
	// baseline was applied from, as start and reconcile render it.
	if snap.MacCwd == "" {
		return nil, fmt.Errorf("refresh-bundle: the baseline for %q does not name its project folder; run `devm reconcile` in the project's folder", projectID)
	}
	// A baseline recorded before it held its config files has no
	// devm.sh to ship (devm.yaml is in every recorded set), and
	// install.sh removes a script the bundle does not carry: the
	// guest's copy, which every snapshot hook sources, would go.
	if len(snap.Cfg.Files.DevmYAML) == 0 {
		return nil, fmt.Errorf("refresh-bundle: the baseline for %q predates its config files; run `devm reconcile` in the project's folder to record them", projectID)
	}
	// The refresh does not re-derive per-project SSH material or
	// re-generate the CA — the running guest already trusts them
	// and they haven't changed. Pass nil; devmbundle.Build's writers
	// skip empty entries. The devm.sh / devm.me.sh the in-guest
	// snapshot hook runner sources are the baseline's (snap.Cfg.Files),
	// the bytes that were applied.
	// The template installers are the ones the baseline recorded when
	// it was applied, never a render of the project folder as it is
	// now: a refresh ships what was applied, as for the config.
	if declared := declaredTemplates(snap.Cfg); declared != len(snap.TemplateContents) {
		return nil, fmt.Errorf("refresh-bundle: the baseline for %q records %d of its %d template renderings; run `devm reconcile`, or `devm stop` then `devm start`, in the project's folder to record them", projectID, len(snap.TemplateContents), declared)
	}
	in, err := devmbundle.BuildInputFor(snap.Cfg, snap.TemplateContents, snap.MacCwd, daemonRuntimeDir, cfg.TLD, nil, nil, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("refresh-bundle: build input: %w", err)
	}

	tarBytes, err := devmbundle.Build(in)
	if err != nil {
		return nil, fmt.Errorf("refresh-bundle: build bundle: %w", err)
	}
	return &guestBundleRefresh{snap: snap, tar: tarBytes, guestDevmBytes: len(in.GuestDevm)}, nil
}

// pipe sends the built bundle into the running guest, bounded by ctx,
// and on success records the daemon's current fingerprint in the
// project's snapshot.
func (b *guestBundleRefresh) pipe(ctx context.Context, cfg identity.Config, cache *StateCache, tr *tart.Tart, projectID string) (RefreshSummary, error) {
	r := tr.ExecStdin(ctx, projectID,
		bytes.NewReader(b.tar),
		[]string{"bash", "-e", "-o", "pipefail", "-c", devmbundle.GuestInstallScript},
	)
	if r.Err != nil {
		return RefreshSummary{}, fmt.Errorf("refresh-bundle: pipe bundle: %w", r.Err)
	}
	if r.ExitCode != 0 {
		// tart.ExecStdin swallows exec.CommandContext's kill reason,
		// so a caller-side deadline surfaces here as exit code -1
		// with no distinguishing marker. Consult ctx.Err() so the
		// caller can tell a hung guest agent apart from a real
		// non-zero exit.
		if err := ctx.Err(); err != nil {
			return RefreshSummary{}, fmt.Errorf("refresh-bundle: pipe bundle: %w", err)
		}
		return RefreshSummary{}, fmt.Errorf("refresh-bundle: pipe bundle: exit %d (stderr: %s)", r.ExitCode, r.Stderr)
	}

	// Success — update the snapshot fingerprint, unless the baseline
	// changed while the bundle was piped: a start's CLI writes its new
	// baseline without the daemon's lock, and the guest was given a
	// bundle of the old one, so neither may be overwritten or stamped.
	snap := b.snap
	current, err := ReadStateSnapshot(cfg, projectID)
	if err != nil {
		return RefreshSummary{}, fmt.Errorf("refresh-bundle: re-read state: %w", err)
	}
	if same, err := sameSnapshot(current, snap); err != nil {
		return RefreshSummary{}, fmt.Errorf("refresh-bundle: compare state: %w", err)
	} else if !same {
		return RefreshSummary{}, fmt.Errorf("refresh-bundle: the baseline of %q changed while its bundle was piped; the refresh is not recorded", projectID)
	}
	oldFP := snap.BundleFingerprint
	newFP := CurrentBundleFingerprint(cache)
	snap.BundleFingerprint = newFP
	if err := WriteStateSnapshot(cfg, projectID, *snap); err != nil {
		return RefreshSummary{}, fmt.Errorf("refresh-bundle: write state: %w", err)
	}

	return RefreshSummary{
		ProjectID:      projectID,
		OldFingerprint: oldFP,
		NewFingerprint: newFP,
		GuestDevmBytes: b.guestDevmBytes,
	}, nil
}

// handleRefreshBundleForProject returns the per-project
// POST /refresh-bundle handler serving the guest side (softnet:81,
// shared listener with /propose and /passthrough — see
// serveGuestAPIListener). Body is ignored (no metadata needed —
// the refresh is not a request, it's a maintenance ping).
//
// The refresh holds the project's lock so a concurrent reconcile
// can't race the StateSnapshot read-modify-write. The guest sends this
// request, so it never waits for the lock: while the lock is held it
// answers 409 and the guest retries. Waiting would let any number of
// guest requests queue ahead of a user's stop or reconcile, each
// holding the lock for up to guestRefreshTimeout. It also yields to a
// waiting user (TryLockForGuest), and is refused while the daemon runs
// the project's start (StartStopRegistry), between the start's steps
// too. Most devm commands are one host call holding the lock for its
// duration, so a refresh cannot come between their steps. Reconcile's
// recreate is more than one call, a stop and then a start: a refresh can
// take the lock between them, and the start then waits on that refresh
// too, for at most guestRefreshTimeout.
//
// Response is a human-readable summary of the refresh, echoed to
// devm upgrade's stdout.
func handleRefreshBundleForProject(cfg identity.Config, cache *StateCache, tr *tart.Tart, locks *ProjectLocks, starts *StartStopRegistry, projectName string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "refresh-bundle: POST only", http.StatusMethodNotAllowed)
			return
		}
		unlock, ok := locks.TryLockForGuest(projectName)
		if !ok {
			http.Error(w, "refresh-bundle: the project is busy (a start, stop, reconcile or another refresh is running); try again shortly", http.StatusConflict)
			return
		}
		defer unlock()
		// A start provisions without the lock between its steps and
		// writes a new baseline at the end. It runs in the daemon
		// whether or not its CLI is still there. A refresh that began
		// before the start is caught when it re-reads the baseline
		// before recording its own (guestBundleRefresh.pipe).
		if starts.startActive(projectName) {
			http.Error(w, fmt.Sprintf("refresh-bundle: a devm start of %s is running; try again once it finishes", projectName), http.StatusConflict)
			return
		}
		// A config-being-applied record with no start running is one an
		// interrupted start left.
		applying, err := ReadApplyingConfig(cfg, projectName)
		if err != nil {
			daemonlog.Errorf(r.Context(), "refresh-bundle: guest-requested refresh of %s: %v", projectName, err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if applying != nil {
			http.Error(w, fmt.Sprintf("refresh-bundle: a devm start of %s was interrupted before it finished; run `devm start` on the Mac to finish it, then try again", projectName), http.StatusConflict)
			return
		}
		started := time.Now()
		summary, err := RefreshGuestBundle(r.Context(), cfg, cache, tr, projectName)
		if err != nil {
			// Distinguish the missing-snapshot precondition from
			// operational errors so callers get an actionable
			// status code.
			if errors.Is(err, ErrNoStateSnapshot) {
				http.Error(w, err.Error(), http.StatusPreconditionFailed)
				return
			}
			// The guest closing its request ends the refresh; the
			// guest's own devm upgrade reports that.
			if r.Context().Err() != nil && errors.Is(err, context.Canceled) {
				daemonlog.Infof(r.Context(), "refresh-bundle: guest-requested refresh of %s ended: the guest hung up", projectName)
				return
			}
			daemonlog.Errorf(r.Context(), "refresh-bundle: guest-requested refresh of %s: %v", projectName, err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		daemonlog.Infof(r.Context(), "refresh-bundle: guest-requested refresh of %s done in %s (%s -> %s)",
			projectName, time.Since(started).Round(time.Millisecond), summary.OldFingerprint, summary.NewFingerprint)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "bundle refreshed for %s\n  old fingerprint: %s\n  new fingerprint: %s\n  devm bytes:      %d\n",
			summary.ProjectID, summary.OldFingerprint, summary.NewFingerprint, summary.GuestDevmBytes)
	})
}

// catchUpHolder is how a user waiting on a project's lock is told the
// startup catch-up holds it.
const catchUpHolder = "the daemon is refreshing its bundle after an upgrade"

// BundleDriftCatchup iterates the cache's known projects and refreshes
// the bundle for every running project whose stored
// StateSnapshot.BundleFingerprint differs from the daemon's current
// Fingerprint. Best-effort: an error against one project logs and the
// sweep continues to the next, so one broken project can't stall the
// others. It stops at the next project once ctx ends.
//
// It runs while the daemon serves, so each project's refresh holds
// that project's lock, and decides under it: a command on the project
// waits for its refresh, and a stop, start, purge or reconcile that
// ran while the sweep waited for the lock is seen, not raced.
func BundleDriftCatchup(ctx context.Context, cfg identity.Config, cache *StateCache, tr *tart.Tart, locks *ProjectLocks, starts *StartStopRegistry) {
	current := CurrentBundleFingerprint(cache)
	if current == "" {
		return
	}
	for projectID := range cache.AllProjectRows() {
		if ctx.Err() != nil {
			return
		}
		pctx := daemonlog.WithProject(ctx, projectID)
		// Checked before the lock so a project with nothing to refresh
		// is never waited for, and again under it.
		if _, ok := catchUpDrift(pctx, cfg, cache, projectID, current); !ok {
			continue
		}
		unlock, err := locks.LockBackground(ctx, projectID, catchUpHolder)
		if err != nil {
			return
		}
		stopped := catchUpOne(ctx, pctx, cfg, cache, tr, starts, projectID, current)
		unlock()
		if stopped {
			return
		}
	}
}

// catchUpDrift reports whether projectID is running with a stored
// baseline whose bundle fingerprint is not current, and that baseline's
// fingerprint.
func catchUpDrift(ctx context.Context, cfg identity.Config, cache *StateCache, projectID, current string) (oldFP string, drifted bool) {
	row, ok := cache.ProjectRow(projectID)
	if !ok || row.VMState != VMRunning {
		return "", false
	}
	snap, err := ReadStateSnapshot(cfg, projectID)
	if err != nil {
		daemonlog.Errorf(ctx, "refresh-bundle: startup catchup: read snapshot for %s: %v", projectID, err)
		return "", false
	}
	if snap == nil || snap.BundleFingerprint == current {
		return "", false
	}
	return snap.BundleFingerprint, true
}

// catchUpOne refreshes projectID under its lock, unless it no longer
// needs it. It reports whether the sweep should stop: base, the
// sweep's context, ended mid-refresh.
func catchUpOne(base, ctx context.Context, cfg identity.Config, cache *StateCache, tr *tart.Tart, starts *StartStopRegistry, projectID, current string) (stop bool) {
	// A start pipes its own bundle and records its baseline, without
	// the lock between its steps; piping the old baseline's bundle now
	// would land in the middle of it.
	if starts.startActive(projectID) {
		daemonlog.Infof(ctx, "refresh-bundle: startup catchup: skipped %s: a devm start of it is running and pipes its own bundle", projectID)
		return false
	}
	oldFP, drifted := catchUpDrift(ctx, cfg, cache, projectID, current)
	if !drifted {
		return false
	}
	// A config-being-applied record with no start running is one an
	// interrupted start left.
	applying, err := ReadApplyingConfig(cfg, projectID)
	if err != nil {
		daemonlog.Errorf(ctx, "refresh-bundle: startup catchup: read config being applied for %s: %v", projectID, err)
		return false
	}
	if applying != nil {
		daemonlog.Infof(ctx, "refresh-bundle: startup catchup: skipped %s: a devm start of it is in progress or was interrupted; `devm start` on the Mac finishes it", projectID)
		return false
	}
	err = refreshOneForCatchup(ctx, cfg, cache, tr, projectID)
	switch {
	case err == nil:
		daemonlog.Infof(ctx, "refresh-bundle: startup catchup: refreshed %s (%s -> %s)", projectID, oldFP, current)
	case base.Err() != nil:
		daemonlog.Infof(ctx, "refresh-bundle: startup catchup: stopped refreshing %s: the daemon is stopping", projectID)
		return true
	case errors.Is(err, context.DeadlineExceeded):
		daemonlog.Errorf(ctx, "refresh-bundle: startup catchup: sweep-timeout %s after %s: %v", projectID, bundleCatchupPerProjectTimeout, err)
	default:
		daemonlog.Errorf(ctx, "refresh-bundle: startup catchup: refresh %s: %v", projectID, err)
	}
	return false
}

// refreshOneForCatchup builds a project's bundle, then pipes it into
// the guest under bundleCatchupPerProjectTimeout so a wedged guest
// agent gets skipped instead of stalling the startup sweep. Extracted
// so the deferred cancel scopes to one iteration. ctx carries the
// project.
func refreshOneForCatchup(ctx context.Context, cfg identity.Config, cache *StateCache, tr *tart.Tart, projectID string) error {
	b, err := buildGuestBundleRefresh(cfg, projectID)
	if err != nil {
		return err
	}
	pctx, cancel := context.WithTimeout(ctx, bundleCatchupPerProjectTimeout)
	defer cancel()
	_, err = b.pipe(pctx, cfg, cache, tr, projectID)
	return err
}

// declaredTemplates is how many template installers cfg renders to.
func declaredTemplates(cfg schema.Config) int {
	n := 0
	for _, svc := range cfg.Services.Entries {
		n += len(svc.Templates)
	}
	return n
}

// sameSnapshot reports whether a and b record the same baseline, as
// their stored JSON compares.
func sameSnapshot(a, b *StateSnapshot) (bool, error) {
	if a == nil || b == nil {
		return a == b, nil
	}
	ja, err := json.Marshal(a)
	if err != nil {
		return false, err
	}
	jb, err := json.Marshal(b)
	if err != nil {
		return false, err
	}
	return bytes.Equal(ja, jb), nil
}

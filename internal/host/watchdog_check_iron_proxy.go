package host

import (
	"context"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/mdubb86/devm/internal/wire"
)

type ironProxyCheck struct{}

func NewIronProxyCheck() Check { return &ironProxyCheck{} }

func (ironProxyCheck) Name() string { return "iron-proxy" }

func (ironProxyCheck) Run(ctx context.Context, cache *StateCache, gt GroundTruth) (bool, error) {
	driftedAny := false
	for _, projectID := range gt.KnownProjectNames() {
		ctx := daemonlog.WithProject(ctx, projectID)
		expected, ok := cache.ProjectRow(projectID)
		if !ok {
			// A snapshot without a row is a project mid-teardown or one
			// whose startVM never finished; it has no iron-proxy to keep.
			continue
		}
		observed := gt.IronProxyHealth(ctx, projectID)
		if observed.Status == expected.IronProxyHealth.Status {
			cache.TouchProjectReconciled(projectID)
			continue
		}
		driftedAny = true
		respawned := false
		var repairErr error
		if observed.Status == wire.ProxyMissing {
			respawned, repairErr = gt.RespawnIronProxy(ctx, projectID)
		}

		// Both reads above were taken without the project lock, so a
		// stopVM may have run since. Re-observe and record under the
		// lock so the cache never holds a health older than stopVM's
		// own write, and never regains a row a destroy removed. A drift
		// seen mid-startVM waits here for the rest of that start.
		observed = recordIronProxyHealth(ctx, cache, gt, projectID)

		switch {
		case repairErr != nil:
			daemonlog.Errorf(ctx, "watchdog: drift on iron-proxy for %s: repair failed: %v", projectID, repairErr)
		case respawned:
			daemonlog.Warnf(ctx, "watchdog: drift on iron-proxy for %s: %s → %s, repaired",
				projectID, expected.IronProxyHealth.Status, observed.Status)
		default:
			daemonlog.Warnf(ctx, "watchdog: drift on iron-proxy for %s: %s → %s, cache reconciled to observed",
				projectID, expected.IronProxyHealth.Status, observed.Status)
		}
	}
	return driftedAny, nil
}

func recordIronProxyHealth(ctx context.Context, cache *StateCache, gt GroundTruth, projectID string) wire.ProxyHealth {
	unlock := gt.LockProject(projectID)
	defer unlock()
	observed := gt.IronProxyHealth(ctx, projectID)
	cache.UpdateProject(projectID, func(row *ProjectRow) {
		row.IronProxyHealth = observed
		row.LastReconciledAt = time.Now()
	})
	return observed
}

// adoptedExitHandler is the supervisor's OnAdoptedExit handler. For an
// adopted iron-proxy that exited unexpectedly it records the project's
// iron-proxy health as observed now, under the project lock
// (recordIronProxyHealth), so status reports it missing from the moment
// it died. Then it runs it again through the daemon's heal path
// (RespawnDeadIronProxy), as the supervisor runs a spawned one again.
// A project the cache has no row for is left alone.
func adoptedExitHandler(cache *StateCache, gt GroundTruth) func(supervisor.Key) {
	return func(k supervisor.Key) {
		if k.Role != supervisor.RoleProxy {
			return
		}
		// An exit callback has no caller's context to carry the
		// project.
		ctx := daemonlog.WithProject(context.Background(), k.ProjectID)
		recordIronProxyHealth(ctx, cache, gt, k.ProjectID)
		go healAdoptedIronProxy(ctx, cache, gt, k.ProjectID)
	}
}

// healAdoptedIronProxy waits supervisor.RestartDelay, as the supervisor
// does before running a spawned process again, and keeps waiting
// (doubling the delay) while the daemon has not yet observed the
// project's VM: an exit replayed at startup, before the warmup's VM
// check. Then it tries the heal once. The heal decides under the project
// lock whether the project is meant to run. As the supervisor gives up
// on a spawned process whose restart failed to start, a failed heal is
// logged and the iron-proxy stays missing, which status reports and
// `devm reconcile` or `devm start` heals. It ends at once for a project
// torn down meanwhile.
func healAdoptedIronProxy(ctx context.Context, cache *StateCache, gt GroundTruth, projectID string) {
	delay := adoptedHealBackoff()
	for {
		time.Sleep(delay())
		row, ok := cache.ProjectRow(projectID)
		if !ok {
			return
		}
		if row.VMState == "" {
			continue
		}
		break
	}
	respawned, err := gt.RespawnIronProxy(ctx, projectID)
	switch {
	case err != nil:
		daemonlog.Errorf(ctx, "iron-proxy heal: adopted iron-proxy for %s exited; running it again failed: %v; it stays missing until `devm reconcile` or `devm start`", projectID, err)
	case respawned:
		daemonlog.Infof(ctx, "iron-proxy heal: adopted iron-proxy for %s exited; ran it again", projectID)
	}
	recordIronProxyHealth(ctx, cache, gt, projectID)
}

// adoptedHealBackoff returns the delays healAdoptedIronProxy waits; a
// test shortens them.
var adoptedHealBackoff = func() func() time.Duration { return supervisor.NewRestartBackoff().Next }

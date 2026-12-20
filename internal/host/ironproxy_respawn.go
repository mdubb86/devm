package host

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/mdubb86/devm/internal/wire"
)

// RespawnDeadIronProxy is the daemon's one heal path for a dead
// iron-proxy the supervisor does not run again itself: an adopted one
// that exited (adoptedExitHandler) and one already dead when the daemon
// started (the watchdog's iron-proxy check). It rebuilds the config
// from the project's last applied config (the baseline,
// StateSnapshot.Cfg), never from the working-copy devm.yaml or anything
// the guest writes, with secret values from the daemon's on-disk store,
// and spawns a fresh iron-proxy, which must prove ready
// (proveIronProxyReady). It reports whether it spawned one; one that
// spawned but is not ready is stopped and is an error. It spawns none
// while another process holds one of the project's iron-proxy ports.
// docs/superpowers/specs/2026-11-23-daemon-heals-iron-proxy-design.md.
//
// Everything is decided under the project's reconcile lock, the lock
// startVM, reconcile and stopVM all hold. A missing proxy alone
// cannot tell a crash from a deliberate stopVM, and the state
// snapshot and iron-proxy yaml outlive both a plain stop and the early
// part of a teardown. The cache row, which stopVM removes (destroy)
// or marks stopped before releasing the lock, is what says whether the
// project is still meant to run.
func RespawnDeadIronProxy(
	ctx context.Context,
	cfg identity.Config,
	sup *supervisor.Supervisor,
	proxy *ProxyServer,
	cache *StateCache,
	projectID string,
	locks *ProjectLocks,
	starts *StartStopRegistry,
) (bool, error) {
	unlock := locks.Lock(projectID)
	defer unlock()

	// A torn-down project has no row, so its VM state reads "".
	row, _ := cache.ProjectRow(projectID)
	if row.VMState != VMRunning {
		daemonlog.Infof(ctx, "iron-proxy heal: %s not respawned: VM state is %q, not running", projectID, row.VMState)
		return false, nil
	}

	// A start provisioning the project sets its iron-proxy up itself,
	// from the config it is applying; the heal leaves it to that start.
	if starts.startActive(projectID) {
		daemonlog.Infof(ctx, "iron-proxy heal: %s not respawned: a start is provisioning it", projectID)
		return false, nil
	}

	// A startVM that raced us to the lock may have already respawned
	// iron-proxy, in which case we'd otherwise stop+spawn again
	// pointlessly.
	if ComputeProxyHealth(cfg, sup, proxy, projectID).Status != wire.ProxyMissing {
		return false, nil
	}
	// A crashed iron-proxy the supervisor runs again after its backoff
	// is the supervisor's to restart; a spawn here would race it.
	key := supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy}
	if sup.RestartsOnExit(key) {
		daemonlog.Infof(ctx, "iron-proxy heal: %s not respawned: the supervisor runs it again", projectID)
		return false, nil
	}

	snap, err := ReadStateSnapshot(cfg, projectID)
	if err != nil {
		return false, fmt.Errorf("read snapshot: %w", err)
	}
	if snap == nil {
		return false, errors.New("no state snapshot")
	}

	proxyCfg, err := rebuildIronProxyConfig(cfg, projectID, snap.Cfg)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("no prior iron-proxy config on disk (project may be stopping)")
		}
		return false, fmt.Errorf("rebuild config: %w", err)
	}
	// A port another process holds stays held: a spawn on it can only
	// fail, so the heal records the clash and leaves recovery to
	// `devm stop && devm start`. The proxy is not running here, so
	// nothing of its own holds its ports.
	clash, err := findIronProxyPortClash(projectID, proxyCfg)
	if err != nil {
		return false, fmt.Errorf("probe iron-proxy listen addresses: %w", err)
	}
	if clash != nil {
		ironProxyClashes.record(projectID, *clash)
		return false, nil
	}
	if err := stopIfPresent(ctx, sup, key); err != nil {
		return false, fmt.Errorf("stop iron-proxy: %w", err)
	}
	// The cache goes to the spawn so a later crash of this proxy reads
	// missing at once, as for any spawned iron-proxy.
	if err := spawnIronProxyFn(ctx, cfg, sup, projectID, proxyCfg, proxy, cache); err != nil {
		return false, ironProxySpawnFailed(projectID, proxyCfg, cfg, proxy, cache, err)
	}
	if err := proveIronProxyReady(ctx, sup, projectID, proxyCfg, cfg, proxy, cache); err != nil {
		return false, err
	}
	return true, nil
}

package host

import (
	"context"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/identity"
)

// rehydrateCacheFromStateSnapshots restores per-project cache fields
// from persisted StateSnapshot files on daemon-restart adopt. Only
// fields that were written once at startVM time and never re-derived
// by the watchdog need this — everything the watchdog reconciles
// (VMState, IronProxyHealth, ApproveState) gets refreshed on the next
// RunOnce and doesn't belong here.
//
// Currently that's MacCwd: the passthrough/approve handlers reject
// requests with 412 "project not started" when it's empty, so a
// running-VM project whose daemon was restarted becomes silently
// unusable for guest-initiated flows without this rehydrate.
//
// Best-effort per project: a missing or unparseable snapshot logs and
// the project keeps running with the fields unset — the user recovers
// via `devm start` from the project dir, same as the original
// startVM path.
func rehydrateCacheFromStateSnapshots(ctx context.Context, cfg identity.Config, cache *StateCache, projectIDs []string) {
	for _, id := range projectIDs {
		ctx := daemonlog.WithProject(ctx, id)
		snap, err := ReadStateSnapshot(cfg, id)
		if err != nil {
			daemonlog.Errorf(ctx, "host: adopt cache rehydrate: read state for %s: %v", id, err)
			continue
		}
		if snap == nil {
			continue
		}
		if snap.MacCwd != "" {
			cache.SetMacCwd(id, snap.MacCwd)
		}
	}
}

// seedCacheRows gives every project with a state snapshot on disk a
// cache row at daemon boot. The watchdog only updates rows that exist
// (StateCache.UpdateProject), so without this a project not started in
// this daemon's lifetime would never be reconciled or reported.
func seedCacheRows(cfg identity.Config, cache *StateCache) {
	for _, name := range KnownProjectNamesForWatchdog(cfg) {
		cache.AddProject(name)
	}
}

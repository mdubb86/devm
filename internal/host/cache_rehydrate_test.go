package host

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/wire"
)

// TestRehydrateCacheFromStateSnapshots_LoadsMacCwd pins that a
// running project's MacCwd is loaded from its persisted StateSnapshot
// into the fresh cache on daemon-restart adopt. Without this, the
// propose/passthrough/approve handlers reject every guest-initiated
// call with 412 "project not started" until the user re-runs
// `devm start` — silently-broken adopt.
func TestRehydrateCacheFromStateSnapshots_LoadsMacCwd(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod

	require.NoError(t, WriteStateSnapshot(cfg, "proj", StateSnapshot{
		Cfg:    schema.Config{Project: schema.Project{Name: "proj"}},
		MacCwd: "/Users/dev/project",
	}))

	cache := NewStateCache()
	seedCacheRows(cfg, cache)
	rehydrateCacheFromStateSnapshots(context.Background(), cfg, cache, []string{"proj"})

	row, ok := cache.ProjectRow("proj")
	require.True(t, ok)
	assert.Equal(t, "/Users/dev/project", row.MacCwd,
		"adopt rehydrate must load MacCwd from StateSnapshot into the fresh cache")
}

// TestRehydrateCacheFromStateSnapshots_MissingSnapshotSkips pins that
// a project whose state snapshot is missing (never fully cold-started,
// or hand-cleaned) doesn't break the rehydrate for other projects and
// doesn't cause the daemon to fail startup.
func TestRehydrateCacheFromStateSnapshots_MissingSnapshotSkips(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod

	require.NoError(t, WriteStateSnapshot(cfg, "good", StateSnapshot{
		Cfg:    schema.Config{Project: schema.Project{Name: "good"}},
		MacCwd: "/Users/dev/good",
	}))
	// "orphan" has no snapshot on disk.

	cache := NewStateCache()
	seedCacheRows(cfg, cache)
	rehydrateCacheFromStateSnapshots(context.Background(), cfg, cache, []string{"orphan", "good"})

	goodRow, ok := cache.ProjectRow("good")
	require.True(t, ok)
	assert.Equal(t, "/Users/dev/good", goodRow.MacCwd)

	// orphan has no snapshot, so boot gave it no row and rehydrate
	// does not invent one. The daemon didn't crash on the missing file.
	_, ok = cache.ProjectRow("orphan")
	assert.False(t, ok)
}

// TestRehydrate_RestoresExpectedSessionLabels pins the rehydrate
// contract: a persisted ExpectedSessionLabels list is restored into the
// cache on daemon-restart adopt, in the same order it was written, so
// missing-detection and MarkProjectMutagenSessionsDead both see the
// right set of labels from the first tick after restart instead of
// waiting for the user's next `devm start`.
func TestRehydrate_RestoresExpectedSessionLabels(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod

	require.NoError(t, WriteStateSnapshot(cfg, "proj", StateSnapshot{
		Cfg:                   schema.Config{Project: schema.Project{Name: "proj"}},
		MacCwd:                "/Users/dev/proj",
		ExpectedSessionLabels: []string{"config-sync", "foo", "bar"},
	}))

	cache := NewStateCache()
	cache.AddProject("proj")
	rehydrateCacheFromStateSnapshots(context.Background(), cfg, cache, []string{"proj"})

	assert.Equal(t,
		[]string{"config-sync", "foo", "bar"},
		cache.MutagenExpectedLabels("proj"),
		"rehydrate must restore ExpectedSessionLabels in the same order")
}

// TestRehydrate_AdoptedRunningProject_MissingDetectionLiveImmediately
// locks in the cross-cut invariant: after rehydrate populates
// ExpectedSessionLabels from the on-disk snapshot, the monitor-exit
// path (markRunningProjectsMutagenDead / MarkProjectMutagenSessionsDead)
// flips every expected label dead — even for a label the monitor has
// never observed since the daemon restarted. The expected-labels list
// is the source of truth here, not the Sessions map (which is empty on
// fresh adopt and would otherwise leave the project silently stranded
// in stale-OK).
func TestRehydrate_AdoptedRunningProject_MissingDetectionLiveImmediately(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod

	require.NoError(t, WriteStateSnapshot(cfg, "proj", StateSnapshot{
		Cfg:                   schema.Config{Project: schema.Project{Name: "proj"}},
		MacCwd:                "/Users/dev/proj",
		ExpectedSessionLabels: []string{"config-sync", "app", "pg-data"},
	}))

	cache := NewStateCache()
	cache.AddProject("proj")
	rehydrateCacheFromStateSnapshots(context.Background(), cfg, cache, []string{"proj"})
	// Mark the project running so markRunningProjectsMutagenDead will act
	// on it (stopped/absent projects are deliberately skipped there).
	cache.SetVMState("proj", VMRunning)

	// Simulate the monitor-exit path: no sessions have been observed
	// yet since the restart, but the monitor subprocess is reported
	// down.
	markRunningProjectsMutagenDead(cache, "monitor-down")

	row, ok := cache.ProjectRow("proj")
	require.True(t, ok)
	require.NotNil(t, row.MutagenHealth)
	require.Len(t, row.MutagenHealth.Sessions, 3,
		"every expected label must be flipped, not just the ones the monitor already reported")
	for _, label := range []string{"config-sync", "app", "pg-data"} {
		s, ok := row.MutagenHealth.Sessions[label]
		require.True(t, ok, "expected label %q must be present in the flipped map", label)
		assert.Equal(t, wire.MutagenDead, s.State, "expected label %q must be dead", label)
		assert.Equal(t, "monitor-down", s.Reason, "expected label %q must carry the monitor-down reason", label)
	}
}

// TestRehydrateCacheFromStateSnapshots_EmptyMacCwdSkipsSet pins that a
// snapshot with an empty MacCwd (e.g. written before the field was
// added, or by a code path that didn't stamp it) doesn't call
// SetMacCwd with an empty string — that would overwrite anything a
// subsequent startVM put there.
func TestRehydrateCacheFromStateSnapshots_EmptyMacCwdSkipsSet(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod

	require.NoError(t, WriteStateSnapshot(cfg, "proj", StateSnapshot{
		Cfg:    schema.Config{Project: schema.Project{Name: "proj"}},
		MacCwd: "", // deliberately empty
	}))
	cache := NewStateCache()
	// Seed a value to prove rehydrate won't clobber it with the empty
	// on-disk value.
	cache.AddProject("proj")
	cache.SetMacCwd("proj", "/preexisting/value")

	rehydrateCacheFromStateSnapshots(context.Background(), cfg, cache, []string{"proj"})

	row, _ := cache.ProjectRow("proj")
	assert.Equal(t, "/preexisting/value", row.MacCwd,
		"rehydrate must not clobber existing cache MacCwd with an empty snapshot value")
}

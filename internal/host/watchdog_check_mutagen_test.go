package host

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/wire"
)

func TestMutagenCheck_NoDrift_TouchesReconciled(t *testing.T) {
	cache := NewStateCache()
	cache.SetMutagenDaemonPID(1234)
	fake := &fakeGroundTruth{
		DataDir:      "/tmp/mutagen-data",
		Projects:     []string{"p"},
		MutagenPIDFn: func(dataDir string) (int, error) { return 1234, nil },
	}
	check := NewMutagenCheck()
	drifted, err := check.Run(context.Background(), cache, fake)
	require.NoError(t, err)
	assert.False(t, drifted)
	assert.Equal(t, 1234, cache.Global().MutagenDaemonPID)
	assert.False(t, cache.Global().LastReconciledAt.IsZero())
}

func TestMutagenCheck_DaemonDied_RespawnedAndCacheUpdated(t *testing.T) {
	cache := NewStateCache()
	cache.SetMutagenDaemonPID(1234)
	cache.AddProject("p")
	cache.SetMutagenSessionHealth("p", "repo", MutagenSessionHealth{State: wire.MutagenOK})
	respawned := false
	calls := 0
	fake := &fakeGroundTruth{
		DataDir:  "/tmp/mutagen-data",
		Projects: []string{"p"},
		MutagenPIDFn: func(dataDir string) (int, error) {
			calls++
			if calls == 1 {
				return 0, nil // dead
			}
			return 5678, nil // fresh pid after respawn
		},
		RespawnMutagenFn: func(ctx context.Context) error {
			respawned = true
			return nil
		},
	}
	check := NewMutagenCheck()
	drifted, err := check.Run(context.Background(), cache, fake)
	require.NoError(t, err)
	assert.True(t, drifted)
	assert.True(t, respawned)
	assert.Equal(t, 5678, cache.Global().MutagenDaemonPID)
	row, _ := cache.ProjectRow("p")
	assert.Equal(t, wire.MutagenOK, row.MutagenHealth.Aggregate(),
		"a successful respawn must not flip the subscriber-owned session state")
}

func TestMutagenCheck_RespawnFailed_HealthReflectsDead(t *testing.T) {
	cache := NewStateCache()
	cache.SetMutagenDaemonPID(1234)
	cache.AddProject("p")
	cache.SetVMState("p", VMRunning)
	// MarkProjectMutagenSessionsDead (called by the mutagen watchdog
	// check's respawn-failed branch) sources its label set from
	// ExpectedSessionLabels, so seed that too — without it the call
	// no-ops and the test can't observe the dead state.
	cache.SetMutagenExpectedLabels("p", []string{"repo"})
	cache.SetMutagenSessionHealth("p", "repo", MutagenSessionHealth{State: wire.MutagenOK})
	fake := &fakeGroundTruth{
		DataDir:      "/tmp/m",
		Projects:     []string{"p"},
		MutagenPIDFn: func(dataDir string) (int, error) { return 0, nil },
		RespawnMutagenFn: func(ctx context.Context) error {
			return errRespawnFailed
		},
	}
	check := NewMutagenCheck()
	drifted, err := check.Run(context.Background(), cache, fake)
	require.Error(t, err)
	assert.True(t, drifted)
	assert.Equal(t, 0, cache.Global().MutagenDaemonPID)
	row, _ := cache.ProjectRow("p")
	require.NotNil(t, row.MutagenHealth)
	got := row.MutagenHealth.Sessions["repo"]
	assert.Equal(t, wire.MutagenDead, got.State)
	assert.Equal(t, "daemon-down", got.Reason)
}

// TestMutagenCheck_FinalPIDZero_FlipsEveryExpectedSessionToDaemonDown
// pins the PID==0 branch at the fan-out layer: every expected label of
// every running project flips to {Dead, "daemon-down"}, not just one
// label of one project. Catches a scoping bug that would flip only the
// first project or only a single hard-coded label when a fleet-wide
// daemon outage is the whole point of this branch.
func TestMutagenCheck_FinalPIDZero_FlipsEveryExpectedSessionToDaemonDown(t *testing.T) {
	cache := NewStateCache()
	cache.SetMutagenDaemonPID(1234)
	for _, p := range []string{"proj-a", "proj-b"} {
		cache.AddProject(p)
		cache.SetVMState(p, VMRunning)
		cache.SetMutagenExpectedLabels(p, []string{"config-sync", "code"})
		cache.SetMutagenSessionHealth(p, "config-sync", MutagenSessionHealth{State: wire.MutagenOK})
		cache.SetMutagenSessionHealth(p, "code", MutagenSessionHealth{State: wire.MutagenOK})
	}
	fake := &fakeGroundTruth{
		DataDir:      "/tmp/m",
		Projects:     []string{"proj-a", "proj-b"},
		MutagenPIDFn: func(dataDir string) (int, error) { return 0, nil },
		RespawnMutagenFn: func(ctx context.Context) error {
			return errRespawnFailed
		},
	}
	check := NewMutagenCheck()
	drifted, err := check.Run(context.Background(), cache, fake)
	require.Error(t, err)
	assert.True(t, drifted)
	assert.Equal(t, 0, cache.Global().MutagenDaemonPID)

	for _, p := range []string{"proj-a", "proj-b"} {
		row, ok := cache.ProjectRow(p)
		require.True(t, ok, "project %s row missing", p)
		require.NotNil(t, row.MutagenHealth, "project %s MutagenHealth not materialized", p)
		for _, label := range []string{"config-sync", "code"} {
			got := row.MutagenHealth.Sessions[label]
			assert.Equal(t, wire.MutagenDead, got.State, "project=%s label=%s", p, label)
			assert.Equal(t, "daemon-down", got.Reason, "project=%s label=%s", p, label)
		}
	}
}

// TestMutagenCheck_DaemonAlive_DoesNotSeedAnything pins the no-seed-OK
// invariant on the healthy branch: when the observed PID matches the
// expected PID, a known project whose MutagenHealth is still nil (the
// first-tick gap before the monitor has observed anything) must stay
// nil. Catches a regression that would re-introduce the deleted
// seed-OK-if-empty floor and materialize a synthetic MutagenOK row the
// monitor never actually confirmed.
func TestMutagenCheck_DaemonAlive_DoesNotSeedAnything(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("p")
	cache.SetMutagenDaemonPID(1234)
	cache.SetMutagenExpectedLabels("p", []string{"config-sync", "code"})
	// MutagenHealth deliberately left nil — the first-tick gap.
	fake := &fakeGroundTruth{
		DataDir:      "/tmp/m",
		Projects:     []string{"p"},
		MutagenPIDFn: func(dataDir string) (int, error) { return 1234, nil },
	}
	check := NewMutagenCheck()
	drifted, err := check.Run(context.Background(), cache, fake)
	require.NoError(t, err)
	assert.False(t, drifted)

	row, ok := cache.ProjectRow("p")
	require.True(t, ok)
	assert.Nil(t, row.MutagenHealth,
		"alive-daemon path must not synthesize a MutagenHealth row the monitor never confirmed")
}

// TestMutagenCheck_StoppedProject_Untouched pins that the PID==0 branch
// does not materialize MutagenHealth for a project whose
// ExpectedSessionLabels has never been seeded — a stopped-or-never-
// started project that happens to appear in KnownProjectNames. The
// running project in the same fleet still flips to daemon-down, so this
// is specifically about the per-project scoping, not the branch firing
// at all.
func TestMutagenCheck_StoppedProject_Untouched(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("running-p")
	cache.AddProject("stopped-p")
	cache.SetMutagenDaemonPID(1234)
	cache.SetVMState("running-p", VMRunning)

	cache.SetMutagenExpectedLabels("running-p", []string{"repo"})
	cache.SetMutagenSessionHealth("running-p", "repo", MutagenSessionHealth{State: wire.MutagenOK})
	// stopped-p is known to the watchdog's enumerator but has never been
	// through the start flow that populates ExpectedSessionLabels, so
	// MarkProjectMutagenSessionsDead must no-op for it.
	cache.SetMacCwd("stopped-p", "/s")

	fake := &fakeGroundTruth{
		DataDir:      "/tmp/m",
		Projects:     []string{"running-p", "stopped-p"},
		MutagenPIDFn: func(dataDir string) (int, error) { return 0, nil },
		RespawnMutagenFn: func(ctx context.Context) error {
			return errRespawnFailed
		},
	}
	check := NewMutagenCheck()
	drifted, err := check.Run(context.Background(), cache, fake)
	require.Error(t, err)
	assert.True(t, drifted)

	running, ok := cache.ProjectRow("running-p")
	require.True(t, ok)
	require.NotNil(t, running.MutagenHealth, "running project must flip under PID==0")
	got := running.MutagenHealth.Sessions["repo"]
	assert.Equal(t, wire.MutagenDead, got.State)
	assert.Equal(t, "daemon-down", got.Reason)

	stopped, ok := cache.ProjectRow("stopped-p")
	require.True(t, ok)
	assert.Nil(t, stopped.MutagenHealth,
		"stopped project with nil ExpectedSessionLabels must not be materialized")
}

// A stopped project whose expected labels were rehydrated is not
// marked dead when the mutagen daemon is gone, as the monitor-down path
// does not mark it: no session of it is expected to be syncing.
func TestMutagenCheck_FinalPIDZero_LeavesAStoppedProjectAlone(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("running-p")
	cache.AddProject("stopped-p")
	cache.SetMutagenDaemonPID(1234)
	cache.SetVMState("running-p", VMRunning)
	cache.SetVMState("stopped-p", VMStopped)
	cache.SetMutagenExpectedLabels("running-p", []string{"repo"})
	cache.SetMutagenExpectedLabels("stopped-p", []string{"repo"})

	fake := &fakeGroundTruth{
		DataDir:          "/tmp/m",
		Projects:         []string{"running-p", "stopped-p"},
		MutagenPIDFn:     func(string) (int, error) { return 0, nil },
		RespawnMutagenFn: func(context.Context) error { return errRespawnFailed },
	}
	_, err := NewMutagenCheck().Run(context.Background(), cache, fake)
	require.Error(t, err)

	running, _ := cache.ProjectRow("running-p")
	require.NotNil(t, running.MutagenHealth)
	assert.Equal(t, MutagenSessionHealth{State: wire.MutagenDead, Reason: "daemon-down"}, running.MutagenHealth.Sessions["repo"])
	stopped, _ := cache.ProjectRow("stopped-p")
	assert.Nil(t, stopped.MutagenHealth, "a stopped project is not reported dead")
}

func TestMutagenCheck_NoCacheRow_NotCreated(t *testing.T) {
	for _, tc := range []struct {
		name string
		pid  int
	}{
		{name: "daemon alive", pid: 1234},
		{name: "daemon dead", pid: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := NewStateCache()
			cache.SetMutagenDaemonPID(1234)
			fake := &fakeGroundTruth{
				DataDir:          "/tmp/mutagen-data",
				Projects:         []string{"p"},
				MutagenPIDFn:     func(dataDir string) (int, error) { return tc.pid, nil },
				RespawnMutagenFn: func(ctx context.Context) error { return errRespawnFailed },
			}
			_, _ = NewMutagenCheck().Run(context.Background(), cache, fake)
			_, ok := cache.ProjectRow("p")
			assert.False(t, ok, "the check must never create a cache row")
		})
	}
}

// A mutagen check failure is about no project: the check returns it
// and the watchdog logs it, once.
func TestMutagenCheck_FailuresAreLoggedOnce(t *testing.T) {
	for name, fake := range map[string]*fakeGroundTruth{
		"observe": {
			DataDir:      "/tmp/m",
			MutagenPIDFn: func(string) (int, error) { return 0, errors.New("lock unreadable for test") },
		},
		"repair": {
			DataDir:          "/tmp/m",
			MutagenPIDFn:     func(string) (int, error) { return 0, nil },
			RespawnMutagenFn: func(context.Context) error { return errors.New("lock unreadable for test") },
		},
	} {
		t.Run(name, func(t *testing.T) {
			cache := NewStateCache()
			cache.SetMutagenDaemonPID(1234)
			errs := captureDaemonErrors(t)

			NewStateWatchdog(cache, fake, []Check{NewMutagenCheck()}, time.Hour).RunOnce(context.Background())

			assert.Equal(t, 1, strings.Count(errs.String(), "lock unreadable for test"), errs.String())
			assert.Contains(t, errs.String(), "watchdog: check mutagen errored")
		})
	}
}

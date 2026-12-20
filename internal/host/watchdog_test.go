package host

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingCheck struct {
	name     string
	drifted  bool
	err      error
	runCount int
}

func (c *recordingCheck) Name() string { return c.name }

func (c *recordingCheck) Run(ctx context.Context, cache *StateCache, gt GroundTruth) (bool, error) {
	c.runCount++
	return c.drifted, c.err
}

func TestStateWatchdog_RunOnce_CallsEveryCheck(t *testing.T) {
	checks := []Check{
		&recordingCheck{name: "a"},
		&recordingCheck{name: "b", drifted: true},
		&recordingCheck{name: "c"},
	}

	w := NewStateWatchdog(NewStateCache(), nil, checks, 60*time.Second)
	drifts := w.RunOnce(context.Background())

	assert.Equal(t, 1, drifts)
	for _, c := range checks {
		rc := c.(*recordingCheck)
		assert.Equal(t, 1, rc.runCount, "check %s should run exactly once", rc.name)
	}
}

func TestStateWatchdog_Run_FiresRunOnce_ThenCancels(t *testing.T) {
	check := &recordingCheck{name: "ticking"}
	w := NewStateWatchdog(NewStateCache(), nil, []Check{check}, 5*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after ctx cancel")
	}

	assert.Greater(t, check.runCount, 1, "ticker should have fired RunOnce more than once")
}

func TestStateWatchdog_RunOnce_CheckError_LoggedNotFatal(t *testing.T) {
	checks := []Check{
		&recordingCheck{name: "erroring", err: errors.New("boom")},
		&recordingCheck{name: "drifted", drifted: true},
	}

	w := NewStateWatchdog(NewStateCache(), nil, checks, 60*time.Second)
	drifts := w.RunOnce(context.Background())

	assert.Equal(t, 1, drifts)
}

// At boot the cache holds only the seeded rows. A project whose VM kept
// running while its iron-proxy died with the daemon must still be
// repaired on the warmup pass, so the iron-proxy repair has to see the
// vm check's result in the same pass.
func TestStateWatchdog_Warmup_RepairsIronProxyForRunningVM(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{
		Cfg: schema.Config{Project: schema.Project{Name: "p"}},
	}))
	withNoProxyListenerRetryDelay(t)

	cache := NewStateCache()
	cache.SetMutagenDaemonPID(1234)
	seedCacheRows(identity.Prod, cache)

	var vmStateAtRepair *VMState
	fake := &fakeGroundTruth{
		Projects:     KnownProjectNamesForWatchdog(identity.Prod),
		DataDir:      "/tmp/mutagen-data",
		MutagenPIDFn: func(string) (int, error) { return 1234, nil },
		TartListFn: func(context.Context) ([]tart.VM, error) {
			return []tart.VM{{Name: "p", Running: true}}, nil
		},
		IronProxyHealthFn: func(context.Context, string) wire.ProxyHealth {
			return wire.ProxyHealth{Status: wire.ProxyMissing}
		},
		RespawnIronFn: func(_ context.Context, projectID string) (bool, error) {
			row, _ := cache.ProjectRow(projectID)
			vmStateAtRepair = &row.VMState
			return true, nil
		},
		ProxyListenerHealthFn: func(context.Context, string) bool { return true },
		MutagenSessionsFn:     func(context.Context, string) ([]mutagen.SyncSession, error) { return nil, nil },
	}
	require.Equal(t, []string{"p"}, fake.Projects)

	NewStateWatchdog(cache, fake, newStateWatchdogChecks(), time.Hour).RunOnce(context.Background())

	require.NotNil(t, vmStateAtRepair, "warmup must attempt the iron-proxy repair")
	assert.Equal(t, VMRunning, *vmStateAtRepair)
}

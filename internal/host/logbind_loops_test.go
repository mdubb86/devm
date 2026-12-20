package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
)

// The watchdog's findings over two projects each carry their own
// project: a record about one never carries the other.
func TestWatchdogChecks_EachFindingCarriesItsProject(t *testing.T) {
	records := captureRecords(t)
	cache := NewStateCache()
	for _, p := range []string{"wa", "wb"} {
		cache.AddProject(p)
		cache.SetVMState(p, VMRunning)
		cache.SetMacCwd(p, "/mac/"+p)
	}
	fake := &fakeGroundTruth{
		Projects:   []string{"wa", "wb"},
		TartListFn: func(context.Context) ([]tart.VM, error) { return nil, nil },
		ApproveStateFn: func(string, string) (ApproveStateSummary, error) {
			return ApproveStateSummary{Diverged: true}, nil
		},
	}

	for _, check := range []Check{NewVMCheck(), NewApproveCheck()} {
		drifted, err := check.Run(context.Background(), cache, fake)
		require.NoError(t, err)
		require.True(t, drifted, check.Name())
	}

	recs := records()
	for _, p := range []string{"wa", "wb"} {
		assert.Equal(t, []string{p}, projectsOf(t, recs, "drift on vm for "+p+":"), p)
		assert.Equal(t, []string{p}, projectsOf(t, recs, "drift on approve-state for "+p+":"), p)
	}
}

// Orphan GC over two projects records each removal under its own
// project.
func TestGCOrphanedProjects_EachRemovalCarriesItsProject(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, p := range []string{"ghost-1", "ghost-2"} {
		require.NoError(t, WriteStateSnapshot(identity.Prod, p, StateSnapshot{Cfg: schema.Config{}}))
	}
	records := captureRecords(t)

	require.NoError(t, GCOrphanedProjects(context.Background(), identity.Prod, staticTartList{}))

	recs := records()
	assert.Equal(t, []string{"ghost-1"}, projectsOf(t, recs, `removed stale project "ghost-1"`))
	assert.Equal(t, []string{"ghost-2"}, projectsOf(t, recs, `removed stale project "ghost-2"`))
}

// Adoption's passes over two projects record each one's failure under
// its own project: the cache rehydrate and the iron-proxy lookup.
func TestAdoptionPasses_EachRecordCarriesItsProject(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	require.NoError(t, os.MkdirAll(StateDir(cfg), 0o700))
	for _, p := range []string{"ra", "rb"} {
		require.NoError(t, os.WriteFile(filepath.Join(StateDir(cfg), p+".json"), []byte("{not json"), 0o600))
	}
	records := captureRecords(t)

	rehydrateCacheFromStateSnapshots(context.Background(), cfg, NewStateCache(), []string{"ra", "rb"})
	now := time.Now()
	identifyIronProxies(context.Background(), []listedIronProxy{
		{PID: exitedPID(t), ProjectID: "ia", Elapsed: time.Second},
		{PID: exitedPID(t), ProjectID: "ib", Elapsed: time.Second},
	}, now, now)

	recs := records()
	for _, p := range []string{"ra", "rb"} {
		assert.Equal(t, []string{p}, projectsOf(t, recs, "read state for "+p+":"), p)
	}
	for _, p := range []string{"ia", "ib"} {
		assert.Equal(t, []string{p}, projectsOf(t, recs, "iron-proxy for "+p+" "), p)
	}
}

// The mutagen monitor's session transitions over two projects each
// carry their own project.
func TestMutagenMonitor_EachTransitionCarriesItsProject(t *testing.T) {
	cache := NewStateCache()
	for _, p := range []string{"ma", "mb"} {
		cache.AddProject(p)
		cache.SetMacCwd(p, "/"+p)
	}
	records := captureRecords(t)

	body := strings.Join([]string{
		"ma|repo|devm-ma|HaltedOnRootDeletion|0",
		"mb|repo|devm-mb|HaltedOnRootDeletion|0",
		mutagenMonitorTickMarker,
	}, "\n") + "\n"
	require.True(t, subscribeMutagenMonitorFromReader(context.Background(), strings.NewReader(body), cache))

	recs := records()
	for _, p := range []string{"ma", "mb"} {
		assert.Equal(t, []string{p}, projectsOf(t, recs, "mutagen: project="+p+" "), p)
	}
}

// The monitor warns of an unknown session status once daemon-wide, so
// the warning carries no project, though the session's transition does.
func TestMutagenMonitor_UnknownStatusWarningCarriesNoProject(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("mu")
	cache.SetMacCwd("mu", "/mu")
	records := captureRecords(t)

	body := "mu|repo|devm-mu|LogBindTestUnknownStatus|0\n" + mutagenMonitorTickMarker + "\n"
	require.True(t, subscribeMutagenMonitorFromReader(context.Background(), strings.NewReader(body), cache))

	recs := records()
	assert.Equal(t, []string{""}, projectsOf(t, recs, `unrecognized session status "LogBindTestUnknownStatus"`))
	assert.Equal(t, []string{"mu"}, projectsOf(t, recs, "mutagen: project=mu "))
}

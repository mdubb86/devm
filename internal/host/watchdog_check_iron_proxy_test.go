package host

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/procid"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/mdubb86/devm/internal/wire"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIronProxyCheck_NoDrift_TouchesReconciled(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("p")
	cache.SetIronProxyHealth("p", wire.ProxyHealth{Status: wire.ProxyOK})
	fake := &fakeGroundTruth{
		Projects: []string{"p"},
		IronProxyHealthFn: func(ctx context.Context, projectID string) wire.ProxyHealth {
			return wire.ProxyHealth{Status: wire.ProxyOK}
		},
	}
	check := NewIronProxyCheck()
	drifted, err := check.Run(context.Background(), cache, fake)
	require.NoError(t, err)
	assert.False(t, drifted)
	row, _ := cache.ProjectRow("p")
	assert.False(t, row.LastReconciledAt.IsZero())
}

func TestIronProxyCheck_DriftMissing_RespawnedAndCacheUpdated(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("p")
	cache.SetIronProxyHealth("p", wire.ProxyHealth{Status: wire.ProxyOK})
	respawned := false
	calls := 0
	fake := &fakeGroundTruth{
		Projects: []string{"p"},
		IronProxyHealthFn: func(ctx context.Context, projectID string) wire.ProxyHealth {
			calls++
			if calls == 1 {
				return wire.ProxyHealth{Status: wire.ProxyMissing}
			}
			return wire.ProxyHealth{Status: wire.ProxyOK}
		},
		RespawnIronFn: func(ctx context.Context, projectID string) (bool, error) {
			respawned = true
			return true, nil
		},
	}
	check := NewIronProxyCheck()
	drifted, err := check.Run(context.Background(), cache, fake)
	require.NoError(t, err)
	assert.True(t, drifted)
	assert.True(t, respawned)
	assert.Equal(t, 2, calls, "expected re-observe after respawn")
	row, _ := cache.ProjectRow("p")
	assert.Equal(t, wire.ProxyOK, row.IronProxyHealth.Status)
}

// A failed repair is logged once, with the project, and is not the
// pass's failure.
func TestIronProxyCheck_DriftRepairFailed_CacheReflectsObservedAndIsLogged(t *testing.T) {
	records := captureRecords(t)
	cache := NewStateCache()
	cache.AddProject("p")
	cache.SetIronProxyHealth("p", wire.ProxyHealth{Status: wire.ProxyOK})
	fake := &fakeGroundTruth{
		Projects: []string{"p"},
		IronProxyHealthFn: func(ctx context.Context, projectID string) wire.ProxyHealth {
			return wire.ProxyHealth{Status: wire.ProxyMissing}
		},
		RespawnIronFn: func(ctx context.Context, projectID string) (bool, error) {
			return false, errRespawnFailed
		},
	}
	check := NewIronProxyCheck()
	drifted, err := check.Run(context.Background(), cache, fake)
	assert.True(t, drifted)
	require.NoError(t, err)
	assert.Equal(t, []string{"p"}, projectsOf(t, records(), "watchdog: drift on iron-proxy for p: repair failed"))
	row, _ := cache.ProjectRow("p")
	assert.Equal(t, wire.ProxyMissing, row.IronProxyHealth.Status,
		"cache must reflect observed reality even when repair failed")
}

var errRespawnFailed = errors.New("respawn failed for test")

// A project with a state snapshot on disk but no cache row is either
// mid-teardown (stopVM destroy removed the row; the CLI has not yet
// removed the snapshot) or never finished a startVM. Neither is meant
// to have an iron-proxy, and the check must not invent a row for it.
func TestIronProxyCheck_NoCacheRow_NeitherRepairsNorCreatesRow(t *testing.T) {
	cache := NewStateCache()
	respawned := false
	fake := &fakeGroundTruth{
		Projects: []string{"p"},
		IronProxyHealthFn: func(ctx context.Context, projectID string) wire.ProxyHealth {
			return wire.ProxyHealth{Status: wire.ProxyMissing}
		},
		RespawnIronFn: func(ctx context.Context, projectID string) (bool, error) {
			respawned = true
			return true, nil
		},
	}
	_, err := NewIronProxyCheck().Run(context.Background(), cache, fake)
	require.NoError(t, err)
	assert.False(t, respawned, "no cache row means the project is not meant to be running")
	_, ok := cache.ProjectRow("p")
	assert.False(t, ok, "the check must never create a cache row")
}

// A destroy that completes while the repair waits for the project lock
// removes the row; the check's own write afterwards must not bring it
// back.
func TestIronProxyCheck_RowRemovedDuringRepair_NotRecreated(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("p")
	cache.SetVMState("p", VMRunning)
	cache.SetIronProxyHealth("p", wire.ProxyHealth{Status: wire.ProxyOK})
	fake := &fakeGroundTruth{
		Projects: []string{"p"},
		IronProxyHealthFn: func(ctx context.Context, projectID string) wire.ProxyHealth {
			return wire.ProxyHealth{Status: wire.ProxyMissing}
		},
		RespawnIronFn: func(ctx context.Context, projectID string) (bool, error) {
			cache.RemoveProject(projectID)
			return false, nil
		},
	}
	_, err := NewIronProxyCheck().Run(context.Background(), cache, fake)
	require.NoError(t, err)
	_, ok := cache.ProjectRow("p")
	assert.False(t, ok, "the check must not re-create a row a destroy removed")
}

// lockTrackingGroundTruth reports whether the project lock is held, so
// a test can see which observations the check made under it.
type lockTrackingGroundTruth struct {
	*fakeGroundTruth
	held bool
}

func (g *lockTrackingGroundTruth) LockProject(projectID string) func() {
	g.held = true
	return func() { g.held = false }
}

// The health the check records must be observed under the project lock:
// an observation taken before it could predate a stopVM that has since
// written its own value.
func TestIronProxyCheck_RecordsHealthObservedUnderLock(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("p")
	cache.SetVMState("p", VMRunning)
	cache.SetIronProxyHealth("p", wire.ProxyHealth{Status: wire.ProxyOK})
	gt := &lockTrackingGroundTruth{}
	gt.fakeGroundTruth = &fakeGroundTruth{
		Projects: []string{"p"},
		IronProxyHealthFn: func(ctx context.Context, projectID string) wire.ProxyHealth {
			if gt.held {
				return wire.ProxyHealth{Status: wire.ProxyStale}
			}
			return wire.ProxyHealth{Status: wire.ProxyMissing}
		},
		RespawnIronFn: func(ctx context.Context, projectID string) (bool, error) {
			return true, nil
		},
	}
	_, err := NewIronProxyCheck().Run(context.Background(), cache, gt)
	require.NoError(t, err)
	row, _ := cache.ProjectRow("p")
	assert.Equal(t, wire.ProxyStale, row.IronProxyHealth.Status, "the recorded health must come from the observation under the lock")
	assert.False(t, gt.held, "the lock must be released")
}

// A panic while recording must not leave the project lock held: every
// later startVM, stopVM and repair for the project would block.
func TestIronProxyCheck_PanicWhileRecording_ReleasesLock(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("p")
	cache.SetIronProxyHealth("p", wire.ProxyHealth{Status: wire.ProxyOK})
	calls := 0
	fake := &fakeGroundTruth{
		Projects: []string{"p"},
		IronProxyHealthFn: func(ctx context.Context, projectID string) wire.ProxyHealth {
			calls++
			if calls > 1 {
				panic("observe failed")
			}
			return wire.ProxyHealth{Status: wire.ProxyStale}
		},
	}
	assert.Panics(t, func() { _, _ = NewIronProxyCheck().Run(context.Background(), cache, fake) })

	locked := make(chan struct{})
	go func() {
		fake.LockProject("p")()
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(5 * time.Second):
		t.Fatal("project lock still held after the panic")
	}
}

// An adopted iron-proxy that dies flips the project's cached health
// (what /handshake and so `devm status` report) to missing as it exits,
// and is run again after the restart delay through the watchdog's
// respawn; the cache then reads ok. Other roles are left alone.
func TestAdoptedExitHandler_MissingThenRespawned(t *testing.T) {
	shortHealBackoff(t, 200*time.Millisecond)

	sup := supervisor.New()
	cache := NewStateCache()
	for _, p := range []string{"p", "q"} {
		cache.AddProject(p)
		cache.SetVMState(p, VMRunning)
		cache.SetIronProxyHealth(p, wire.ProxyHealth{Status: wire.ProxyOK})
	}
	var mu sync.Mutex
	respawnedFor := []string{}
	missingAtRespawn := false
	fake := &fakeGroundTruth{
		IronProxyHealthFn: func(_ context.Context, projectID string) wire.ProxyHealth {
			mu.Lock()
			defer mu.Unlock()
			if sup.Status(supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy}).Running || slices.Contains(respawnedFor, projectID) {
				return wire.ProxyHealth{Status: wire.ProxyOK}
			}
			return wire.ProxyHealth{Status: wire.ProxyMissing}
		},
		RespawnIronFn: func(_ context.Context, projectID string) (bool, error) {
			row, _ := cache.ProjectRow(projectID)
			mu.Lock()
			defer mu.Unlock()
			missingAtRespawn = row.IronProxyHealth.Status == wire.ProxyMissing
			respawnedFor = append(respawnedFor, projectID)
			return true, nil
		},
	}
	sup.OnAdoptedExit(adoptedExitHandler(cache, fake))

	adopt := func(k supervisor.Key) func() {
		cmd := exec.Command("sleep", "30")
		require.NoError(t, cmd.Start())
		exited := make(chan struct{})
		go func() { _ = cmd.Wait(); close(exited) }()
		t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
		p, err := procid.Lookup(cmd.Process.Pid)
		require.NoError(t, err)
		require.NoError(t, sup.Adopt(k, p))
		return func() { require.NoError(t, cmd.Process.Kill()); <-exited }
	}
	killProxy := adopt(supervisor.Key{ProjectID: "p", Role: supervisor.RoleProxy})
	killOther := adopt(supervisor.Key{ProjectID: "q", Role: supervisor.RoleMutagen})

	killOther()
	killProxy()
	require.Eventually(t, func() bool {
		row, _ := cache.ProjectRow("p")
		return row.IronProxyHealth.Status == wire.ProxyMissing
	}, 5*time.Second, 5*time.Millisecond, "the dead adopted iron-proxy is reported missing")
	require.Eventually(t, func() bool {
		row, _ := cache.ProjectRow("p")
		return row.IronProxyHealth.Status == wire.ProxyOK
	}, 5*time.Second, 10*time.Millisecond, "the respawned iron-proxy is reported ok")
	mu.Lock()
	assert.Equal(t, []string{"p"}, respawnedFor, "run again once, and only the iron-proxy")
	assert.True(t, missingAtRespawn, "status reads missing until the respawn lands")
	mu.Unlock()
	row, _ := cache.ProjectRow("q")
	assert.Equal(t, wire.ProxyOK, row.IronProxyHealth.Status, "another role's exit is not an iron-proxy's")
}

// shortHealBackoff makes healAdoptedIronProxy wait d between tries.
func shortHealBackoff(t *testing.T, d time.Duration) {
	t.Helper()
	orig := adoptedHealBackoff
	t.Cleanup(func() { adoptedHealBackoff = orig })
	adoptedHealBackoff = func() func() time.Duration { return func() time.Duration { return d } }
}

// An exit replayed at daemon startup, before the VM check has observed
// the project's VM, is not given up on: the respawn waits until the VM
// state is known, then runs it again.
func TestHealAdoptedIronProxy_WaitsForTheVMToBeObserved(t *testing.T) {
	shortHealBackoff(t, 5*time.Millisecond)
	cache := NewStateCache()
	cache.AddProject("p")
	var mu sync.Mutex
	var calls []VMState
	fake := &fakeGroundTruth{
		IronProxyHealthFn: func(context.Context, string) wire.ProxyHealth { return wire.ProxyHealth{Status: wire.ProxyOK} },
		RespawnIronFn: func(context.Context, string) (bool, error) {
			row, _ := cache.ProjectRow("p")
			mu.Lock()
			defer mu.Unlock()
			calls = append(calls, row.VMState)
			return true, nil
		},
	}
	done := make(chan struct{})
	go func() { healAdoptedIronProxy(context.Background(), cache, fake, "p"); close(done) }()
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	assert.Empty(t, calls, "no respawn before the VM's state is known")
	mu.Unlock()
	cache.SetVMState("p", VMRunning)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the respawn never ran")
	}
	assert.Equal(t, []VMState{VMRunning}, calls)
}

// A respawn that fails is not tried again, as the supervisor gives up
// on a spawned process whose restart failed to start: the iron-proxy
// stays missing for status to report and reconcile or start to heal.
func TestHealAdoptedIronProxy_AFailedRespawnIsNotRetried(t *testing.T) {
	shortHealBackoff(t, time.Millisecond)
	cache := NewStateCache()
	cache.AddProject("p")
	cache.SetVMState("p", VMRunning)
	cache.SetIronProxyHealth("p", wire.ProxyHealth{Status: wire.ProxyMissing})
	tries := 0
	fake := &fakeGroundTruth{
		IronProxyHealthFn: func(context.Context, string) wire.ProxyHealth { return wire.ProxyHealth{Status: wire.ProxyMissing} },
		RespawnIronFn: func(context.Context, string) (bool, error) {
			tries++
			return false, errors.New("rebuild config: no prior iron-proxy config on disk")
		},
	}
	done := make(chan struct{})
	go func() { healAdoptedIronProxy(context.Background(), cache, fake, "p"); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a failed respawn was retried")
	}
	assert.Equal(t, 1, tries)
	row, _ := cache.ProjectRow("p")
	assert.Equal(t, wire.ProxyMissing, row.IronProxyHealth.Status)
}

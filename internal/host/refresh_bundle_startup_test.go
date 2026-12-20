package host

import (
	"bufio"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBundleDriftCatchup_RefreshesDriftedRunningProject(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})

	require.NoError(t, WriteStateSnapshot(cfg, "proj", StateSnapshot{
		Cfg:               appliedTestCfg("proj"),
		MacCwd:            t.TempDir(),
		BundleFingerprint: "old-fp",
	}))
	cache.AddProject("proj")
	cache.SetVMState("proj", VMRunning)

	tr := fakeExecStdinTart(t)

	BundleDriftCatchup(context.Background(), cfg, cache, tr, NewProjectLocks(), &StartStopRegistry{})

	stored, err := ReadStateSnapshot(cfg, "proj")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "new-fp", stored.BundleFingerprint, "catchup must refresh drifted project")
}

// The catch-up's pipe runs under the context it is handed, the one
// carrying the project: a context already ended stops it.
func TestRefreshOneForCatchup_PipesUnderTheGivenContext(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	require.NoError(t, WriteStateSnapshot(cfg, "proj", StateSnapshot{
		Cfg:               appliedTestCfg("proj"),
		MacCwd:            t.TempDir(),
		BundleFingerprint: "old-fp",
	}))
	ctx, cancel := context.WithCancel(daemonlog.WithProject(context.Background(), "proj"))
	cancel()

	err := refreshOneForCatchup(ctx, cfg, cache, fakeExecStdinTart(t), "proj")
	require.ErrorIs(t, err, context.Canceled)
	stored, err := ReadStateSnapshot(cfg, "proj")
	require.NoError(t, err)
	assert.Equal(t, "old-fp", stored.BundleFingerprint)
}

func TestBundleDriftCatchup_SkipsStoppedProject(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})

	require.NoError(t, WriteStateSnapshot(cfg, "proj", StateSnapshot{
		Cfg:               appliedTestCfg("proj"),
		MacCwd:            t.TempDir(),
		BundleFingerprint: "old-fp",
	}))
	cache.AddProject("proj")
	cache.SetVMState("proj", VMStopped)

	// tart binary that would fail if called — proves catchup skipped this project.
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{Exit: 42})

	BundleDriftCatchup(context.Background(), cfg, cache, tr, NewProjectLocks(), &StartStopRegistry{})

	stored, err := ReadStateSnapshot(cfg, "proj")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "old-fp", stored.BundleFingerprint, "stopped project must not be touched")
}

func TestBundleDriftCatchup_SkipsMatchingFingerprint(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "same-fp"})

	require.NoError(t, WriteStateSnapshot(cfg, "proj", StateSnapshot{
		Cfg:               appliedTestCfg("proj"),
		MacCwd:            t.TempDir(),
		BundleFingerprint: "same-fp",
	}))
	cache.AddProject("proj")
	cache.SetVMState("proj", VMRunning)

	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{Exit: 42})

	BundleDriftCatchup(context.Background(), cfg, cache, tr, NewProjectLocks(), &StartStopRegistry{})

	stored, err := ReadStateSnapshot(cfg, "proj")
	require.NoError(t, err)
	assert.Equal(t, "same-fp", stored.BundleFingerprint)
}

// TestBundleDriftCatchup_KillsHungGuestPipe proves the per-project
// timeout kills a wedged guest pipe: the fake tart records that it
// started and then hangs, and the sweep must still return without
// stamping the project. Without the timeout, or if killing the fake did
// not end the call, the sweep never returns and the test fails on go
// test's own timeout.
func TestBundleDriftCatchup_KillsHungGuestPipe(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})

	require.NoError(t, WriteStateSnapshot(cfg, "wedged", StateSnapshot{
		Cfg:               appliedTestCfg("wedged"),
		MacCwd:            t.TempDir(),
		BundleFingerprint: "old-fp",
	}))
	cache.AddProject("wedged")
	cache.SetVMState("wedged", VMRunning)

	// A tart stand-in that hangs, ignoring stdin — models a guest agent
	// that never returns. exec.CommandContext SIGKILLs it on ctx expiry,
	// which unblocks cmd.Run(). It first writes a line to a plain file:
	// cmd.Run returns only after the fake is reaped, so once the sweep
	// is done the file says for good whether the fake ran.
	startedPath := filepath.Join(t.TempDir(), "started")
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{EnvKey: "HOME", EnvPath: startedPath, Hang: true})

	// The deadline starts before exec, so it can kill the fake before
	// the fake has run at all; 5s leaves a wide margin over a warm
	// /bin/sh start (worst measured: under 1s with 12 -race processes in
	// parallel). Too small a value makes the check below fail, not hang.
	prev := bundleCatchupPerProjectTimeout
	bundleCatchupPerProjectTimeout = 5 * time.Second
	t.Cleanup(func() { bundleCatchupPerProjectTimeout = prev })

	BundleDriftCatchup(context.Background(), cfg, cache, tr, NewProjectLocks(), &StartStopRegistry{})

	started, err := os.ReadFile(startedPath)
	if errors.Is(err, os.ErrNotExist) || len(started) == 0 {
		t.Fatal("the sweep finished without the fake tart having started")
	}
	require.NoError(t, err)

	// The wedged project's snapshot must NOT have been stamped —
	// tart never succeeded, so nothing to record.
	stored, err := ReadStateSnapshot(cfg, "wedged")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "old-fp", stored.BundleFingerprint,
		"hung project must not have its fingerprint stamped as refreshed")
}

func TestBundleDriftCatchup_MalformedSnapshotSkipped(t *testing.T) {
	// A project whose state json is corrupt must not block the
	// sweep — log, skip, continue.
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	cache.AddProject("broken")
	cache.SetVMState("broken", VMRunning)

	stateDir := filepath.Join(cfg.RuntimeDir(), "state")
	require.NoError(t, os.MkdirAll(stateDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "broken.json"), []byte("not json"), 0o644))

	tr := fakeExecStdinTart(t)

	require.NotPanics(t, func() {
		BundleDriftCatchup(context.Background(), cfg, cache, tr, NewProjectLocks(), &StartStopRegistry{})
	})
}

// TestBundleDriftCatchup_HoldsProjectLockDuringGuestPipe proves the
// sweep holds the project's lock while it pipes the bundle into the
// guest, so a concurrent reconcile or /refresh-bundle cannot race
// the snapshot read-modify-write. The fake tart signals once it is
// running and then waits for the test's release, so the lock is checked
// at a known point of the sweep however long the bundle build took.
func TestBundleDriftCatchup_HoldsProjectLockDuringGuestPipe(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})

	require.NoError(t, WriteStateSnapshot(cfg, "proj-locked", StateSnapshot{
		Cfg:               appliedTestCfg("proj-locked"),
		MacCwd:            t.TempDir(),
		BundleFingerprint: "old-fp",
	}))
	cache.AddProject("proj-locked")
	cache.SetVMState("proj-locked", VMRunning)

	startedPath, started := openTestFIFO(t, "started")
	releasePath, release := openTestFIFO(t, "release")
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{EnvKey: "HOME", EnvPath: startedPath, DrainStdin: true, WaitPath: releasePath})

	locks := NewProjectLocks()
	done := make(chan struct{})
	go func() {
		BundleDriftCatchup(context.Background(), cfg, cache, tr, locks, &StartStopRegistry{})
		close(done)
	}()
	// Once the fake has started it blocks on the release FIFO, so the
	// sweep cannot finish until the test releases it: whichever of the
	// two events comes first is the only one that can be ready.
	startedLine := make(chan struct{})
	go func() {
		// No require here: it must not run off the test goroutine. If
		// the sweep never runs tart this read never returns (closing the
		// FIFO does not interrupt it on darwin); the test has failed by
		// then.
		if _, err := bufio.NewReader(started).ReadString('\n'); err == nil {
			close(startedLine)
		}
	}()
	select {
	case <-startedLine:
	case <-done:
		t.Fatal("the sweep finished without running tart")
	}

	locks.mu.Lock()
	m, ok := locks.locks["proj-locked"]
	locks.mu.Unlock()
	require.True(t, ok, "the sweep never took proj-locked's lock")
	if m.TryLock() {
		m.Unlock()
		t.Fatal("proj-locked's lock is free while the sweep pipes into the guest")
	}

	_, err := release.WriteString("go\n")
	require.NoError(t, err)
	<-done

	stored, err := ReadStateSnapshot(cfg, "proj-locked")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "new-fp", stored.BundleFingerprint)
}

// A daemon that restarts while a start provisions does not pipe the old
// baseline's bundle into the guest mid-provision: the catch-up skips a
// project with a config-being-applied record, and says so.
func TestBundleDriftCatchup_SkipsAProjectWhoseStartIsProvisioning(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	require.NoError(t, WriteStateSnapshot(cfg, "starting", StateSnapshot{Cfg: appliedTestCfg("starting"), MacCwd: t.TempDir(), BundleFingerprint: "old-fp"}))
	require.NoError(t, WriteApplyingConfig(cfg, "starting", appliedTestCfg("starting")))
	cache.AddProject("starting")
	cache.SetVMState("starting", VMRunning)
	logPath := filepath.Join(t.TempDir(), "tart-log")
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{LogPath: logPath, DrainStdin: true})
	logged := captureLog(t)

	BundleDriftCatchup(context.Background(), cfg, cache, tr, NewProjectLocks(), &StartStopRegistry{})

	_, statErr := os.Stat(logPath)
	assert.True(t, os.IsNotExist(statErr), "nothing is piped into the guest")
	stored, err := ReadStateSnapshot(cfg, "starting")
	require.NoError(t, err)
	assert.Equal(t, "old-fp", stored.BundleFingerprint)
	assert.Contains(t, logged.String(), "starting")
	assert.Contains(t, logged.String(), "in progress or was interrupted")
	assert.Contains(t, logged.String(), "devm start")
}

// The catch-up runs alongside serving, so the daemon can stop partway
// through it. Once its context has ended it refreshes no more projects:
// with two drifted projects and an ended context, neither is touched and
// nothing is logged as a failed refresh.
func TestBundleDriftCatchup_StopsOnceItsContextEnds(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	errs := captureDaemonErrors(t)
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	for _, p := range []string{"one", "two"} {
		require.NoError(t, WriteStateSnapshot(cfg, p, StateSnapshot{
			Cfg:               appliedTestCfg(p),
			MacCwd:            t.TempDir(),
			BundleFingerprint: "old-fp",
		}))
		cache.AddProject(p)
		cache.SetVMState(p, VMRunning)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	BundleDriftCatchup(ctx, cfg, cache, fakeExecStdinTart(t), NewProjectLocks(), &StartStopRegistry{})

	assert.Empty(t, errs.String(), "an ended catch-up logs no failed refresh")
	for _, p := range []string{"one", "two"} {
		stored, err := ReadStateSnapshot(cfg, p)
		require.NoError(t, err)
		require.NotNil(t, stored)
		assert.Equal(t, "old-fp", stored.BundleFingerprint, p)
	}
}

// A daemon stopping mid-refresh is expected, not a failure: the
// interrupted refresh is logged as stopped, at INFO, and the project is
// left unstamped.
func TestBundleDriftCatchup_StoppedMidRefreshIsNotAFailure(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	errs := captureDaemonErrors(t)
	logged := captureLog(t)
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	require.NoError(t, WriteStateSnapshot(cfg, "busy", StateSnapshot{
		Cfg:               appliedTestCfg("busy"),
		MacCwd:            t.TempDir(),
		BundleFingerprint: "old-fp",
	}))
	cache.AddProject("busy")
	cache.SetVMState("busy", VMRunning)
	// A tart stand-in that writes a line to startedPath, then hangs until
	// it is killed: the refresh is under way once the line is there.
	startedPath := filepath.Join(t.TempDir(), "started")
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{EnvKey: "HOME", EnvPath: startedPath, Hang: true})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		BundleDriftCatchup(ctx, cfg, cache, tr, NewProjectLocks(), &StartStopRegistry{})
		close(done)
	}()
	require.Eventually(t, func() bool {
		b, err := os.ReadFile(startedPath)
		return err == nil && len(b) > 0
	}, 10*time.Second, 20*time.Millisecond, "the refresh never reached the guest")

	cancel()
	<-done

	assert.Empty(t, errs.String(), "a refresh stopped with the daemon is no failure")
	assert.Contains(t, logged.String(), "stopped refreshing busy: the daemon is stopping")
	stored, err := ReadStateSnapshot(cfg, "busy")
	require.NoError(t, err)
	assert.Equal(t, "old-fp", stored.BundleFingerprint)
}

// driftedRunning records proj as a running project whose baseline has
// an old bundle fingerprint, against a cache whose current one is
// new-fp, and returns a tart stand-in that logs each call to the
// returned path.
func driftedRunning(t *testing.T, cfg identity.Config, cache *StateCache, proj string) (*tart.Tart, string) {
	t.Helper()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	require.NoError(t, WriteStateSnapshot(cfg, proj, StateSnapshot{
		Cfg:               appliedTestCfg(proj),
		MacCwd:            t.TempDir(),
		BundleFingerprint: "old-fp",
	}))
	cache.AddProject(proj)
	cache.SetVMState(proj, VMRunning)
	logPath := filepath.Join(t.TempDir(), "tart-log")
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{LogPath: logPath, DrainStdin: true})
	return tr, logPath
}

// A start provisions without the project's lock between its steps and
// pipes its own bundle; the catch-up, running alongside, skips a
// project whose start is running rather than piping the old baseline's
// bundle into it.
func TestBundleDriftCatchup_SkipsAProjectWhoseStartIsRunning(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	cache := NewStateCache()
	tr, logPath := driftedRunning(t, cfg, cache, "proj")
	starts := &StartStopRegistry{}
	require.NoError(t, starts.beginStart("proj", func() {}, noRecord))
	logged := captureLog(t)

	BundleDriftCatchup(context.Background(), cfg, cache, tr, NewProjectLocks(), starts)

	_, statErr := os.Stat(logPath)
	assert.True(t, os.IsNotExist(statErr), "nothing is piped into the guest")
	stored, err := ReadStateSnapshot(cfg, "proj")
	require.NoError(t, err)
	assert.Equal(t, "old-fp", stored.BundleFingerprint)
	assert.Contains(t, logged.String(), "skipped proj: a devm start of it is running")
}

// The catch-up decides under the project's lock: what a command holding
// the lock did meanwhile is seen. A project stopped, or already
// refreshed, while the catch-up waited is left alone, with nothing
// piped and nothing logged as a failure.
func TestBundleDriftCatchup_DecidesUnderTheLock(t *testing.T) {
	cases := map[string]func(t *testing.T, cfg identity.Config, cache *StateCache){
		"stopped meanwhile": func(_ *testing.T, _ identity.Config, cache *StateCache) {
			cache.SetVMState("proj", VMStopped)
		},
		"refreshed meanwhile": func(t *testing.T, cfg identity.Config, _ *StateCache) {
			snap, err := ReadStateSnapshot(cfg, "proj")
			require.NoError(t, err)
			snap.BundleFingerprint = "new-fp"
			require.NoError(t, WriteStateSnapshot(cfg, "proj", *snap))
		},
	}
	for name, meanwhile := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			errs := captureDaemonErrors(t)
			cfg := identity.Prod
			cache := NewStateCache()
			tr, logPath := driftedRunning(t, cfg, cache, "proj")
			locks := NewProjectLocks()
			release := locks.Lock("proj")
			done := make(chan struct{})
			go func() {
				BundleDriftCatchup(context.Background(), cfg, cache, tr, locks, &StartStopRegistry{})
				close(done)
			}()
			require.Eventually(t, func() bool { return locks.entry("proj").waiting.Load() > 0 },
				10*time.Second, time.Millisecond, "the catch-up never waited for the lock")

			meanwhile(t, cfg, cache)
			release()
			<-done

			_, statErr := os.Stat(logPath)
			assert.True(t, os.IsNotExist(statErr), "nothing is piped into the guest")
			assert.Empty(t, errs.String())
		})
	}
}

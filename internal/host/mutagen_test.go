package host

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/procid"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testMutagenCfg returns an identity.Config pointed at a scratch HOME so
// RuntimeDir()-derived paths never touch the real ~/Library.
func testMutagenCfg(t *testing.T) identity.Config {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	return identity.Config{Name: "devm-test-mutagen"}
}

// spawnFakeAliveProcess starts a real, short-lived child process and
// returns its PID — supervisor.Status/Stop only check that the adopted
// process still runs and signal it, they don't care what the process is.
// Cleaned up via t.Cleanup regardless of whether the test itself stops it.
func spawnFakeAliveProcess(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())
	pid := cmd.Process.Pid
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		select {
		case <-done:
		default:
			_ = syscall.Kill(pid, syscall.SIGKILL)
			<-done
		}
	})
	return pid
}

func stubMutagenSpawnSeams(t *testing.T) (ensureCalled *bool, startCalled *bool) {
	t.Helper()
	origEnsure := mutagenEnsureFn
	origStart := mutagenDaemonStartFn
	t.Cleanup(func() {
		mutagenEnsureFn = origEnsure
		mutagenDaemonStartFn = origStart
	})
	ensureCalled = new(bool)
	startCalled = new(bool)
	mutagenEnsureFn = func(string) (string, error) {
		*ensureCalled = true
		return "/fake/bin/mutagen", nil
	}
	mutagenDaemonStartFn = func(*mutagen.CLI, mutagen.StartFn) (int, error) {
		*startCalled = true
		// supervisor.Status verifies the adopted process runs, so the
		// fake spawn must return a PID that's actually alive — the test
		// process's own PID is harmless to probe that way (the lookup
		// sends no signal).
		return os.Getpid(), nil
	}
	return ensureCalled, startCalled
}

func TestSpawnMutagen_CreatesDataDirAndSpawns(t *testing.T) {
	cfg := testMutagenCfg(t)
	sup := supervisor.New()

	origEnsure := mutagenEnsureFn
	origStart := mutagenDaemonStartFn
	t.Cleanup(func() {
		mutagenEnsureFn = origEnsure
		mutagenDaemonStartFn = origStart
	})

	var ensureCalledWith string
	mutagenEnsureFn = func(runtimeDir string) (string, error) {
		ensureCalledWith = runtimeDir
		return "/fake/bin/mutagen", nil
	}
	var startCalledWith *mutagen.CLI
	mutagenDaemonStartFn = func(cli *mutagen.CLI, _ mutagen.StartFn) (int, error) {
		startCalledWith = cli
		return os.Getpid(), nil
	}

	cache := NewStateCache()
	err := SpawnMutagen(context.Background(), cfg, sup, cache)
	require.NoError(t, err)

	assert.Equal(t, cfg.RuntimeDir(), ensureCalledWith)
	require.NotNil(t, startCalledWith)
	assert.Equal(t, "/fake/bin/mutagen", startCalledWith.Binary)

	info, err := os.Stat(mutagenDataDir(cfg))
	require.NoError(t, err)
	assert.True(t, info.IsDir())

	st := sup.Status(supervisor.Key{Role: supervisor.RoleMutagen})
	assert.True(t, st.Present)
	assert.Equal(t, os.Getpid(), st.PID)

	assert.Equal(t, os.Getpid(), cache.Global().MutagenDaemonPID, "cache must reflect the freshly spawned daemon's pid")
}

func TestSpawnMutagen_SetsMutagenDataDirectoryEnv(t *testing.T) {
	cfg := testMutagenCfg(t)
	sup := supervisor.New()

	origEnsure := mutagenEnsureFn
	origStart := mutagenDaemonStartFn
	t.Cleanup(func() {
		mutagenEnsureFn = origEnsure
		mutagenDaemonStartFn = origStart
	})

	mutagenEnsureFn = func(string) (string, error) { return "/fake/bin/mutagen", nil }
	var startCalledWith *mutagen.CLI
	mutagenDaemonStartFn = func(cli *mutagen.CLI, _ mutagen.StartFn) (int, error) {
		startCalledWith = cli
		return 1, nil
	}

	require.NoError(t, SpawnMutagen(context.Background(), cfg, sup, nil))

	require.NotNil(t, startCalledWith)
	assert.Equal(t, mutagenDataDir(cfg), startCalledWith.DataDir)
}

func TestSpawnMutagen_SetsMUTAGEN_SSH_PATHEnv(t *testing.T) {
	cfg := testMutagenCfg(t)
	sup := supervisor.New()

	origEnsure := mutagenEnsureFn
	origStart := mutagenDaemonStartFn
	t.Cleanup(func() {
		mutagenEnsureFn = origEnsure
		mutagenDaemonStartFn = origStart
	})

	mutagenEnsureFn = func(string) (string, error) { return "/fake/bin/mutagen", nil }
	var startCalledWith *mutagen.CLI
	mutagenDaemonStartFn = func(cli *mutagen.CLI, _ mutagen.StartFn) (int, error) {
		startCalledWith = cli
		return 1, nil
	}

	require.NoError(t, SpawnMutagen(context.Background(), cfg, sup, nil))

	require.NotNil(t, startCalledWith)
	assert.Contains(t, startCalledWith.ExtraEnv, "MUTAGEN_SSH_PATH="+MutagenSSHDir(cfg))
}

// AdoptMutagenDaemon always stops and respawns any existing mutagen
// daemon on devm daemon start, regardless of binary sha. Mutagen
// sessions live in DataDir and are resumed automatically on the fresh
// daemon; this guarantees the daemon inherits the current build's env
// (notably MUTAGEN_SSH_PATH → the tart-mutagen-ssh shim). Adopt-in-place
// was silently pinning a stale env from a previous devm build.
func TestAdoptMutagenDaemon_ExistingAlive_StopsAndRespawns(t *testing.T) {
	cfg := testMutagenCfg(t)
	sup := supervisor.New()
	pid := spawnFakeAliveProcess(t)

	origLock := mutagenLockPID
	origSha := mutagenBinarySha
	t.Cleanup(func() {
		mutagenLockPID = origLock
		mutagenBinarySha = origSha
	})
	mutagenLockPID = func(string) (int, error) { return pid, nil }
	mutagenBinarySha = func(identity.Config) (string, error) { return mutagen.EmbeddedSha256(), nil }

	ensureCalled, startCalled := stubMutagenSpawnSeams(t)

	err := AdoptMutagenDaemon(context.Background(), cfg, sup, nil)
	require.NoError(t, err)
	assert.True(t, *ensureCalled, "existing daemon must be replaced")
	assert.True(t, *startCalled, "existing daemon must be replaced")
}

func TestAdoptMutagenDaemon_ExistingAliveShaMismatches_StopsAndRespawns(t *testing.T) {
	cfg := testMutagenCfg(t)
	sup := supervisor.New()
	pid := spawnFakeAliveProcess(t)

	origLock := mutagenLockPID
	origSha := mutagenBinarySha
	t.Cleanup(func() {
		mutagenLockPID = origLock
		mutagenBinarySha = origSha
	})
	mutagenLockPID = func(string) (int, error) { return pid, nil }
	mutagenBinarySha = func(identity.Config) (string, error) { return "stale-sha-does-not-match", nil }

	ensureCalled, startCalled := stubMutagenSpawnSeams(t)

	err := AdoptMutagenDaemon(context.Background(), cfg, sup, nil)
	require.NoError(t, err)
	assert.True(t, *ensureCalled, "sha mismatch must respawn")
	assert.True(t, *startCalled, "sha mismatch must respawn")

	// The stale process must have actually been signaled dead.
	assert.Eventually(t, func() bool {
		return syscall.Kill(pid, 0) != nil
	}, 2*time.Second, 20*time.Millisecond, "stale daemon pid must be stopped")

	st := sup.Status(supervisor.Key{Role: supervisor.RoleMutagen})
	assert.True(t, st.Present)
	assert.Equal(t, os.Getpid(), st.PID, "must be adopted under the freshly-spawned pid")
}

func TestAdoptMutagenDaemon_NoneAlive_Spawns(t *testing.T) {
	cfg := testMutagenCfg(t)
	sup := supervisor.New()

	origLock := mutagenLockPID
	t.Cleanup(func() { mutagenLockPID = origLock })
	mutagenLockPID = func(string) (int, error) { return 0, nil }

	ensureCalled, startCalled := stubMutagenSpawnSeams(t)

	cache := NewStateCache()
	err := AdoptMutagenDaemon(context.Background(), cfg, sup, cache)
	require.NoError(t, err)
	assert.True(t, *ensureCalled)
	assert.True(t, *startCalled)
	assert.Equal(t, os.Getpid(), cache.Global().MutagenDaemonPID, "cache must reflect the daemon spawned during adoption")

	st := sup.Status(supervisor.Key{Role: supervisor.RoleMutagen})
	assert.True(t, st.Present)
	assert.Equal(t, os.Getpid(), st.PID)
}

func TestStopMutagen_CallsSupervisorStop(t *testing.T) {
	sup := supervisor.New()
	pid := spawnFakeAliveProcess(t)
	require.NoError(t, sup.Adopt(supervisor.Key{Role: supervisor.RoleMutagen}, heldProcess(t, pid)))

	require.NoError(t, StopMutagen(sup))

	st := sup.Status(supervisor.Key{Role: supervisor.RoleMutagen})
	assert.False(t, st.Present)
}

// heldProcess is the process holding pid, which the test knows is held.
func heldProcess(t *testing.T, pid int) procid.Process {
	t.Helper()
	p, err := procid.Lookup(pid)
	require.NoError(t, err)
	return p
}

// exitedPID is the PID of a process that has exited and been reaped.
func exitedPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	require.NoError(t, cmd.Run())
	return cmd.Process.Pid
}

// A mutagen daemon lsof found that exits before it is adopted leaves
// nothing to stop: AdoptMutagenDaemon starts a daemon at once rather than
// failing on the stop.
func TestAdoptMutagenDaemon_ExistingExitedBeforeAdopt_Spawns(t *testing.T) {
	cfg := testMutagenCfg(t)
	sup := supervisor.New()
	pid := exitedPID(t)

	origLock := mutagenLockPID
	t.Cleanup(func() { mutagenLockPID = origLock })
	mutagenLockPID = func(string) (int, error) { return pid, nil }
	_, startCalled := stubMutagenSpawnSeams(t)

	require.NoError(t, AdoptMutagenDaemon(context.Background(), cfg, sup, nil))
	assert.True(t, *startCalled, "a daemon must be started in place of the one that exited")
	assert.Equal(t, os.Getpid(), sup.Status(supervisor.Key{Role: supervisor.RoleMutagen}).PID)
}

// A daemon that exits right after it is started is a failed start.
func TestSpawnMutagen_ADaemonThatExitsAtOnceIsAFailedStart(t *testing.T) {
	cfg := testMutagenCfg(t)
	sup := supervisor.New()
	pid := exitedPID(t)
	_, _ = stubMutagenSpawnSeams(t)
	mutagenDaemonStartFn = func(*mutagen.CLI, mutagen.StartFn) (int, error) { return pid, nil }

	err := SpawnMutagen(context.Background(), cfg, sup, nil)
	assert.ErrorIs(t, err, procid.ErrGone)
	assert.False(t, sup.Status(supervisor.Key{Role: supervisor.RoleMutagen}).Present)
}

// Only lsof's exit 0 (a holder) and exit 1 (none) say anything about
// the lock; any other exit, a signal's -1 included, is an error.
func TestMutagenLockPID_OnlyExitZeroAndOneAreAnswers(t *testing.T) {
	for name, tc := range map[string]struct {
		code    int
		stdout  string
		wantPID int
		wantErr string
	}{
		"holder":    {code: 0, stdout: "4242\n", wantPID: 4242},
		"no holder": {code: 1},
		"failed":    {code: 2, wantErr: "exit 2: lsof broke"},
		"signalled": {code: -1, wantErr: "exit -1: lsof broke"},
	} {
		t.Run(name, func(t *testing.T) {
			orig := mutagenLockExec
			t.Cleanup(func() { mutagenLockExec = orig })
			mutagenLockExec = func(_ context.Context, bin string, _ []string, _ []string) (string, string, int, error) {
				assert.Equal(t, "lsof", bin)
				return tc.stdout, "lsof broke\n", tc.code, nil
			}

			pid, err := mutagenLockPID("/data")
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				assert.Zero(t, pid)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantPID, pid)
		})
	}
}

// Uninstall stops the daemon before deleting its data dir; an lsof
// that says nothing about the holder stops it.
func TestStopMutagenDaemonByLock_FailsWhenLsofIsKilled(t *testing.T) {
	cfg := testMutagenCfg(t)
	orig := mutagenLockExec
	t.Cleanup(func() { mutagenLockExec = orig })
	mutagenLockExec = func(context.Context, string, []string, []string) (string, string, int, error) {
		return "", "", -1, nil
	}

	err := StopMutagenDaemonByLock(cfg)
	assert.ErrorContains(t, err, "mutagen: find daemon: lsof ")
	assert.ErrorContains(t, err, "exit -1")
}

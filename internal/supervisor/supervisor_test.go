package supervisor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/logstore"
	"github.com/mdubb86/devm/internal/procid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.viam.com/utils/pexec"
)

func TestBackoff_StartsAtBase(t *testing.T) {
	b := newBackoff(100*time.Millisecond, 1*time.Second)
	assert.Equal(t, 100*time.Millisecond, b.next())
}

func TestBackoff_DoublesOnRepeatedCrashes(t *testing.T) {
	b := newBackoff(100*time.Millisecond, 1*time.Second)
	b.next()
	assert.Equal(t, 200*time.Millisecond, b.next(), "second crash should double the delay")
}

func TestBackoff_ResetsAfterStablePeriod(t *testing.T) {
	b := newBackoff(50*time.Millisecond, 5*time.Second)
	b.next()
	b.delay = 2 * time.Second                       // simulate already-elevated
	b.lastStart = time.Now().Add(-31 * time.Second) // simulate stable >30s ago
	assert.Equal(t, 50*time.Millisecond, b.next(), "stable period >30s should reset backoff to base")
}

func TestBackoff_RespectsCap(t *testing.T) {
	b := newBackoff(100*time.Millisecond, 200*time.Millisecond)
	b.next() // 100ms
	b.next() // 200ms (cap)
	assert.Equal(t, 200*time.Millisecond, b.next(), "delay must not exceed cap")
}

func TestKey_String(t *testing.T) {
	assert.Equal(t, "acme/vm", Key{ProjectID: "acme", Role: RoleVM}.String())
	assert.Equal(t, "acme/proxy", Key{ProjectID: "acme", Role: RoleProxy}.String())
}

func TestEnvMap_EmptyForwardsDaemonEnv(t *testing.T) {
	// Contract: when cmd.Env is empty/nil, envMap forwards the
	// daemon's own environment so spawned children inherit it.
	// pexec builds the child's env solely from this map (no
	// implicit parent inheritance), so returning nil here would
	// give the child an empty environment — discovered in the
	// 2026-06-27 smoke test when `tart run` was given no $HOME
	// or $PATH and silently failed.
	t.Setenv("DEVM_SUPERVISOR_TEST_MARKER", "present")
	m := envMap(nil)
	assert.Equal(t, "present", m["DEVM_SUPERVISOR_TEST_MARKER"],
		"daemon env not forwarded when cmd.Env is nil")

	m = envMap([]string{})
	assert.Equal(t, "present", m["DEVM_SUPERVISOR_TEST_MARKER"],
		"daemon env not forwarded when cmd.Env is empty")
}

func TestEnvMap_Parses(t *testing.T) {
	m := envMap([]string{"FOO=bar", "BAZ=qux=quux"})
	assert.Equal(t, "bar", m["FOO"])
	assert.Equal(t, "qux=quux", m["BAZ"], "value with = should be preserved")
}

func TestArgsAfterPath_Empty(t *testing.T) {
	assert.Nil(t, argsAfterPath(nil))
	assert.Nil(t, argsAfterPath([]string{}))
}

func TestArgsAfterPath_StripsFirst(t *testing.T) {
	result := argsAfterPath([]string{"/usr/bin/tart", "run", "--no-graphics", "myvm"})
	assert.Equal(t, []string{"run", "--no-graphics", "myvm"}, result)
}

// TestSupervisor_SpawnActuallyRunsChild would have caught the
// 2026-06-27 bug where pexec.ProcessManager.AddProcessFromConfig
// silently registered children without starting them because
// pm.started was false until Start() was called.
func TestSupervisor_SpawnActuallyRunsChild(t *testing.T) {
	tmp := t.TempDir()
	marker := tmp + "/spawned"

	s := New()
	defer func() {
		_ = s.pm.Stop()
	}()

	k := Key{ProjectID: "test", Role: RoleVM}
	// The child stays up: one that exits before Spawn looks it up fails
	// Spawn.
	cmd := exec.Command("sh", "-c", "echo running > "+marker+"; exec sleep 30")
	require.NoError(t, s.Spawn(context.Background(), k, cmd, nil, discardOut()))

	deadline := time.Now().Add(eventTimeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("child never ran; marker %s not created", marker)
}

// TestSupervisor_AdoptedStatusAndStop spawns a real long-running
// child outside the supervisor's lifecycle, registers it via Adopt,
// and verifies Status + Stop work the same as for managed entries.
// This is the post-daemon-restart adoption path that lets us re-
// attach to iron-proxy processes the prior daemon left running.
func TestSupervisor_AdoptedStatusAndStop(t *testing.T) {
	s := New()
	defer func() { _ = s.pm.Stop() }()

	// Start a sleep we can later SIGTERM. We do this *outside* the
	// supervisor — that's the whole point of adoption.
	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())
	pid := cmd.Process.Pid
	exitCh := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		exitCh <- cmd.Wait()
		close(done)
	}()
	defer func() {
		select {
		case <-done:
		default:
			_ = syscall.Kill(pid, syscall.SIGKILL)
			<-done
		}
	}()

	k := Key{ProjectID: "adopted-proj", Role: RoleProxy}

	state := s.Status(k)
	assert.False(t, state.Present, "unknown key should not be present pre-Adopt")

	require.NoError(t, s.Adopt(k, lookup(t, pid)))

	state = s.Status(k)
	assert.True(t, state.Present)
	assert.True(t, state.Running)
	assert.Equal(t, pid, state.PID)

	require.NoError(t, s.Stop(context.Background(), k))

	// After Stop returns, the adopted process must ALREADY be gone —
	// not "will be gone soon." Regression: apply-iron-proxy immediately
	// rebinds the process's ports; a not-yet-dead process holds them
	// and rebind fails with EADDRINUSE. Verified by kill(pid, 0)
	// returning ESRCH (no such process).
	err := syscall.Kill(pid, 0)
	assert.ErrorIs(t, err, syscall.ESRCH,
		"expected pid %d to be gone by the time Stop returned, got err=%v", pid, err)

	// Confirm SIGTERM landed: child exits and reports signal=SIGTERM.
	select {
	case err := <-exitCh:
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr)
		ws := exitErr.Sys().(syscall.WaitStatus)
		assert.True(t, ws.Signaled())
		assert.Equal(t, syscall.SIGTERM, ws.Signal())
	case <-time.After(eventTimeout):
		t.Fatal("adopted child did not exit after Stop")
	}

	state = s.Status(k)
	assert.False(t, state.Present, "adopted entry should be reaped after Stop")
}

// TestSupervisor_AdoptedDeadPIDReaped verifies that Status detects
// when an adopted process has died (e.g., crashed externally) and
// reaps the entry instead of forever claiming it's running.
func TestSupervisor_AdoptedDeadPIDReaped(t *testing.T) {
	s := New()

	// Adopt a live process, then kill and reap it.
	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())
	k := Key{ProjectID: "ghost", Role: RoleProxy}
	require.NoError(t, s.Adopt(k, lookup(t, cmd.Process.Pid)))
	require.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait()

	state := s.Status(k)
	assert.False(t, state.Present, "dead adopted PID should be reaped on Status probe")
}

// TestSupervisor_StopUnknownReturnsErrNotFound makes sure the
// adopted-first path doesn't shadow the original error contract.
func TestSupervisor_StopUnknownReturnsErrNotFound(t *testing.T) {
	s := New()

	err := s.Stop(context.Background(), Key{ProjectID: "nope", Role: RoleProxy})
	assert.ErrorIs(t, err, ErrNotFound)
}

// TestDisableRestart_PreventsRespawnOnUnexpectedExit spawns a child
// that records its start into a counter file then exits non-zero —
// exactly the shape that would normally trigger the supervisor's
// backoff-respawn. Calling DisableRestart before the exit must prevent
// any respawn: the counter file should still show exactly one start
// once the supervisor has closed the spawn's output, which it does
// only when it will not run it again.
func TestDisableRestart_PreventsRespawnOnUnexpectedExit(t *testing.T) {
	tmp := t.TempDir()
	counter, crash := tmp+"/starts", tmp+"/crash"

	s := New()
	defer func() { _ = s.pm.Stop() }()

	k := Key{ProjectID: "flaky", Role: RoleVM}
	cmd := exec.Command("sh", "-c", "echo start >> "+counter+"; "+untilExists(crash)+"; exit 1")
	out := &recordingOut{}
	require.NoError(t, s.Spawn(context.Background(), k, cmd, nil, out))

	s.DisableRestart(k)
	create(t, crash)
	closedOnce(t, out)

	b, err := os.ReadFile(counter)
	require.NoError(t, err)
	starts := strings.Count(string(b), "start")
	assert.Equal(t, 1, starts, "DisableRestart'd process must not be respawned on unexpected exit")

	// The entry is still registered (DisableRestart doesn't touch the
	// registry) — Status should report it present but no longer running.
	state := s.Status(k)
	assert.True(t, state.Present, "DisableRestart must not remove the registry entry")
	assert.False(t, state.Running, "process should have exited and not been respawned")
}

// TestSpawn_OnUnexpectedExitFiresOnCrash spawns a child that exits
// non-zero on its own (a real crash) and asserts the onUnexpectedExit
// hook passed to Spawn fires — the mechanism the host's cache-write
// callbacks (RoleVM/RoleProxy) depend on to learn a supervised process
// died without waiting for the next watchdog tick.
func TestSpawn_OnUnexpectedExitFiresOnCrash(t *testing.T) {
	s := New()
	defer func() { _ = s.pm.Stop() }()

	var fired atomic.Bool
	k := Key{ProjectID: "crashy", Role: RoleVM}
	crash := filepath.Join(t.TempDir(), "crash")
	cmd := exec.Command("sh", "-c", untilExists(crash)+"; exit 1")
	require.NoError(t, s.Spawn(context.Background(), k, cmd, func() bool { fired.Store(true); return true }, discardOut()))
	create(t, crash)

	deadline := time.Now().Add(eventTimeout)
	for time.Now().Before(deadline) {
		if fired.Load() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("onUnexpectedExit hook never fired after child crashed")
}

// An exit handler that answers no restart ends the process for good:
// it is not run again, the supervisor no longer counts it as one it
// restarts, and it stays held, down, until it is stopped.
func TestSpawn_AnExitHandlerCanDeclineTheRestart(t *testing.T) {
	tmp := t.TempDir()
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "declined", Role: RoleProxy}
	counter, exit := filepath.Join(tmp, "starts"), filepath.Join(tmp, "exit")
	var asked atomic.Int32
	require.NoError(t, s.Spawn(context.Background(), k,
		exec.Command("sh", "-c", "echo start >> "+counter+"; "+untilExists(exit)+"; exit 0"),
		func() bool { asked.Add(1); return false }, discardOut()))
	create(t, exit)

	// The watcher concludes the run with no restart: it is no longer one
	// the supervisor restarts.
	require.Eventually(t, func() bool { return !s.RestartsOnExit(k) }, eventTimeout, 10*time.Millisecond)
	assert.Equal(t, int32(1), asked.Load())
	b, err := os.ReadFile(counter)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(b), "start"), "the process was run again after its exit handler declined")
	st := s.Status(k)
	assert.True(t, st.Present)
	assert.False(t, st.Running)
	require.NoError(t, s.Stop(context.Background(), k))
}

// An exit handler that answers restart leaves today's behavior: the
// process is run again after the backoff.
func TestSpawn_AnExitHandlerThatAsksForARestartGetsOne(t *testing.T) {
	tmp := t.TempDir()
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "restarted", Role: RoleProxy}
	counter, exit := filepath.Join(tmp, "starts"), filepath.Join(tmp, "exit")
	require.NoError(t, s.Spawn(context.Background(), k,
		exec.Command("sh", "-c", "echo start >> "+counter+"; "+untilExists(exit)+"; exit 0"),
		func() bool { return true }, discardOut()))
	create(t, exit)
	require.Eventually(t, func() bool {
		b, _ := os.ReadFile(counter)
		return strings.Count(string(b), "start") >= 2
	}, eventTimeout, 50*time.Millisecond, "the process was not run again")
	require.NoError(t, s.Stop(context.Background(), k))
}

// TestSpawn_OnUnexpectedExitSkippedAfterDisableRestart confirms the
// hook does NOT fire for an expected exit — DisableRestart is called
// before the child exits, mirroring stopVM's graceful-poweroff path
// in vm.go, which must not have its cache-write callback mistake a
// clean shutdown for a crash.
func TestSpawn_OnUnexpectedExitSkippedAfterDisableRestart(t *testing.T) {
	s := New()
	defer func() { _ = s.pm.Stop() }()

	var fired atomic.Bool
	k := Key{ProjectID: "graceful", Role: RoleVM}
	exit := filepath.Join(t.TempDir(), "exit")
	cmd := exec.Command("sh", "-c", untilExists(exit)+"; exit 0")
	out := &recordingOut{}
	require.NoError(t, s.Spawn(context.Background(), k, cmd, func() bool { fired.Store(true); return true }, out))

	s.DisableRestart(k)
	create(t, exit)
	// The output is closed only once the exit's handling is over.
	closedOnce(t, out)
	assert.False(t, fired.Load(), "onUnexpectedExit hook must not fire for a DisableRestart'd expected exit")
}

// TestDisableRestart_UnknownKey_Noop confirms DisableRestart is safe to
// call on a key that was never Spawned — no panic, no effect.
func TestDisableRestart_UnknownKey_Noop(t *testing.T) {
	s := New()

	assert.NotPanics(t, func() {
		s.DisableRestart(Key{ProjectID: "nope", Role: RoleVM})
	})
}

// TestSupervisor_ChildInheritsDaemonEnv would have caught the
// 2026-06-27 bug where envMap(nil) returned nil → pexec gave the
// child an empty env → `tart run` (and any other child) couldn't
// find $HOME, $PATH, etc., and silently exited.
func TestSupervisor_ChildInheritsDaemonEnv(t *testing.T) {
	tmp := t.TempDir()
	out := tmp + "/env-marker"

	t.Setenv("DEVM_SPAWN_TEST_MARKER", "inherited")

	s := New()
	defer func() {
		_ = s.pm.Stop()
	}()

	k := Key{ProjectID: "envtest", Role: RoleVM}
	cmd := exec.Command("sh", "-c", "echo $DEVM_SPAWN_TEST_MARKER > "+out+"; exec sleep 30")
	require.NoError(t, s.Spawn(context.Background(), k, cmd, nil, discardOut()))

	deadline := time.Now().Add(eventTimeout)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(out); err == nil {
			assert.Equal(t, "inherited", strings.TrimSpace(string(b)),
				"child did not see daemon env var")
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("child never wrote env marker")
}

// TestSupervisor_AdoptedStop_SIGKILLEscalation pins the second half of
// the adopted-Stop contract: a child that ignores SIGTERM must be
// SIGKILL'd after the grace window. iron-proxy's tokio shutdown can
// take up to 10s but this test uses `trap "" TERM` to hard-ignore so
// the escalation path is what actually kills it.
func TestSupervisor_AdoptedStop_SIGKILLEscalation(t *testing.T) {
	tmp := t.TempDir()
	s := New()
	defer func() { _ = s.pm.Stop() }()

	// sh -c 'trap "" TERM; touch <marker>; sleep 30' — child ignores
	// SIGTERM, so only SIGKILL escalation can end it. The marker file
	// is polled below before signaling: without it, SIGTERM can race
	// the shell's own trap installation and kill the process before
	// the trap takes effect, making the test flaky.
	marker := tmp + "/trap-installed"
	cmd := exec.Command("sh", "-c", `trap "" TERM; touch `+marker+`; sleep 30`)
	require.NoError(t, cmd.Start())
	pid := cmd.Process.Pid
	exitCh := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		exitCh <- cmd.Wait()
		close(done)
	}()
	defer func() {
		select {
		case <-done:
		default:
			_ = syscall.Kill(pid, syscall.SIGKILL)
			<-done
		}
	}()

	deadline := time.Now().Add(eventTimeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	require.FileExists(t, marker, "trap was never installed by the child")

	k := Key{ProjectID: "ignores-sigterm", Role: RoleProxy}
	require.NoError(t, s.Adopt(k, lookup(t, pid)))

	start := time.Now()
	require.NoError(t, s.Stop(context.Background(), k))
	elapsed := time.Since(start)

	// Stop must have waited the full adoptedStopGrace before SIGKILL,
	// so total elapsed is at least adoptedStopGrace. The SIGKILL then
	// ends it: a stop that waited out the grace a second time would
	// take twice it.
	assert.GreaterOrEqual(t, elapsed, adoptedStopGrace,
		"Stop returned in %v, expected at least %v (grace not honored)", elapsed, adoptedStopGrace)
	assert.Less(t, elapsed, 2*adoptedStopGrace,
		"Stop took %v, expected less than %v (escalation not firing)", elapsed, 2*adoptedStopGrace)

	// Process must be gone right after Stop returns.
	err := syscall.Kill(pid, 0)
	assert.ErrorIs(t, err, syscall.ESRCH,
		"expected pid %d to be gone after SIGKILL escalation, got err=%v", pid, err)

	// Confirm the child was killed by SIGKILL specifically.
	select {
	case err := <-exitCh:
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr)
		ws := exitErr.Sys().(syscall.WaitStatus)
		assert.True(t, ws.Signaled())
		assert.Equal(t, syscall.SIGKILL, ws.Signal(),
			"expected SIGKILL signal, got %v", ws.Signal())
	case <-time.After(eventTimeout):
		t.Fatal("SIGKILL'd child did not reach exit within observation window")
	}
}

// TestWaitProcessGone pins the helper's contract: returns true when the
// process no longer holds its PID within the timeout; false when it
// outlives the timeout. Uses `sleep` killed and reaped, and `sleep`
// left running, as the two directions.
func TestWaitProcessGone_ProcessAlreadyGone(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())
	p, err := procid.Lookup(cmd.Process.Pid)
	require.NoError(t, err)
	require.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait() // reaped

	// Already gone — should return true without waiting out the timeout.
	start := time.Now()
	got, err := waitProcessGone(p, eventTimeout)
	require.NoError(t, err)
	elapsed := time.Since(start)

	assert.True(t, got, "waitProcessGone should return true for a reaped PID")
	assert.Less(t, elapsed, eventTimeout, "waited out the timeout, took %v", elapsed)
}

func TestWaitProcessGone_ProcessOutlivesTimeout(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())
	pid := cmd.Process.Pid
	defer func() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		_, _ = cmd.Process.Wait()
	}()

	p, err := procid.Lookup(pid)
	require.NoError(t, err)

	// Sleep is alive; short timeout — should return false after ~200ms,
	// long before the sleep's 30s are up.
	start := time.Now()
	got, err := waitProcessGone(p, 200*time.Millisecond)
	require.NoError(t, err)
	elapsed := time.Since(start)

	assert.False(t, got, "waitProcessGone should return false for a live PID that outlives the timeout")
	assert.GreaterOrEqual(t, elapsed, 200*time.Millisecond, "should wait the full timeout, took %v", elapsed)
	assert.Less(t, elapsed, eventTimeout, "waited for the process, not the timeout, took %v", elapsed)
}

// RestartsOnExit is true for a process this supervisor spawned and will
// run again when it exits, also while it is down between runs; false
// once its restart is disabled or it is stopped, for an adopted
// process, and for an unknown key.
func TestRestartsOnExit(t *testing.T) {
	s := New()
	defer func() { _ = s.pm.Stop() }()

	k := Key{ProjectID: "p", Role: RoleVM}
	assert.False(t, s.RestartsOnExit(k), "unknown key")

	backoff := HoldRestartBackoffsForTest(t)
	crash := filepath.Join(t.TempDir(), "crash")
	require.NoError(t, s.Spawn(context.Background(), k, exec.Command("sh", "-c", untilExists(crash)+"; exit 1"), nil, discardOut()))
	assert.True(t, s.RestartsOnExit(k))
	create(t, crash)
	backoff.WaitEntered(t)
	assert.True(t, s.RestartsOnExit(k), "down between runs, it will run again")

	s.DisableRestart(k)
	assert.False(t, s.RestartsOnExit(k))

	k2 := Key{ProjectID: "q", Role: RoleVM}
	require.NoError(t, s.Spawn(context.Background(), k2, exec.Command("sleep", "30"), nil, discardOut()))
	require.NoError(t, s.Stop(context.Background(), k2))
	assert.False(t, s.RestartsOnExit(k2), "stopped")

	k3 := Key{ProjectID: "r", Role: RoleVM}
	adopted := exec.Command("sleep", "30")
	require.NoError(t, adopted.Start())
	defer func() { _ = adopted.Process.Kill(); _ = adopted.Wait() }()
	require.NoError(t, s.Adopt(k3, lookup(t, adopted.Process.Pid)))
	assert.False(t, s.RestartsOnExit(k3), "adopted: nothing restarts it")
}

// When the supervisor's restart fails to start (here, the binary is
// gone), the entry stays but nothing runs it again. RestartsOnExit
// turns false once it does, so a caller waiting on a respawn knows none
// is coming.
func TestRestartsOnExit_FalseOnceARestartFails(t *testing.T) {
	tmp := t.TempDir()
	script := filepath.Join(tmp, "crash")
	// The first run crashes only once the test says so: one that exits
	// before Spawn records it fails Spawn instead.
	crash := filepath.Join(tmp, "go")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nwhile [ ! -e \""+crash+"\" ]; do sleep 0.01; done\nexit 1\n"), 0o755))
	s := New()
	defer func() { _ = s.pm.Stop() }()

	k := Key{ProjectID: "p", Role: RoleVM}
	require.NoError(t, s.Spawn(context.Background(), k, exec.Command(script), nil, discardOut()))
	require.NoError(t, os.Remove(script))
	assert.True(t, s.RestartsOnExit(k))
	require.NoError(t, os.WriteFile(crash, nil, 0o600))
	require.Eventually(t, func() bool { return !s.RestartsOnExit(k) }, eventTimeout, 50*time.Millisecond,
		"a failed restart must clear RestartsOnExit")
}

// A process run again after a crash, and running since, is still one
// the supervisor restarts: RestartsOnExit stays true while it is down
// between runs and after the restart. RestartsOnExit is read all along,
// so a -race run checks that the read does not race the restart.
func TestRestartsOnExit_TrueAcrossASuccessfulRestart(t *testing.T) {
	tmp := t.TempDir()
	first, second, crash := filepath.Join(tmp, "first"), filepath.Join(tmp, "second"), filepath.Join(tmp, "crash")
	s := New()
	defer func() { _ = s.pm.Stop() }()

	// Exits the first time, once the test says so, then stays up.
	k := Key{ProjectID: "p", Role: RoleVM}
	cmd := exec.Command("sh", "-c", "if [ -e "+first+" ]; then touch "+second+"; exec sleep 30; fi; touch "+first+"; "+untilExists(crash)+"; exit 1")
	require.NoError(t, s.Spawn(context.Background(), k, cmd, nil, discardOut()))
	create(t, crash)

	falseSeen := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, err := os.Stat(second); err == nil {
				return
			}
			if !s.RestartsOnExit(k) {
				select {
				case falseSeen <- struct{}{}:
				default:
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	select {
	case <-done:
	case <-time.After(eventTimeout):
		t.Fatal("the process was not run again")
	}
	assert.Empty(t, falseSeen, "RestartsOnExit read false during a restart that succeeded")
	assert.Never(t, func() bool { return !s.RestartsOnExit(k) }, time.Second, 50*time.Millisecond,
		"the supervisor still restarts a process it ran again")
}

// pexec's UnixPid reads its process's command without pexec's lock, and
// pexec's own restart rewrites that command, so the supervisor never
// lets pexec restart a process: it starts a fresh managed process for
// each run, and a process's command, and so its PID, never changes.
func TestSpawn_EachRunIsAFreshManagedProcess(t *testing.T) {
	tmp := t.TempDir()
	first, second, crash := filepath.Join(tmp, "first"), filepath.Join(tmp, "second"), filepath.Join(tmp, "crash")
	s := New()
	defer func() { _ = s.pm.Stop() }()

	k := Key{ProjectID: "p", Role: RoleVM}
	cmd := exec.Command("sh", "-c", "if [ -e "+first+" ]; then touch "+second+"; exec sleep 30; fi; touch "+first+"; "+untilExists(crash)+"; exit 1")
	require.NoError(t, s.Spawn(context.Background(), k, cmd, nil, discardOut()))
	before, ok := s.pm.ProcessByID(k.String())
	require.True(t, ok)
	beforePID, err := before.UnixPid()
	require.NoError(t, err)
	create(t, crash)

	require.Eventually(t, func() bool {
		_, err := os.Stat(second)
		return err == nil
	}, eventTimeout, 20*time.Millisecond, "the process was not run again")
	require.Eventually(t, func() bool {
		after, _ := s.pm.ProcessByID(k.String())
		return after != before
	}, eventTimeout, 20*time.Millisecond, "the restart must be a fresh managed process")
	pid, err := before.UnixPid()
	require.NoError(t, err)
	assert.Equal(t, beforePID, pid, "the first run's process keeps its command")
}

// buildShim compiles the real setsid shim, so the shim tests run the
// process iron-proxy runs behind, on any OS the tests run on.
func buildShim(t *testing.T) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "shim")
	build := exec.Command("go", "build", "-o", out, "github.com/mdubb86/devm/cmd/devm-setsid-shim")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build shim: %v\n%s", err, output)
	}
	return out
}

// shimStore is a log store in a temp dir for a shim to write.
func shimStore(t *testing.T) ShimStore {
	t.Helper()
	return ShimStore{Dir: filepath.Join(t.TempDir(), "store"), Source: "iron-proxy", Project: "p"}
}

// fakeShim is a stand-in for the shim: a script run by interpreter,
// which ignores the shim flags SpawnBehindShim adds to its arguments.
func fakeShim(t *testing.T, interpreter, body string) *exec.Cmd {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shim")
	require.NoError(t, os.WriteFile(path, []byte("#!"+interpreter+"\n"+body+"\n"), 0o755))
	return exec.Command(path)
}

// readPID waits for path to hold a PID and returns it.
func readPID(t *testing.T, path string) int {
	t.Helper()
	var pid int
	require.Eventually(t, func() bool {
		b, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil
	}, eventTimeout, 10*time.Millisecond, "no pid in %s", path)
	return pid
}

// killOnCleanup kills pid when the test ends, so a leaked process does
// not outlive a failing test.
func killOnCleanup(t *testing.T, pid int) {
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
}

// untilExists is a shell loop that waits until path exists. A first run
// that must exit waits on a file the test creates once Spawn returns:
// one reaped before Spawn looks it up fails Spawn instead, and how long
// the test is held up between the two is up to the scheduler.
func untilExists(path string) string {
	return "while [ ! -e " + path + " ]; do sleep 0.01; done"
}

// create creates the empty file path.
func create(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, nil, 0o600))
}

// After the supervisor runs a crashed shim again, Stop reaches the
// shim's new child: the shim ignores SIGTERM and its child runs in a
// session of its own, so only a signal to the child's own PID ends it.
func TestStop_AfterARestart_StopsTheShimsCurrentChild(t *testing.T) {
	shim := buildShim(t)
	tmp := t.TempDir()
	first, second, crash := filepath.Join(tmp, "first.pid"), filepath.Join(tmp, "second.pid"), filepath.Join(tmp, "crash")
	script := filepath.Join(tmp, "child")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\n"+
		"if [ -e "+first+" ]; then echo $$ > "+second+"; exec sleep 30; fi\n"+
		"echo $$ > "+first+"; "+untilExists(crash)+"; exit 1\n"), 0o755))
	s := New()
	defer func() { _ = s.pm.Stop() }()

	k := Key{ProjectID: "p", Role: RoleProxy}
	require.NoError(t, s.SpawnBehindShim(context.Background(), k, exec.Command(shim, script), nil, shimStore(t)))
	killOnCleanup(t, readPID(t, first))
	create(t, crash)
	child := readPID(t, second)
	killOnCleanup(t, child)

	require.NoError(t, s.Stop(context.Background(), k))
	assert.ErrorIs(t, syscall.Kill(child, 0), syscall.ESRCH, "the restarted shim's child outlived Stop")
}

// Spawn refuses a key the supervisor already holds, so no caller can
// replace a live process, or one due to run again, and leave it
// running untracked.
func TestSpawn_RefusesAPresentKey(t *testing.T) {
	t.Run("running", func(t *testing.T) {
		s := New()
		defer func() { _ = s.pm.Stop() }()
		k := Key{ProjectID: "p", Role: RoleVM}
		require.NoError(t, s.Spawn(context.Background(), k, exec.Command("sleep", "30"), nil, discardOut()))
		assert.ErrorIs(t, s.Spawn(context.Background(), k, exec.Command("sleep", "30"), nil, discardOut()), ErrPresent)
	})
	t.Run("due to run again", func(t *testing.T) {
		s := New()
		defer func() { _ = s.pm.Stop() }()
		k := Key{ProjectID: "p", Role: RoleVM}
		crashingOnce(t, s, k, t.TempDir())
		assert.ErrorIs(t, s.Spawn(context.Background(), k, exec.Command("sleep", "30"), nil, discardOut()), ErrPresent)
	})
	t.Run("adopted", func(t *testing.T) {
		s := New()
		defer func() { _ = s.pm.Stop() }()
		adopted := exec.Command("sleep", "30")
		require.NoError(t, adopted.Start())
		defer func() { _ = adopted.Process.Kill(); _ = adopted.Wait() }()
		k := Key{ProjectID: "p", Role: RoleProxy}
		require.NoError(t, s.Adopt(k, lookup(t, adopted.Process.Pid)))
		assert.ErrorIs(t, s.Spawn(context.Background(), k, exec.Command("sleep", "30"), nil, discardOut()), ErrPresent)
	})
}

// crashing is a spawn crashingOnce started, its first run exited and
// its restart backoff held.
type crashing struct {
	counter string
	out     *recordingOut
	backoff *HeldRestartBackoffs
}

// crashingOnce spawns, for k, a process that records each start in a
// counter file and exits 1, and waits until its first run has exited
// and its restart backoff is held.
func crashingOnce(t *testing.T, s *Supervisor, k Key, tmp string) crashing {
	t.Helper()
	backoff := HoldRestartBackoffsForTest(t)
	counter, crash := filepath.Join(tmp, "starts"), filepath.Join(tmp, "crash")
	out := &recordingOut{}
	cmd := exec.Command("sh", "-c", "echo start >> "+counter+"; "+untilExists(crash)+"; exit 1")
	require.NoError(t, s.Spawn(context.Background(), k, cmd, nil, out))
	create(t, crash)
	backoff.WaitEntered(t)
	require.Equal(t, 1, starts(t, counter))
	return crashing{counter: counter, out: out, backoff: backoff}
}

func starts(t *testing.T, counter string) int {
	t.Helper()
	b, err := os.ReadFile(counter)
	require.NoError(t, err)
	return strings.Count(string(b), "start")
}

// DisableRestart while the backoff sleeps: the run that exited is not
// run again.
func TestDisableRestart_DuringABackoff_NoSecondRun(t *testing.T) {
	tmp := t.TempDir()
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleVM}
	c := crashingOnce(t, s, k, tmp)

	s.DisableRestart(k)
	c.backoff.Release()
	// The output is closed once the spawn's watcher has decided against
	// running it again.
	closedOnce(t, c.out)
	assert.Equal(t, 1, starts(t, c.counter), "a run disabled during its backoff ran again")
	assert.False(t, s.Status(k).Running)
}

// Stop while the backoff sleeps: the run that exited is not run again.
func TestStop_DuringABackoff_NoSecondRun(t *testing.T) {
	tmp := t.TempDir()
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleVM}
	c := crashingOnce(t, s, k, tmp)

	require.NoError(t, s.Stop(context.Background(), k))
	c.backoff.Release()
	closedOnce(t, c.out)
	assert.Equal(t, 1, starts(t, c.counter), "a run stopped during its backoff ran again")
	assert.False(t, s.Status(k).Present)
}

// A Spawn while the backoff sleeps is refused, and the supervisor's own
// restart is the one run that follows. A Stop and then a Spawn replace
// the spawn: only the new config runs.
func TestSpawn_DuringABackoff(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		tmp := t.TempDir()
		s := New()
		defer func() { _ = s.pm.Stop() }()
		k := Key{ProjectID: "p", Role: RoleVM}
		c := crashingOnce(t, s, k, tmp)

		assert.ErrorIs(t, s.Spawn(context.Background(), k, exec.Command("sleep", "30"), nil, discardOut()), ErrPresent)
		c.backoff.Release()
		require.Eventually(t, func() bool { return starts(t, c.counter) >= 2 }, eventTimeout, 10*time.Millisecond,
			"the supervisor's restart did not run")
	})
	t.Run("after a Stop", func(t *testing.T) {
		tmp := t.TempDir()
		s := New()
		defer func() { _ = s.pm.Stop() }()
		k := Key{ProjectID: "p", Role: RoleVM}
		c := crashingOnce(t, s, k, tmp)

		require.NoError(t, s.Stop(context.Background(), k))
		require.NoError(t, s.Spawn(context.Background(), k, exec.Command("sleep", "30"), nil, discardOut()))
		c.backoff.Release()
		closedOnce(t, c.out)
		assert.Equal(t, 1, starts(t, c.counter), "the replaced spawn ran again")
		st := s.Status(k)
		require.True(t, st.Running)
		b, err := exec.Command("ps", "-o", "command=", "-p", strconv.Itoa(st.PID)).Output()
		require.NoError(t, err)
		assert.Contains(t, string(b), "sleep 30", "k runs the new config")
	})
}

// Each restart is logged with the key, the exit code and the delay.
func TestRestart_IsLogged(t *testing.T) {
	var buf syncBuffer
	keepLogDefaults(t)
	daemonlog.SetOutput(&buf)

	tmp := t.TempDir()
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleVM}
	c := crashingOnce(t, s, k, tmp)
	c.backoff.Release()
	require.Eventually(t, func() bool { return strings.Contains(buf.String(), "running again as pid") }, eventTimeout, 10*time.Millisecond)
	assert.Contains(t, buf.String(), "supervisor: p/vm: exited unexpectedly (code 1); running again in 1s")
}

// A restart that fails to start is logged as an error.
func TestRestart_FailureIsLoggedAsAnError(t *testing.T) {
	var buf syncBuffer
	keepLogDefaults(t)
	daemonlog.SetOutput(&buf)

	tmp := t.TempDir()
	script, crash := filepath.Join(tmp, "crash"), filepath.Join(tmp, "go")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\n"+untilExists(crash)+"\nexit 1\n"), 0o755))
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleVM}
	require.NoError(t, s.Spawn(context.Background(), k, exec.Command(script), nil, discardOut()))
	require.NoError(t, os.Remove(script))
	create(t, crash)
	require.Eventually(t, func() bool {
		return strings.Contains(buf.String(), "supervisor: p/vm: run again after an unexpected exit")
	}, eventTimeout, 20*time.Millisecond)
}

// A restart's records carry the key's project, never the project of
// the context the spawn was asked with.
func TestRestart_RecordsCarryTheKeysProject(t *testing.T) {
	keepLogDefaults(t)
	var buf syncBuffer
	daemonlog.Install(&buf, daemonlog.SourceDaemon)

	s := New()
	defer func() { _ = s.pm.Stop() }()
	spawnCtx := daemonlog.WithProject(context.Background(), "the-request")
	k := Key{ProjectID: "p", Role: RoleVM}
	tmp := t.TempDir()
	ran, crash := filepath.Join(tmp, "ran"), filepath.Join(tmp, "crash")
	// Exits the first time, once the test says so, then stays up.
	cmd := exec.Command("sh", "-c", "if [ -e "+ran+" ]; then exec sleep 30; fi; touch "+ran+"; "+untilExists(crash)+"; exit 1")
	require.NoError(t, s.Spawn(spawnCtx, k, cmd, nil, discardOut()))
	t.Cleanup(func() { _ = s.Stop(context.Background(), k) })
	create(t, crash)

	projects := func(fragment string) []string {
		var got []string
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			r, err := logstore.ParseRecord([]byte(line))
			if err == nil && strings.Contains(r.Msg, fragment) {
				got = append(got, r.Project)
			}
		}
		return got
	}
	require.Eventually(t, func() bool {
		return len(projects("running again as pid")) == 1
	}, eventTimeout, 20*time.Millisecond, "the key was not run again:\n%s", buf.String())
	assert.Equal(t, []string{"p"}, projects("supervisor: p/vm: exited unexpectedly"))
	assert.Equal(t, []string{"p"}, projects("supervisor: p/vm: running again as pid"))
}

// The real shim, spawned behind SpawnBehindShim, writes its child's
// lines to the store it is given, with that store's source and project.
func TestSpawnBehindShim_TheChildsOutputReachesTheStore(t *testing.T) {
	shim := buildShim(t)
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleProxy}
	store := shimStore(t)
	require.NoError(t, s.SpawnBehindShim(context.Background(), k, exec.Command(shim, "sh", "-c", "echo hello; exec sleep 30"), nil, store))
	t.Cleanup(func() { _ = s.Stop(context.Background(), k) })

	var records []logstore.Record
	require.Eventually(t, func() bool {
		var err error
		records, _, err = logstore.Since(store.Dir, time.Time{}, nil)
		return err == nil && len(records) > 0
	}, eventTimeout, 20*time.Millisecond, "nothing reached the store")
	require.Len(t, records, 1)
	assert.Equal(t, "hello", records[0].Msg)
	assert.Equal(t, "iron-proxy", records[0].Source)
	assert.Equal(t, "p", records[0].Project)
}

// The shim's own report of a store it cannot open reaches the daemon's
// log as an ERROR record under the store's source and project, naming
// the store.
func TestSpawnBehindShim_TheShimsFailuresReachTheDaemonLog(t *testing.T) {
	keepLogDefaults(t)
	var buf syncBuffer
	daemonlog.Install(&buf, "daemon")

	shim := buildShim(t)
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o644))
	store := ShimStore{Dir: filepath.Join(file, "store"), Source: "iron-proxy", Project: "p"}
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleProxy}
	require.NoError(t, s.SpawnBehindShim(context.Background(), k, exec.Command(shim, "sleep", "30"), nil, store))
	t.Cleanup(func() { _ = s.Stop(context.Background(), k) })

	var found *logstore.Record
	require.Eventually(t, func() bool {
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			r, err := logstore.ParseRecord([]byte(line))
			if err == nil && strings.Contains(r.Msg, "open log store") {
				found = &r
				return true
			}
		}
		return false
	}, eventTimeout, 20*time.Millisecond, "no store failure in the daemon log:\n%s", buf.String())
	assert.Equal(t, "ERROR", found.Level)
	assert.Equal(t, "iron-proxy", found.Source)
	assert.Equal(t, "p", found.Project)
	assert.Contains(t, found.Msg, store.Dir)
	assert.True(t, s.Status(k).Running, "the shim's child stopped after the store failed")
}

// SpawnBehindShim gives the shim the store's flags ahead of the child's
// command line, with --project only when the store has a project.
func TestSpawnBehindShim_ShimCommandLine(t *testing.T) {
	for name, tc := range map[string]struct {
		store ShimStore
		want  string
	}{
		"with project": {ShimStore{Dir: "/s/web-proxy", Source: "iron-proxy", Project: "web"}, "--log-store /s/web-proxy --source iron-proxy --project web -- child -config c"},
	} {
		t.Run(name, func(t *testing.T) {
			argsFile := filepath.Join(t.TempDir(), "args")
			shim := fakeShim(t, "/bin/sh", `echo "$@" > `+argsFile+`; sleep 30 & wait`)
			shim.Args = append(shim.Args, "child", "-config", "c")
			s := New()
			defer func() { _ = s.pm.Stop() }()
			k := Key{ProjectID: "p", Role: RoleProxy}
			require.NoError(t, s.SpawnBehindShim(context.Background(), k, shim, nil, tc.store))
			t.Cleanup(func() { _ = s.Stop(context.Background(), k) })
			require.Eventually(t, func() bool {
				b, err := os.ReadFile(argsFile)
				return err == nil && strings.HasSuffix(string(b), "\n")
			}, eventTimeout, 10*time.Millisecond)
			b, err := os.ReadFile(argsFile)
			require.NoError(t, err)
			assert.Equal(t, tc.want+"\n", string(b))
		})
	}
}

// A store with no Dir, Source or Project is refused before anything
// runs.
func TestSpawnBehindShim_RefusesAnIncompleteStore(t *testing.T) {
	for name, store := range map[string]ShimStore{
		"no dir":     {Source: "iron-proxy", Project: "p"},
		"no source":  {Dir: t.TempDir(), Project: "p"},
		"no project": {Dir: t.TempDir(), Source: "iron-proxy"},
	} {
		t.Run(name, func(t *testing.T) {
			ran := filepath.Join(t.TempDir(), "ran")
			s := New()
			defer func() { _ = s.pm.Stop() }()
			k := Key{ProjectID: "p", Role: RoleProxy}
			err := s.SpawnBehindShim(context.Background(), k, fakeShim(t, "/bin/sh", "touch "+ran+"; sleep 30 & wait"), nil, store)
			assert.ErrorContains(t, err, "needs a Dir, a Source and a Project")
			assert.False(t, s.Status(k).Present)
			_, serr := os.Stat(ran)
			assert.ErrorIs(t, serr, os.ErrNotExist, "the shim ran")
		})
	}
}

// pexecStopTimeout is the StopTimeout spawn gives pexec: how long
// pexec's Stop waits after its SIGTERM before it kills.
const pexecStopTimeout = 10 * time.Second

func TestSpawn_GivesPexecTheStopTimeoutTheTestsAssume(t *testing.T) {
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleVM}
	require.NoError(t, s.Spawn(context.Background(), k, exec.Command("sleep", "30"), nil, discardOut()))
	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Equal(t, pexecStopTimeout, s.managed[k].cfg.StopTimeout)
}

// A run behind a shim whose shim never starts a child fails to start,
// and leaves no shim behind. The shim ignores SIGTERM, as the real one
// does, so it is killed outright rather than waited out.
func TestSpawnBehindShim_NoChild_Fails(t *testing.T) {
	tmp := t.TempDir()
	s := New()
	defer func() { _ = s.pm.Stop() }()
	pidFile := filepath.Join(tmp, "shim.pid")
	k := Key{ProjectID: "p", Role: RoleProxy}
	start := time.Now()
	err := s.SpawnBehindShim(context.Background(), k, fakeShim(t, "/bin/sh", `trap "" TERM; echo $$ > `+pidFile+"; exec sleep 30"), nil, shimStore(t))
	assert.ErrorContains(t, err, "started no child")
	// A shim waited out would add pexec's full stop timeout.
	assert.Less(t, time.Since(start), shimChildTimeout+pexecStopTimeout, "the shim was waited out, not killed")
	assert.False(t, s.Status(k).Present)
	assert.ErrorIs(t, syscall.Kill(readPID(t, pidFile), 0), syscall.ESRCH, "the shim outlived the failed spawn")
}

// syncBuffer is a bytes.Buffer safe to write from the supervisor's
// goroutines while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// After a restart, Status reports the new run as running, with its PID.
func TestStatus_ReportsTheRestartedRun(t *testing.T) {
	tmp := t.TempDir()
	first, second, crash := filepath.Join(tmp, "first"), filepath.Join(tmp, "second"), filepath.Join(tmp, "crash")
	s := New()
	defer func() { _ = s.pm.Stop() }()

	// Exits the first time, once the test says so, then stays up.
	k := Key{ProjectID: "p", Role: RoleVM}
	cmd := exec.Command("sh", "-c", "if [ -e "+first+" ]; then echo $$ > "+second+"; exec sleep 30; fi; touch "+first+"; "+untilExists(crash)+"; exit 1")
	require.NoError(t, s.Spawn(context.Background(), k, cmd, nil, discardOut()))
	create(t, crash)
	restarted := readPID(t, second)

	st := s.Status(k)
	assert.True(t, st.Running, "the restarted run is not reported running")
	assert.Equal(t, restarted, st.PID, "Status does not report the restarted run's PID")
}

// A dead adopted PID does not block a spawn for its key.
func TestSpawn_ADeadAdoptedPIDDoesNotBlock(t *testing.T) {
	s := New()
	defer func() { _ = s.pm.Stop() }()
	dead := exec.Command("sleep", "30")
	require.NoError(t, dead.Start())
	k := Key{ProjectID: "p", Role: RoleProxy}
	require.NoError(t, s.Adopt(k, lookup(t, dead.Process.Pid)))
	require.NoError(t, dead.Process.Kill())
	_ = dead.Wait()
	require.NoError(t, s.Spawn(context.Background(), k, exec.Command("sleep", "30"), nil, discardOut()))
	assert.True(t, s.Status(k).Running)
}

// Adopt keeps the live PID it already holds for a key rather than
// replacing it, so the first process is never left running untracked.
func TestAdopt_KeepsALivePIDItHolds(t *testing.T) {
	s := New()
	k := Key{ProjectID: "p", Role: RoleProxy}
	a, b := exec.Command("sleep", "30"), exec.Command("sleep", "30")
	require.NoError(t, a.Start())
	defer func() { _ = a.Process.Kill(); _ = a.Wait() }()
	require.NoError(t, b.Start())
	defer func() { _ = b.Process.Kill(); _ = b.Wait() }()

	require.NoError(t, s.Adopt(k, lookup(t, a.Process.Pid)))
	assert.ErrorIs(t, s.Adopt(k, lookup(t, b.Process.Pid)), ErrPresent)
	assert.Equal(t, a.Process.Pid, s.Status(k).PID, "Adopt replaced the live PID it held")
}

// Once a run behind the shim has ended, its child's PID is no longer
// recorded, so a later Stop cannot signal a process that reused it.
func TestRunBehindShim_EndedRunKeepsNoChildPID(t *testing.T) {
	tmp := t.TempDir()
	built := buildShim(t)
	shim := filepath.Join(tmp, "shim")
	b, err := os.ReadFile(built)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(shim, b, 0o755))
	childPID, crash := filepath.Join(tmp, "child.pid"), filepath.Join(tmp, "crash")
	script := filepath.Join(tmp, "child")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\necho $$ > "+childPID+"; "+untilExists(crash)+"; exit 1\n"), 0o755))
	s := New()
	defer func() { _ = s.pm.Stop() }()

	k := Key{ProjectID: "p", Role: RoleProxy}
	require.NoError(t, s.SpawnBehindShim(context.Background(), k, exec.Command(shim, script), nil, shimStore(t)))
	readPID(t, childPID)
	// The restart fails: the shim binary is gone.
	require.NoError(t, os.Remove(shim))
	create(t, crash)
	require.Eventually(t, func() bool { return !s.RestartsOnExit(k) }, eventTimeout, 20*time.Millisecond)

	s.mu.Lock()
	child := s.managed[k].child
	s.mu.Unlock()
	assert.Nil(t, child, "an ended run still records its dead child")
}

// A shimmed spawn that fails after the shim has started children stops
// those children too, not only the shim: each runs in a session of its
// own and would otherwise outlive it. It does so without waiting out a
// grace on any of them. pgrep is faked to fail its first lookup once
// both children exist.
func TestSpawnBehindShim_FailureStopsTheShimsChildren(t *testing.T) {
	tmp := t.TempDir()
	c1, c2 := filepath.Join(tmp, "c1.pid"), filepath.Join(tmp, "c2.pid")
	real, err := exec.LookPath("pgrep")
	require.NoError(t, err)
	bin := t.TempDir()
	calls, failed := filepath.Join(tmp, "pgrep-calls"), filepath.Join(tmp, "pgrep-failed")
	require.NoError(t, os.WriteFile(filepath.Join(bin, "pgrep"), []byte("#!/bin/sh\n"+
		"if [ ! -e "+calls+" ]; then touch "+calls+"; while [ ! -s "+c2+" ]; do sleep 0.01; done; touch "+failed+"; exit 2; fi\n"+
		"exec "+real+" \"$@\"\n"), 0o755))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleProxy}
	err = s.SpawnBehindShim(context.Background(), k, fakeShim(t, "/bin/sh",
		"sleep 30 & echo $! > "+c1+"; sleep 30 & echo $! > "+c2+"; wait"), nil, shimStore(t))
	require.Error(t, err)
	// A child that waits as a zombie under a frozen shim costs stopProcess its
	// full grace, under the supervisor's lock, after the failed lookup.
	failedAt, err := os.Stat(failed)
	require.NoError(t, err)
	assert.Less(t, time.Since(failedAt.ModTime()), adoptedStopGrace, "a child was waited out as a zombie")
	for _, f := range []string{c1, c2} {
		pid := readPID(t, f)
		killOnCleanup(t, pid)
		assert.ErrorIs(t, syscall.Kill(pid, 0), syscall.ESRCH, "the shim's child %d outlived the failed spawn", pid)
	}
	assert.False(t, s.Status(k).Present)
}

// A shim killed from outside leaves its child running in its own
// session: the supervisor stops that child, logs it, and does not keep
// its PID.
func TestRunBehindShim_ShimKilledFromOutside_StopsItsChild(t *testing.T) {
	var buf syncBuffer
	keepLogDefaults(t)
	daemonlog.SetOutput(&buf)

	shim := buildShim(t)
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleProxy}
	require.NoError(t, s.SpawnBehindShim(context.Background(), k, exec.Command(shim, "sleep", "30"), nil, shimStore(t)))
	s.DisableRestart(k)
	s.mu.Lock()
	shimPID, recorded := s.managed[k].pid, s.managed[k].child
	s.mu.Unlock()
	require.NotNil(t, recorded)
	child := recorded.PID()
	killOnCleanup(t, child)

	require.NoError(t, syscall.Kill(shimPID, syscall.SIGKILL))
	require.Eventually(t, func() bool { return syscall.Kill(child, 0) != nil }, eventTimeout, 20*time.Millisecond,
		"the killed shim's child is still running")
	assert.Contains(t, buf.String(), "is still running; stopping it")
	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Nil(t, s.managed[k].child)
}

// A run behind the shim whose shim exits on its own (its child exited)
// never has its recorded child PID signalled, even though that PID may
// belong to another process by the time the restart's backoff is over.
// A live stand-in takes the recorded PID's place.
func TestRunBehindShim_EndedRunNeverSignalsItsChildPID(t *testing.T) {
	var buf syncBuffer
	keepLogDefaults(t)
	daemonlog.SetOutput(&buf)

	shim := buildShim(t)
	tmp := t.TempDir()
	first, second, release := filepath.Join(tmp, "first.pid"), filepath.Join(tmp, "second.pid"), filepath.Join(tmp, "release")
	script := filepath.Join(tmp, "child")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\n"+
		"if [ -e "+first+" ]; then echo $$ > "+second+"; exec sleep 30; fi\n"+
		"echo $$ > "+first+"; while [ ! -e "+release+" ]; do sleep 0.01; done; exit 1\n"), 0o755))
	standIn := exec.Command("sleep", "30")
	require.NoError(t, standIn.Start())
	exited := make(chan struct{})
	go func() { _ = standIn.Wait(); close(exited) }()
	t.Cleanup(func() { _ = standIn.Process.Kill(); <-exited })

	s := New()
	// Registered before the kills, so it runs after them: a shim whose
	// child is gone exits at once.
	t.Cleanup(func() { _ = s.pm.Stop() })
	k := Key{ProjectID: "p", Role: RoleProxy}
	require.NoError(t, s.SpawnBehindShim(context.Background(), k, exec.Command(shim, script), nil, shimStore(t)))
	killOnCleanup(t, readPID(t, first))
	s.mu.Lock()
	standInProc, err := procid.Lookup(standIn.Process.Pid)
	require.NoError(t, err)
	s.managed[k].child = &standInProc
	s.mu.Unlock()
	require.NoError(t, os.WriteFile(release, nil, 0o644))
	killOnCleanup(t, readPID(t, second))

	select {
	case <-exited:
		t.Fatal("the supervisor signalled the ended run's child PID")
	default:
	}
	assert.NotContains(t, buf.String(), "still running")
}

// A Stop for a key whose shim was just killed from outside returns only
// once the shim's orphaned child is gone, as a Stop that stops the
// child itself does: a caller that rebinds the child's ports right after
// must not race it. The child ignores SIGTERM (inherited from the shim),
// so stopping it takes the full grace.
func TestStop_WaitsForAKilledShimsOrphanedChild(t *testing.T) {
	var buf syncBuffer
	keepLogDefaults(t)
	daemonlog.SetOutput(&buf)

	shim := buildShim(t)
	s := New()
	t.Cleanup(func() { _ = s.pm.Stop() })
	k := Key{ProjectID: "p", Role: RoleProxy}
	require.NoError(t, s.SpawnBehindShim(context.Background(), k, exec.Command(shim, "sleep", "30"), nil, shimStore(t)))
	s.mu.Lock()
	shimPID, recorded := s.managed[k].pid, s.managed[k].child
	s.mu.Unlock()
	require.NotNil(t, recorded)
	child := recorded.PID()
	killOnCleanup(t, child)

	require.NoError(t, syscall.Kill(shimPID, syscall.SIGKILL))
	require.Eventually(t, func() bool { return strings.Contains(buf.String(), "is still running; stopping it") },
		eventTimeout, 10*time.Millisecond, "the killed shim's child was not stopped")
	require.NoError(t, s.Stop(context.Background(), k))
	assert.ErrorIs(t, syscall.Kill(child, 0), syscall.ESRCH, "Stop returned while the killed shim's child still ran")
}

// stopProcess never signals a PID that another process now holds: one
// that started at another time than the process it was given.
func TestStopProcess_NeverSignalsAPIDAnotherProcessHolds(t *testing.T) {
	standIn := exec.Command("sleep", "30")
	require.NoError(t, standIn.Start())
	exited := make(chan struct{})
	go func() { _ = standIn.Wait(); close(exited) }()
	t.Cleanup(func() { _ = standIn.Process.Kill(); <-exited })
	holder, err := procid.Lookup(standIn.Process.Pid)
	require.NoError(t, err)

	earlier := holder.Predecessor()
	require.NoError(t, stopProcess(earlier))
	select {
	case <-exited:
		t.Fatal("stopProcess signalled a process that only reused the PID")
	case <-time.After(200 * time.Millisecond):
	}
}

// An adopted PID that another process now holds is not the adopted
// process: Status reports it gone, and Stop signals nothing.
func TestAdopted_APIDAnotherProcessHoldsIsGone(t *testing.T) {
	standIn := exec.Command("sleep", "30")
	require.NoError(t, standIn.Start())
	exited := make(chan struct{})
	go func() { _ = standIn.Wait(); close(exited) }()
	t.Cleanup(func() { _ = standIn.Process.Kill(); <-exited })
	holder, err := procid.Lookup(standIn.Process.Pid)
	require.NoError(t, err)

	s := New()
	k := Key{ProjectID: "p", Role: RoleProxy}
	s.mu.Lock()
	s.adopted[k] = holder.Predecessor()
	s.mu.Unlock()
	assert.False(t, s.Status(k).Present, "Status took the PID's new holder for the adopted process")

	s.mu.Lock()
	s.adopted[k] = holder.Predecessor()
	s.mu.Unlock()
	require.NoError(t, s.Stop(context.Background(), k))
	select {
	case <-exited:
		t.Fatal("Stop signalled a process that only reused the adopted PID")
	case <-time.After(200 * time.Millisecond):
	}
}

// lookup is LookupProcess for a PID the test knows is held.
func lookup(t *testing.T, pid int) procid.Process {
	t.Helper()
	p, err := procid.Lookup(pid)
	require.NoError(t, err)
	return p
}

// Adopt of a process that exited after its caller found it returns
// procid.ErrGone and records nothing, so the caller can act on it by name.
func TestAdopt_AProcessThatHasExitedIsErrGone(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())
	found := lookup(t, cmd.Process.Pid)
	require.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait()

	s := New()
	k := Key{ProjectID: "p", Role: RoleProxy}
	assert.ErrorIs(t, s.Adopt(k, found), procid.ErrGone)
	assert.False(t, s.Status(k).Present)
}

// abandonShim signals the shim only while it still holds its PID: a
// PID another process holds by then is neither frozen nor killed, and
// its children are not taken for the shim's.
func TestAbandonShim_NeverSignalsAPIDAnotherProcessHolds(t *testing.T) {
	standIn := exec.Command("sleep", "30")
	require.NoError(t, standIn.Start())
	exited := make(chan struct{})
	go func() { _ = standIn.Wait(); close(exited) }()
	t.Cleanup(func() { _ = standIn.Process.Kill(); <-exited })
	holder := lookup(t, standIn.Process.Pid)

	proc := pexec.NewManagedProcess(pexec.ProcessConfig{ID: "x", Name: "sleep", Args: []string{"30"}}, zap.NewNop().Sugar())
	require.NoError(t, proc.Start(context.Background()))
	require.NoError(t, abandonShim(proc, holder.Predecessor()))
	select {
	case <-exited:
		t.Fatal("abandonShim signalled a process that only reused the shim's PID")
	case <-time.After(200 * time.Millisecond):
	}
	st, err := lookupState(holder)
	require.NoError(t, err)
	assert.NotEqual(t, "T", st, "abandonShim froze a process that only reused the shim's PID")
}

// lookupState is ps's state letter for p.
func lookupState(p procid.Process) (string, error) {
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(p.PID())).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out))[:1], nil
}

// adoptSleep adopts a `sleep 30` the test started under k and returns
// a kill that ends and reaps it.
func adoptSleep(t *testing.T, s *Supervisor, k Key) (kill func()) {
	t.Helper()
	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
	require.NoError(t, s.Adopt(k, lookup(t, cmd.Process.Pid)))
	return func() { require.NoError(t, cmd.Process.Kill()); <-exited }
}

// An adopted process that exits on its own is forgotten and reported to
// the OnAdoptedExit handler as it exits, with no Status read needed.
func TestAdopted_ExitIsReportedAsItHappens(t *testing.T) {
	s := New()
	exits := make(chan Key, 4)
	s.OnAdoptedExit(func(k Key) { exits <- k })
	k := Key{ProjectID: "p", Role: RoleProxy}
	kill := adoptSleep(t, s, k)

	kill()
	select {
	case got := <-exits:
		assert.Equal(t, k, got)
	case <-time.After(eventTimeout):
		t.Fatal("the adopted process's exit was not reported")
	}
	s.mu.Lock()
	_, held := s.adopted[k]
	s.mu.Unlock()
	assert.False(t, held, "the exited process is forgotten")
	assert.False(t, s.Status(k).Present)
}

// An exit before the handler is set is reported once it is set, once.
func TestAdopted_ExitBeforeTheHandlerIsReportedToIt(t *testing.T) {
	s := New()
	k := Key{ProjectID: "p", Role: RoleProxy}
	kill := adoptSleep(t, s, k)
	kill()
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.exitedBeforeHandler) == 1
	}, eventTimeout, 10*time.Millisecond)

	var got []Key
	s.OnAdoptedExit(func(k Key) { got = append(got, k) })
	assert.Equal(t, []Key{k}, got)
	s.OnAdoptedExit(func(k Key) { got = append(got, k) })
	assert.Equal(t, []Key{k}, got, "reported once")
}

// A process Stop ends is not an exit to report.
func TestAdopted_StopIsNotReportedAsAnExit(t *testing.T) {
	s := New()
	exits := make(chan Key, 4)
	s.OnAdoptedExit(func(k Key) { exits <- k })
	k := Key{ProjectID: "p", Role: RoleProxy}
	adoptSleep(t, s, k)

	require.NoError(t, s.Stop(context.Background(), k))
	select {
	case got := <-exits:
		t.Fatalf("Stop's exit of %s was reported", got)
	case <-time.After(500 * time.Millisecond):
	}

	// The watcher runs here: an exit not through Stop is reported.
	other := Key{ProjectID: "q", Role: RoleProxy}
	adoptSleep(t, s, other)()
	select {
	case got := <-exits:
		assert.Equal(t, other, got)
	case <-time.After(eventTimeout):
		t.Fatal("an unexpected exit was not reported")
	}
}

// An adopted process no watcher could watch is forgotten once its
// status shows it exited, and a process spawned for its key since is
// what Status and RestartsOnExit report.
func TestAdopted_UnwatchedDeadEntryGivesWayToASpawn(t *testing.T) {
	orig := waitExitFn
	t.Cleanup(func() { waitExitFn = orig })
	waitExitFn = func(procid.Process) error { return errors.New("kqueue: too many open files") }

	s := New()
	k := Key{ProjectID: "p", Role: RoleProxy}
	kill := adoptSleep(t, s, k)
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, ok := s.adoptedUnwatched[k]
		return ok
	}, eventTimeout, 5*time.Millisecond)
	kill()
	assert.False(t, s.Status(k).Present) // forgets the dead entry

	require.NoError(t, s.Spawn(context.Background(), k, exec.Command("sleep", "30"), nil, discardOut()))
	t.Cleanup(func() { _ = s.Stop(context.Background(), k) })
	st := s.Status(k)
	assert.True(t, st.Present && st.Running, "the spawned process, not the dead adopted one: %+v", st)
	assert.True(t, s.RestartsOnExit(k))
	s.mu.Lock()
	_, held := s.adopted[k]
	s.mu.Unlock()
	assert.False(t, held, "the dead adopted entry is forgotten")
}

// waitExit returns at once for a process that has exited and been
// reaped, and for one whose PID another process now holds: it never
// waits on the PID's later holder.
func TestWaitExit_ReturnsAtOnceForAProcessThatNoLongerHoldsItsPID(t *testing.T) {
	gone := exec.Command("true")
	require.NoError(t, gone.Start())
	exited := lookup(t, gone.Process.Pid)
	require.NoError(t, gone.Wait())

	standIn := exec.Command("sleep", "30")
	require.NoError(t, standIn.Start())
	done := make(chan struct{})
	go func() { _ = standIn.Wait(); close(done) }()
	t.Cleanup(func() { _ = standIn.Process.Kill(); <-done })
	// The PID's holder is alive; the process asked about started
	// before it, so it is not the holder.
	reused := lookup(t, standIn.Process.Pid).Predecessor()

	for name, p := range map[string]procid.Process{"exited and reaped": exited, "PID held by another": reused} {
		returned := make(chan error, 1)
		go func() { returned <- waitExit(p) }()
		select {
		case err := <-returned:
			assert.NoError(t, err, name)
		case <-time.After(eventTimeout):
			t.Fatalf("%s: waitExit waited on the PID's current holder", name)
		}
	}
}

// An Adopt that replaces a dead adopted entry clears what was kept for
// the old process, so the per-key maps stay in step with the adopted one.
func TestAdopt_ReplacingAnEntryClearsItsOldRecords(t *testing.T) {
	s := New()
	k := Key{ProjectID: "p", Role: RoleProxy}
	standIn := exec.Command("sleep", "30")
	require.NoError(t, standIn.Start())
	exited := make(chan struct{})
	go func() { _ = standIn.Wait(); close(exited) }()
	t.Cleanup(func() { _ = standIn.Process.Kill(); <-exited })
	dead := lookup(t, standIn.Process.Pid).Predecessor()
	// The unwatched record is left from an entry replaced earlier, so it
	// is not the dead entry's: reading the dead entry's status (Adopt's
	// presence check) does not clear it, only Adopt's own clear does.
	older := dead.Predecessor()
	s.mu.Lock()
	s.adopted[k] = dead
	s.adoptedUnwatched[k] = older
	s.mu.Unlock()

	adoptSleep(t, s, k)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, unwatched := s.adoptedUnwatched[k]
	assert.False(t, unwatched)
}

// A process still there after the SIGKILL (here a zombie nobody reaps)
// is not stopped: StopProcess says so instead of reporting success.
func TestStopProcess_AProcessThatSurvivesSIGKILLIsAnError(t *testing.T) {
	cmd := exec.Command("perl", "-e", `$| = 1; $SIG{TERM} = "IGNORE"; print "ready\n"; sleep 300`)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "ready\n", line)

	err = StopProcess(lookup(t, cmd.Process.Pid))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "after SIGKILL")
}

// A shim's child that outlives its SIGKILL (here a zombie: this shim
// never reaps) fails Stop, and Stop still stops the shim and keeps the
// key held, so nothing is left running with no record of it.
func TestStop_AChildThatSurvivesSIGKILLStillStopsTheShim(t *testing.T) {
	tmp := t.TempDir()
	shimPID, ready := filepath.Join(tmp, "shim.pid"), filepath.Join(tmp, "ready")
	shim := fakeShim(t, "/usr/bin/perl", `
		open(my $f, ">", "`+shimPID+`"); print $f "$$\n"; close $f;
		my $c = fork();
		if ($c == 0) { $SIG{TERM} = "IGNORE"; open(my $r, ">", "`+ready+`"); close $r; sleep 300; exit 0 }
		sleep 300;`)
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleProxy}
	require.NoError(t, s.SpawnBehindShim(context.Background(), k, shim, nil, shimStore(t)))
	pid := readPID(t, shimPID)
	killOnCleanup(t, pid)
	require.Eventually(t, func() bool { _, err := os.Stat(ready); return err == nil },
		eventTimeout, 10*time.Millisecond, "the child never ignored SIGTERM")

	err := s.Stop(context.Background(), k)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "after SIGKILL")
	require.Eventually(t, func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) },
		eventTimeout, 10*time.Millisecond, "the shim outlived Stop with no record of it")
	assert.True(t, s.Status(k).Present, "the key was freed while its child might still run")
	assert.ErrorIs(t, s.Spawn(context.Background(), k, exec.Command("sleep", "30"), nil, discardOut()), ErrPresent)

	// With the shim gone the zombie is reaped, and a second Stop frees
	// the key.
	require.NoError(t, s.Stop(context.Background(), k))
	assert.False(t, s.Status(k).Present)
}

// An adopted process that outlives its stop stays held. pid 1 is a
// process this user cannot signal: it runs on through the stop, as a
// process Stop fails to end does.
func TestStop_AnAdoptedProcessThatSurvivesStaysHeld(t *testing.T) {
	require.NoError(t, refusesSignals(1), "Stop must be unable to signal pid 1")
	var logged syncBuffer
	keepLogDefaults(t)
	daemonlog.SetOutput(&logged)
	endWatch := stubAdoptedExitWatch(t, &logged)
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleProxy}
	require.NoError(t, s.Adopt(k, lookup(t, 1)))
	endWatch()

	err := s.Stop(context.Background(), k)
	require.ErrorIs(t, err, syscall.EPERM)
	assert.True(t, s.Status(k).Present, "the adopted process was forgotten while it still runs")
	assert.ErrorIs(t, s.Spawn(context.Background(), k, exec.Command("sleep", "30"), nil, discardOut()), ErrPresent)
}

// stubAdoptedExitWatch replaces the adopted-exit watch with one that
// fails when the test ends, so no watch outlives the test: the watch on
// pid 1 would never return. The returned func waits until the watch has
// started. Cleanup ends the watch and waits for the watcher to log its
// failure, which it does whether or not it still holds the process.
func stubAdoptedExitWatch(t *testing.T, logged *syncBuffer) (started func()) {
	t.Helper()
	watching, done := make(chan struct{}), make(chan struct{})
	orig := waitExitFn
	t.Cleanup(func() { waitExitFn = orig })
	waitExitFn = func(procid.Process) error {
		close(watching)
		<-done
		return errors.New("the test is over")
	}
	t.Cleanup(func() {
		close(done)
		require.Eventually(t, func() bool { return strings.Contains(logged.String(), "the test is over") },
			eventTimeout, 10*time.Millisecond, "the adopted-exit watch did not end")
	})
	return func() { <-watching }
}

// refusesSignals returns nil when the kernel refuses this process's
// signals to pid. Signal 0 sends nothing.
func refusesSignals(pid int) error {
	err := syscall.Kill(pid, 0)
	if errors.Is(err, syscall.EPERM) {
		return nil
	}
	return fmt.Errorf("signal 0 to pid %d: got %v, want EPERM", pid, err)
}

func TestRefusesSignals_RefusesAPIDThisProcessCanSignal(t *testing.T) {
	assert.Error(t, refusesSignals(os.Getpid()))
}

// stopOnceProc stands in for a pexec process whose Stop, once it has
// killed the process, waits for its management to end: pexec waits for
// cmd.Wait, which a shim that outlives SIGKILL never lets return. Every
// Stop after the first blocks until the test ends.
type stopOnceProc struct {
	pexec.ManagedProcess
	// firstErr, when set, is what the first Stop returns instead of
	// stopping the process.
	firstErr error
	stops    atomic.Int32
	release  chan struct{}
}

func (p *stopOnceProc) Stop() error {
	if p.stops.Add(1) == 1 {
		if p.firstErr != nil {
			return p.firstErr
		}
		return p.ManagedProcess.Stop()
	}
	<-p.release
	return nil
}

// spawnZombieChildShim spawns, for k, a shim that never reaps its
// SIGTERM-ignoring child, so the child outlives SIGKILL as a zombie
// while the shim lives, and wraps the entry's pexec process in proc.
func spawnZombieChildShim(t *testing.T, s *Supervisor, k Key, tmp string, proc *stopOnceProc) int {
	t.Helper()
	shimPID, ready := filepath.Join(tmp, "shim.pid"), filepath.Join(tmp, "ready")
	shim := fakeShim(t, "/usr/bin/perl", `
		open(my $f, ">", "`+shimPID+`"); print $f "$$\n"; close $f;
		my $c = fork();
		if ($c == 0) { $SIG{TERM} = "IGNORE"; open(my $r, ">", "`+ready+`"); close $r; sleep 300; exit 0 }
		sleep 300;`)
	require.NoError(t, s.SpawnBehindShim(context.Background(), k, shim, nil, shimStore(t)))
	pid := readPID(t, shimPID)
	killOnCleanup(t, pid)
	require.Eventually(t, func() bool { _, err := os.Stat(ready); return err == nil },
		eventTimeout, 10*time.Millisecond, "the child never ignored SIGTERM")
	proc.release = make(chan struct{})
	t.Cleanup(func() { close(proc.release) })
	s.mu.Lock()
	proc.ManagedProcess = s.managed[k].proc
	s.managed[k].proc = proc
	s.mu.Unlock()
	return pid
}

// secondStopReturns runs Stop again and fails the test if it hangs.
func secondStopReturns(t *testing.T, s *Supervisor, k Key) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- s.Stop(context.Background(), k) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(eventTimeout):
		t.Fatal("the second Stop asked pexec to stop the run again and hung")
	}
	assert.False(t, s.Status(k).Present)
}

// A second Stop of an entry whose shim the first Stop already stopped
// only re-checks the child: stopping the shim again could wait forever,
// holding the supervisor's lock.
func TestStop_ASecondStopNeverStopsTheShimAgain(t *testing.T) {
	tmp := t.TempDir()
	s := New()
	k := Key{ProjectID: "p", Role: RoleProxy}
	proc := &stopOnceProc{}
	spawnZombieChildShim(t, s, k, tmp, proc)

	require.Error(t, s.Stop(context.Background(), k))

	secondStopReturns(t, s, k)
	assert.EqualValues(t, 1, proc.stops.Load())
}

// pexec's Stop can fail (it cancels its run before it signals, so a
// second call then waits for the run to end). A later Stop checks the
// shim itself instead of asking pexec again, and frees the key only
// once the shim and its child are both gone.
func TestStop_AfterAFailedPexecStopTheShimIsCheckedDirectly(t *testing.T) {
	tmp := t.TempDir()
	s := New()
	k := Key{ProjectID: "p", Role: RoleProxy}
	proc := &stopOnceProc{firstErr: errors.New("signal refused")}
	shim := spawnZombieChildShim(t, s, k, tmp, proc)

	err := s.Stop(context.Background(), k)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "signal refused")
	assert.Contains(t, err.Error(), "still running after its stop")
	assert.True(t, s.Status(k).Present)

	// The shim ends after all; launchd then reaps its zombie child.
	require.NoError(t, syscall.Kill(shim, syscall.SIGKILL))
	secondStopReturns(t, s, k)
	assert.EqualValues(t, 1, proc.stops.Load())
}

// fakeLookup makes the nth lookupProcess call (counting from 1) return
// err; every other call looks the process up.
func fakeLookup(t *testing.T, n int32, err error) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	orig := lookupProcess
	t.Cleanup(func() { lookupProcess = orig })
	lookupProcess = func(pid int) (procid.Process, error) {
		if calls.Add(1) == n {
			return procid.Process{}, err
		}
		return orig(pid)
	}
	return &calls
}

// A first run reaped before Spawn could look it up exited at once:
// Spawn says so, names the log, holds nothing, and fires no crash
// callback for a run it reports as never spawned.
func TestSpawn_ARunReapedBeforeItsLookupExitedAtOnce(t *testing.T) {
	// The lookup is slow, so the run's exit handler runs before Spawn
	// has decided: it must wait for that decision, not report a crash.
	orig := lookupProcess
	t.Cleanup(func() { lookupProcess = orig })
	lookupProcess = func(pid int) (procid.Process, error) {
		time.Sleep(300 * time.Millisecond)
		return procid.Process{}, fmt.Errorf("pid %d: %w", pid, procid.ErrGone)
	}
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleVM}
	var crashes atomic.Int32
	out := &recordingOut{}

	err := s.Spawn(context.Background(), k, exec.Command("sh", "-c", "exit 1"), func() bool { crashes.Add(1); return true }, out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exited at once")
	assert.ErrorIs(t, err, ErrExitedAtOnce)
	assert.Contains(t, err.Error(), "devm logs --project p")
	assert.False(t, s.Status(k).Present)
	assert.Empty(t, s.pm.ProcessIDs())
	// The output is closed once the run's exit handler has returned.
	closedOnce(t, out)
	assert.Zero(t, crashes.Load(), "a crash was reported for a run Spawn says never spawned")
}

// A run again after an exit, reaped before its lookup, is handled as
// any exit: backed off and run again, never given up on.
func TestRestart_ARunReapedBeforeItsLookupIsRunAgain(t *testing.T) {
	fakeLookup(t, 2, fmt.Errorf("pid 1: %w", procid.ErrGone))
	tmp := t.TempDir()
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleVM}
	counter, crash := filepath.Join(tmp, "starts"), filepath.Join(tmp, "crash")
	require.NoError(t, s.Spawn(context.Background(), k,
		exec.Command("sh", "-c", "echo start >> "+counter+"; "+untilExists(crash)+"; exit 1"), nil, discardOut()))
	create(t, crash)
	require.Eventually(t, func() bool {
		b, _ := os.ReadFile(counter)
		return strings.Count(string(b), "start") >= 3
	}, eventTimeout, 50*time.Millisecond, "the supervisor gave up after a run reaped before its lookup")
	require.NoError(t, s.Stop(context.Background(), k))
}

// A lookup that fails for any other reason ends the run: Spawn errors,
// the process is stopped, pexec holds no entry and the key is free.
func TestSpawn_ALookupFailureEndsTheRun(t *testing.T) {
	calls := fakeLookup(t, 1, errors.New("sysctl refused"))
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleVM}
	// A duration no other process uses, so pgrep finds only this run.
	arg := fmt.Sprintf("%d.%d", 300+os.Getpid()%97, time.Now().Nanosecond()%1000)
	running := func() bool { return exec.Command("pgrep", "-f", "sleep "+arg+"$").Run() == nil }
	t.Cleanup(func() { _ = exec.Command("pkill", "-f", "sleep "+arg+"$").Run() })

	err := s.Spawn(context.Background(), k, exec.Command("sleep", arg), nil, discardOut())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sysctl refused")
	assert.EqualValues(t, 1, calls.Load())
	require.Eventually(t, func() bool { return !running() },
		eventTimeout, 50*time.Millisecond, "the run outlived its failed lookup")
	assert.Empty(t, s.pm.ProcessIDs())
	assert.False(t, s.Status(k).Present)
}

// A panic while Spawn starts the first run still settles the run's exit
// handler, so it and pexec's goroutine running it end with the run.
func TestSpawn_APanicInTheFirstRunStillSettlesItsExitHandler(t *testing.T) {
	orig := lookupProcess
	t.Cleanup(func() { lookupProcess = orig })
	lookupProcess = func(int) (procid.Process, error) { panic("lookup blew up") }
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleVM}

	func() {
		defer func() { require.Equal(t, "lookup blew up", recover()) }()
		_ = s.Spawn(context.Background(), k, exec.Command("sh", "-c", "exit 1"), nil, discardOut())
	}()

	proc, ok := s.pm.ProcessByID(k.String())
	require.True(t, ok, "the run was never started")
	ended := make(chan struct{})
	go func() { proc.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(eventTimeout):
		t.Fatal("the run's exit handler is still waiting for a Spawn that panicked")
	}
}

// An adopted process that exits while a Spawn takes its key is not
// reported to the exit handler: the key belongs to the new process, even
// when the old one's watcher reaches the lock after the Spawn.
func TestAdopted_AnExitSeenAfterASpawnTookTheKeyIsNotReported(t *testing.T) {
	release := make(chan struct{})
	orig := waitExitFn
	t.Cleanup(func() { waitExitFn = orig })
	waitExitFn = func(p procid.Process) error {
		<-release // the exit is seen only once the spawn holds the key
		return orig(p)
	}

	s := New()
	exits := make(chan Key, 4)
	s.OnAdoptedExit(func(k Key) { exits <- k })
	k := Key{ProjectID: "p", Role: RoleProxy}
	kill := adoptSleep(t, s, k)
	kill()

	require.NoError(t, s.Spawn(context.Background(), k, exec.Command("sleep", "30"), nil, discardOut()))
	t.Cleanup(func() { _ = s.Stop(context.Background(), k) })
	close(release)
	select {
	case got := <-exits:
		t.Fatalf("the old process's exit was reported for %s, which the spawn now holds", got)
	case <-time.After(500 * time.Millisecond):
	}
	assert.True(t, s.Status(k).Running)
}

// keepLogDefaults puts back, when the test ends, the slog default and
// the log package's writer and flags as they are now.
func keepLogDefaults(t *testing.T) {
	t.Helper()
	prev, out, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(out)
		log.SetFlags(flags)
	})
}

// keepLogDefaults leaves the log defaults as the test found them.
func TestKeepLogDefaultsRestoresThem(t *testing.T) {
	keepLogDefaults(t)
	mine := slog.New(slog.NewTextHandler(io.Discard, nil))
	slog.SetDefault(mine)
	log.SetOutput(io.Discard)
	log.SetFlags(log.Lmicroseconds)
	t.Run("captures", func(t *testing.T) {
		keepLogDefaults(t)
		var buf bytes.Buffer
		daemonlog.SetOutput(&buf)
	})
	assert.Same(t, mine, slog.Default())
	assert.Equal(t, io.Discard, log.Writer())
	assert.Equal(t, log.Lmicroseconds, log.Flags())
}

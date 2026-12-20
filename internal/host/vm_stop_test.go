package host

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/guesthost"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/mutagen/mutagentest"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/supervisor"
)

// fakeStopper is a vmStopper that records the poweroff exec and reports the
// VM as running until its List has been polled stopAfter times. If
// execFailFrom is > 0, Exec calls from that call number onward (1-indexed,
// counting the initial poweroff exec) return a non-zero ExitCode — standing
// in for the guest-agent going unreachable once the guest actually halts.
type fakeStopper struct {
	mu           sync.Mutex
	execName     string
	execArgv     []string
	execCalls    int
	execFailFrom int
	listCalls    int
	stopAfter    int
	name         string
}

func (f *fakeStopper) Exec(_ context.Context, name string, argv []string) tart.ExecResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.execName = name
	f.execArgv = argv
	f.execCalls++
	if f.execFailFrom > 0 && f.execCalls >= f.execFailFrom {
		return tart.ExecResult{ExitCode: -1, Stderr: "connection refused: guest agent unreachable"}
	}
	return tart.ExecResult{}
}

func (f *fakeStopper) List(context.Context) ([]tart.VM, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	return []tart.VM{{Name: f.name, Running: f.listCalls < f.stopAfter}}, nil
}

func TestGracefulStopVM_PowersOffAndWaitsForStop(t *testing.T) {
	f := &fakeStopper{name: "proj", stopAfter: 1} // not-running on the first poll
	gracefulStopVM(context.Background(), f, "proj")

	assert.Equal(t, "proj", f.execName)
	assert.Equal(t, []string{"sudo", "systemctl", "poweroff"}, f.execArgv,
		"must ask the guest to power itself off cleanly")
	assert.GreaterOrEqual(t, f.listCalls, 1, "must poll for the VM to actually stop")
}

// If the guest never powers off, gracefulStopVM must still return when its
// grace window elapses — otherwise it would block the stop handler forever
// instead of falling through to the supervisor's force-terminate.
func TestGracefulStopVM_ReturnsOnTimeoutWhenGuestNeverStops(t *testing.T) {
	f := &fakeStopper{name: "proj", stopAfter: 1 << 30} // never reports stopped
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	done := make(chan struct{})
	go func() { gracefulStopVM(ctx, f, "proj"); close(done) }()
	select {
	case <-done:
		// Returned without hanging — the handler proceeds to force-stop.
	case <-time.After(5 * time.Second):
		t.Fatal("gracefulStopVM did not return after its grace window; would block the stop")
	}
}

// The guest-agent (Exec) probe is gracefulStopVM's backstop for a guest
// that has halted while tart list still reports it running: it must return
// promptly, not after the full 45s ShutdownGraceTimeout. This models that:
// List always reports running, but Exec starts failing once the guest halts.
func TestGracefulStopVM_DetectsStopViaExecUnreachable_WhenListLags(t *testing.T) {
	f := &fakeStopper{
		name:         "proj",
		stopAfter:    1 << 30, // tart list never reports stopped
		execFailFrom: 3,       // call 1 = poweroff; probes fail from call 3 onward
	}

	start := time.Now()
	// Generous ceiling well under the 45s cap — if this test needs to wait
	// anywhere near that long, the guest-agent-reachability detection isn't
	// working and gracefulStopVM fell back to spinning on List.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	done := make(chan struct{})
	go func() { gracefulStopVM(ctx, f, "proj"); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("gracefulStopVM did not return once the guest agent became unreachable")
	}
	elapsed := time.Since(start)

	assert.Less(t, elapsed, 5*time.Second,
		"must return promptly on guest-agent unreachability, not loop toward the 45s cap")
	assert.GreaterOrEqual(t, f.execCalls, 5,
		"must require 3 consecutive Exec failures (poweroff + at least 1 success + 3 failures)")
}

// TestShutdownSoftnet_SendsShutdownOnControlSocket locks the invariant
// stopVM depends on to fix the orphan-softnet leak: when the daemon has a
// control socket recorded for a project, shutdownSoftnet must send it a
// "shutdown" control message. softnet is a child `tart run --net-softnet`
// forks internally — not a process the supervisor tracks — so this control
// message, not a process signal, is what actually reaches it at teardown.
func TestShutdownSoftnet_SendsShutdownOnControlSocket(t *testing.T) {
	const projectID = "stop-proj"
	// AF_UNIX sun_path is capped at 104 bytes on Darwin; t.TempDir() nests
	// under this (long) test name and can overflow that under macOS's
	// per-user $TMPDIR (see SoftnetSockDir's doc comment for the same
	// issue in production code). Root at /tmp directly to stay short.
	dir, err := os.MkdirTemp("/tmp", "devm-softnet-shutdown-test")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "c.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	defer ln.Close()

	got := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		line, _ := r.ReadString('\n')
		got <- line
	}()

	softnetState.put(projectID, sock)
	t.Cleanup(func() { softnetState.del(projectID) })

	shutdownSoftnet(context.Background(), projectID)

	select {
	case line := <-got:
		assert.Contains(t, line, `"op":"shutdown"`)
	case <-time.After(5 * time.Second):
		t.Fatal("shutdownSoftnet did not send a shutdown message on the project's control socket")
	}
}

// TestShutdownSoftnet_NoSocketRegistered_NoOp covers the common stopVM
// case: a project whose VM never started (or was already stopped) has no
// softnetState entry. shutdownSoftnet must not dial anything or panic.
func TestShutdownSoftnet_NoSocketRegistered_NoOp(t *testing.T) {
	assert.NotPanics(t, func() {
		shutdownSoftnet(context.Background(), "never-started-proj")
	})
}

// TestVMStop_DropsTheRoutesThatDialTheReleasedIP pins that a stop takes
// out the project's routes along with its IP. The LAN dispatcher routes
// by Host header alone and dials the route's BackendHost, so an exposed
// route left behind would reach whichever project is given the IP next.
func TestVMStop_DropsTheRoutesThatDialTheReleasedIP(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "stop-routes"
	const ip = "127.42.0.7"
	ironProxyState.put(project, projectInfo{ProjectIP: ip})
	t.Cleanup(func() { ironProxyState.del(project) })
	routes := route.New(identity.Prod.TLD)
	require.NoError(t, routes.Apply(project, []route.Route{{Hostname: "web.test", BackendHost: ip, BackendPort: 8080, Project: project, ExposeHost: true}}))
	require.NoError(t, WriteStateSnapshot(identity.Prod, project, StateSnapshot{}))

	binPath := filepath.Join(t.TempDir(), "tart-fake")
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\ncase \"$1\" in\n  list) echo '[]' ;;\nesac\nexit 0\n"), 0o755))
	tr := tart.New()
	tr.Path = binPath
	origStopPhase := mutagenStopPhaseFn
	t.Cleanup(func() { mutagenStopPhaseFn = origStopPhase })
	mutagenStopPhaseFn = func(context.Context, identity.Config, string, bool) error { return nil }
	ops := NewProjectOps(identity.Prod, supervisor.New(), tr, 0, NewProjectLocks(), nil, routes, NewStateCache(), nil)

	require.NoError(t, ops.stopVM(t.Context(), project, false))

	_, ok := routes.LANLookup("web.test")
	assert.False(t, ok, "no LAN route may dial the released IP")
	_, ok = routes.Lookup("web.test", project)
	assert.False(t, ok)
}

// A stop closes every listener the daemon holds for the project.
func TestVMStop_ClosesEveryListener(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "stop-listeners"
	const ip = "127.0.0.1"
	ironProxyState.put(project, projectInfo{ProjectIP: ip})
	t.Cleanup(func() { ironProxyState.del(project) })
	require.NoError(t, WriteStateSnapshot(identity.Prod, project, StateSnapshot{}))
	cfg := identity.Prod
	_, guestCA := newTestCAs(t, cfg)
	routes := route.New(cfg.TLD)
	proxy := NewProxyServer(cfg, routes, guestCA)
	t.Cleanup(proxy.StopAll)
	_, _, err := proxy.StartGuestOriginListeners(project, ip)
	require.NoError(t, err)
	_, _, err = proxy.StartSSHJumpListeners(project, cfg.RuntimeDir(), nil)
	require.NoError(t, err)
	guestAPI, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	guestAPIListeners.Store(project, guestAPI)
	t.Cleanup(func() { closeGuestAPIListener(project) })
	open := openProjectListeners(t, proxy, project)
	require.Len(t, open, 5, "every listener kind is bound before the stop")

	binPath := filepath.Join(t.TempDir(), "tart-fake")
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\ncase \"$1\" in\n  list) echo '[]' ;;\nesac\nexit 0\n"), 0o755))
	tr := tart.New()
	tr.Path = binPath
	origStopPhase := mutagenStopPhaseFn
	t.Cleanup(func() { mutagenStopPhaseFn = origStopPhase })
	mutagenStopPhaseFn = func(context.Context, identity.Config, string, bool) error { return nil }
	ops := NewProjectOps(cfg, supervisor.New(), tr, 0, NewProjectLocks(), proxy, routes, NewStateCache(), nil)

	require.NoError(t, ops.stopVM(t.Context(), project, false))

	assertListenersClosed(t, open)
}

// TestVMStop_DropsRoutesBeforeReleasingTheIP pins the order: the routes
// that dial the project's IP go while ironProxyState still holds the
// IP. The operator releases the address only once the host reports it
// unbound, so no other project can be given the IP while one of those
// routes still points at it.
func TestVMStop_DropsRoutesBeforeReleasingTheIP(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "stop-order"
	const ip = "127.42.0.8"
	ironProxyState.put(project, projectInfo{ProjectIP: ip})
	t.Cleanup(func() { ironProxyState.del(project) })
	routes := route.New(identity.Prod.TLD)
	require.NoError(t, routes.Apply(project, []route.Route{{Hostname: "web.test", BackendHost: ip, BackendPort: 8080, Project: project, ExposeHost: true}}))

	var ipHeld, called bool
	orig := dropUserRoutesFn
	t.Cleanup(func() { dropUserRoutesFn = orig })
	dropUserRoutesFn = func(ctx context.Context, routes *route.Routes, proxy *ProxyServer, project string) error {
		called = true
		info, _ := ironProxyState.get(project)
		ipHeld = info.ProjectIP == ip
		return orig(ctx, routes, proxy, project)
	}

	binPath := filepath.Join(t.TempDir(), "tart-fake")
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\ncase \"$1\" in\n  list) echo '[]' ;;\nesac\nexit 0\n"), 0o755))
	tr := tart.New()
	tr.Path = binPath
	origStopPhase := mutagenStopPhaseFn
	t.Cleanup(func() { mutagenStopPhaseFn = origStopPhase })
	mutagenStopPhaseFn = func(context.Context, identity.Config, string, bool) error { return nil }
	ops := NewProjectOps(identity.Prod, supervisor.New(), tr, 0, NewProjectLocks(), nil, routes, NewStateCache(), nil)

	require.NoError(t, ops.stopVM(t.Context(), project, false))

	require.True(t, called)
	assert.True(t, ipHeld, "the routes go before the IP is released")
	info, _ := ironProxyState.get(project)
	assert.Empty(t, info.ProjectIP)
}

// TestVMStop_HungFlushDoesNotHoldTheLock is N6's stalled guest agent
// meeting `devm stop`: the stop's flush ends when the session stops
// making progress, the stop goes on, and the project lock is free once
// it returns.
func TestVMStop_HungFlushDoesNotHoldTheLock(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "stop-hung-flush"
	sc := &scriptedCLI{
		listSessions: []mutagen.SyncSession{mutagentest.Labelled(project, "app", mutagen.SyncSession{ID: "s1", Name: mutagen.SessionName(project, "app"), Status: "watching", BetaHost: guesthost.For(project)})},
		flushBlocks:  true,
		flush:        mutagen.FlushLimits{Stall: 100 * time.Millisecond, Total: time.Minute, Poll: 10 * time.Millisecond},
	}
	origStopPhase := mutagenStopPhaseFn
	t.Cleanup(func() { mutagenStopPhaseFn = origStopPhase })
	mutagenStopPhaseFn = func(ctx context.Context, _ identity.Config, projectID string, vmRunning bool) error {
		return StopPhase(ctx, sc.build(), projectID, vmRunning)
	}

	tr := runningThenGoneTart(t, project)
	locks := NewProjectLocks()
	ops := NewProjectOps(identity.Prod, supervisor.New(), tr, 0, locks, nil, route.New(identity.Prod.TLD), NewStateCache(), nil)

	require.NoError(t, runWithin(t, 10*time.Second, func() error {
		return ops.stopVM(t.Context(), project, false)
	}))
	assert.Equal(t, []string{"s1"}, sc.flushCalls)
	assert.Equal(t, []string{"s1"}, sc.pauseCalls, "the stop goes on past the stalled flush")
	unlock, ok := locks.TryLock(project)
	require.True(t, ok, "the project lock is free once the stop returns")
	unlock()
}

// The stop's flush ends with its request: a client that gives up does
// not leave the daemon flushing under the project lock.
func TestVMStop_FlushEndsWithTheRequest(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "stop-cancelled"
	sc := &scriptedCLI{
		listSessions: []mutagen.SyncSession{mutagentest.Labelled(project, "app", mutagen.SyncSession{ID: "s1", Name: mutagen.SessionName(project, "app"), Status: "watching", BetaHost: guesthost.For(project)})},
		flushBlocks:  true,
		flush:        mutagen.FlushLimits{Stall: time.Minute, Total: time.Minute, Poll: time.Minute},
	}
	origStopPhase := mutagenStopPhaseFn
	t.Cleanup(func() { mutagenStopPhaseFn = origStopPhase })
	mutagenStopPhaseFn = func(ctx context.Context, _ identity.Config, projectID string, vmRunning bool) error {
		return StopPhase(ctx, sc.build(), projectID, vmRunning)
	}
	tr := runningThenGoneTart(t, project)
	locks := NewProjectLocks()
	ops := NewProjectOps(identity.Prod, supervisor.New(), tr, 0, locks, nil, route.New(identity.Prod.TLD), NewStateCache(), nil)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	require.NoError(t, runWithin(t, 10*time.Second, func() error {
		_ = ops.stopVM(ctx, project, false)
		return nil
	}))
	unlock, ok := locks.TryLock(project)
	require.True(t, ok, "the project lock is free once the stop returns")
	unlock()
}

// TestVMStop_HungPauseDoesNotHoldTheLock: a pause whose guest agent
// never answers (behind a hung resume, mutagen's session lock is held)
// ends at the host's deadline, and the project lock is free once the
// stop returns.
func TestVMStop_HungPauseDoesNotHoldTheLock(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "stop-hung-pause"
	sc := &scriptedCLI{
		listSessions:  []mutagen.SyncSession{mutagentest.Labelled(project, "app", mutagen.SyncSession{ID: "s1", Name: mutagen.SessionName(project, "app"), Paused: true, BetaHost: guesthost.For(project)})},
		controlBlocks: true,
		control:       100 * time.Millisecond,
	}
	origStopPhase := mutagenStopPhaseFn
	t.Cleanup(func() { mutagenStopPhaseFn = origStopPhase })
	mutagenStopPhaseFn = func(ctx context.Context, _ identity.Config, projectID string, vmRunning bool) error {
		return StopPhase(ctx, sc.build(), projectID, vmRunning)
	}
	tr := runningThenGoneTart(t, project)
	locks := NewProjectLocks()
	ops := NewProjectOps(identity.Prod, supervisor.New(), tr, 0, locks, nil, route.New(identity.Prod.TLD), NewStateCache(), nil)

	require.NoError(t, runWithin(t, 10*time.Second, func() error {
		return ops.stopVM(t.Context(), project, false)
	}))
	assert.Equal(t, []string{"s1"}, sc.pauseCalls)
	unlock, ok := locks.TryLock(project)
	require.True(t, ok, "the project lock is free once the stop returns")
	unlock()
}

// A stop whose client has gone (Ctrl-C, or the CLI's own timeout) still
// powers the guest off from the inside and drops the project's routes:
// once the stop has begun tearing the project down, it finishes with
// its own bounds, because `tart stop` alone crashes the guest.
func TestVMStop_FinishesGracefullyAfterTheClientIsGone(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "stop-client-gone"
	logPath := filepath.Join(t.TempDir(), "tart-log")
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{Stdout: map[string]string{"list": "[]\n"}, LogPath: logPath})
	origStopPhase := mutagenStopPhaseFn
	t.Cleanup(func() { mutagenStopPhaseFn = origStopPhase })
	mutagenStopPhaseFn = func(ctx context.Context, _ identity.Config, _ string, _ bool) error { return ctx.Err() }
	var routesCtxErr error
	origDrop := dropUserRoutesFn
	t.Cleanup(func() { dropUserRoutesFn = origDrop })
	dropUserRoutesFn = func(ctx context.Context, _ *route.Routes, _ *ProxyServer, _ string) error {
		routesCtxErr = ctx.Err()
		return nil
	}
	ops := NewProjectOps(identity.Prod, supervisor.New(), tr, 0, NewProjectLocks(), nil, route.New(identity.Prod.TLD), NewStateCache(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, ops.stopVM(ctx, project, false))

	log, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Contains(t, string(log), "exec "+project+" sudo systemctl poweroff", "the guest powers itself off")
	assert.NoError(t, routesCtxErr, "the routes are dropped with a live context")
}

// runningThenGoneTart is a fake tart whose first `list` reports project
// running, as stopVM's check before its flush sees it, and every later
// one reports it gone, so gracefulStopVM's poll returns at once.
func runningThenGoneTart(t *testing.T, project string) *tart.Tart {
	t.Helper()
	dir := t.TempDir()
	seen := filepath.Join(dir, "listed")
	script := fmt.Sprintf(`#!/bin/sh
case "$1" in
  list)
    if [ -e %[1]q ]; then echo '[]'; else touch %[1]q; echo '[{"Name":%[2]q,"State":"running"}]'; fi ;;
esac
exit 0
`, seen, project)
	bin := filepath.Join(dir, "tart-fake")
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))
	tr := tart.New()
	tr.Path = bin
	return tr
}

// A stop whose VM tart already reports not running (stopped or crashed
// outside devm) pauses its sessions without a flush, and logs that as
// the expected case, not as an error.
func TestVMStop_VMNotRunningPausesWithoutAFlush(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "stop-vm-gone"
	errs := captureDaemonErrors(t)
	sc := &scriptedCLI{
		listSessions: []mutagen.SyncSession{mutagentest.Labelled(project, "app", mutagen.SyncSession{ID: "s1", Name: mutagen.SessionName(project, "app"), Status: "disconnected", BetaHost: guesthost.For(project)})},
	}
	origStopPhase := mutagenStopPhaseFn
	t.Cleanup(func() { mutagenStopPhaseFn = origStopPhase })
	mutagenStopPhaseFn = func(ctx context.Context, _ identity.Config, projectID string, vmRunning bool) error {
		return StopPhase(ctx, sc.build(), projectID, vmRunning)
	}
	bin := filepath.Join(t.TempDir(), "tart-fake")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\ncase \"$1\" in\n  list) echo '[]' ;;\nesac\nexit 0\n"), 0o755))
	tr := tart.New()
	tr.Path = bin
	ops := NewProjectOps(identity.Prod, supervisor.New(), tr, 0, NewProjectLocks(), nil, route.New(identity.Prod.TLD), NewStateCache(), nil)

	require.NoError(t, ops.stopVM(t.Context(), project, false))
	assert.Empty(t, sc.resumeCalls)
	assert.Empty(t, sc.flushCalls)
	assert.Equal(t, []string{"s1"}, sc.pauseCalls)
	assert.NotContains(t, errs.String(), "mutagen stop", "the VM being gone is not an error")
}

// When tart cannot be asked whether the VM runs, the stop's flush is
// tried anyway, and tart's failure is logged.
func TestVMStop_FlushesWhenTartFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "stop-tart-fails"
	errs := captureDaemonErrors(t)
	sc := &scriptedCLI{
		listSessions: []mutagen.SyncSession{mutagentest.Labelled(project, "app", mutagen.SyncSession{ID: "s1", Name: mutagen.SessionName(project, "app"), Status: "watching", BetaHost: guesthost.For(project)})},
	}
	origStopPhase := mutagenStopPhaseFn
	t.Cleanup(func() { mutagenStopPhaseFn = origStopPhase })
	mutagenStopPhaseFn = func(ctx context.Context, _ identity.Config, projectID string, vmRunning bool) error {
		return StopPhase(ctx, sc.build(), projectID, vmRunning)
	}
	dir := t.TempDir()
	seen := filepath.Join(dir, "listed")
	bin := filepath.Join(dir, "tart-fake")
	require.NoError(t, os.WriteFile(bin, []byte(fmt.Sprintf(`#!/bin/sh
case "$1" in
  list)
    if [ -e %[1]q ]; then echo '[]'; else touch %[1]q; echo boom >&2; exit 1; fi ;;
esac
exit 0
`, seen)), 0o755))
	tr := tart.New()
	tr.Path = bin
	ops := NewProjectOps(identity.Prod, supervisor.New(), tr, 0, NewProjectLocks(), nil, route.New(identity.Prod.TLD), NewStateCache(), nil)

	require.NoError(t, ops.stopVM(t.Context(), project, false))
	assert.Equal(t, []string{"s1"}, sc.flushCalls)
	assert.Contains(t, errs.String(), "stop "+project+": tart list")
}

// stopVMTestOps returns project operations over sup and tr whose
// mutagen stop phase does nothing, for a test of the VM stop itself.
func stopVMTestOps(t *testing.T, sup *supervisor.Supervisor, tr *tart.Tart) *ProjectOps {
	t.Helper()
	orig := mutagenStopPhaseFn
	t.Cleanup(func() { mutagenStopPhaseFn = orig })
	mutagenStopPhaseFn = func(context.Context, identity.Config, string, bool) error { return nil }
	return NewProjectOps(identity.Prod, sup, tr, 0, NewProjectLocks(), nil, nil, NewStateCache(), nil)
}

// TestVMStop_WithVMName_PowersOffGuest verifies the stop shuts the guest
// down cleanly from the inside (`tart exec <name> sudo systemctl poweroff`)
// before the supervisor force-terminates it — `tart stop` crashes the guest
// (cirruslabs/tart#582, #659), leaving docker `--restart` containers stuck
// "created" and dropping in-flight disk writes across a restart.
func TestVMStop_WithVMName_PowersOffGuest(t *testing.T) {
	// Record tart invocations. `list` reports no running VM so the graceful
	// stop's poll returns immediately; other calls are logged.
	logPath := filepath.Join(t.TempDir(), "tart-log")
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{Stdout: map[string]string{"list": "[]\n"}, LogPath: logPath})
	ops := stopVMTestOps(t, supervisor.New(), tr)

	require.NoError(t, ops.stopVM(t.Context(), "proj-a", false))

	logBytes, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Contains(t, string(logBytes), "exec proj-a sudo systemctl poweroff",
		"the stop must power the guest off from the inside for a clean shutdown")
}

// TestVMStop_RemovesSoftnetState verifies the stop clears the daemon's
// softnetState entry for the project. softnetClient is stateless — it
// dials fresh per call rather than holding a persistent connection to
// the control socket — so teardown is just dropping the daemon's record
// of the socket path.
func TestVMStop_RemovesSoftnetState(t *testing.T) {
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{Stdout: map[string]string{"list": "[]\n"}})
	ops := stopVMTestOps(t, supervisor.New(), tr)
	softnetState.put("proj-stop-sn", "/tmp/does-not-matter.sock")
	t.Cleanup(func() { softnetState.del("proj-stop-sn") })

	require.NoError(t, ops.stopVM(t.Context(), "proj-stop-sn", false))

	_, ok := softnetState.get("proj-stop-sn")
	assert.False(t, ok, "the stop must clear the softnet control-socket record")
}

// TestVMStop_NotFound verifies the stop is idempotent for an unknown
// project (supervisor has no entry to stop): both the iron-proxy and VM
// stops treat supervisor.ErrNotFound as success, so stopping a project
// that was never started, or stopping it again, is silent.
func TestVMStop_NotFound(t *testing.T) {
	// `list` reports no running VM so the graceful stop's poll returns at
	// once; everything else is a harmless no-op.
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{Stdout: map[string]string{"list": "[]\n"}})
	ops := stopVMTestOps(t, supervisor.New(), tr)

	require.NoError(t, ops.stopVM(t.Context(), "nonexistent-project", false))
}

// A stop that could not end the VM process fails with the reason, and
// the teardown carries it in its result.
func TestVMStop_FailureCarriesTheReason(t *testing.T) {
	origStop := stopVMProcessFn
	t.Cleanup(func() { stopVMProcessFn = origStop })
	stopVMProcessFn = func(context.Context, *supervisor.Supervisor, vmStopper, string) error {
		return errors.New("kill: operation not permitted")
	}
	t.Setenv("HOME", t.TempDir())
	ops := stopVMTestOps(t, supervisor.New(), tart.New())

	err := ops.stopVM(t.Context(), "proj-stuck", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kill: operation not permitted")
}

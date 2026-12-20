package orchestrator

import (
	"net"
	"net/http"
	"os"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/daemon/daemontest"
	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// startHandshakeDaemon spins up a real operator.Server on a temp
// Unix socket, and points
// $HOME at a temp dir so identity.Prod.SocketPath() (and therefore
// RunStatus's internal client.New()) resolves to it.
// /handshake serves proxy health from the StateCache, so project "x"
// is seeded as a known project with
// a missing iron-proxy — matching what a real daemon's watchdog
// warmup would already have reconciled for a project that has run
// before but has nothing healthy to report. Its host reports x's VM
// running when running is set, stopped otherwise. Returns a cleanup
// func.
func startHandshakeDaemon(t *testing.T, running bool) func() {
	t.Helper()
	// Unix domain socket paths are capped at ~104 bytes on macOS/BSD;
	// t.TempDir() nests too deep once "Library/Application
	// Support/devm/devm.sock" is appended. Use a short /tmp-rooted dir
	// instead.
	rtDir, err := os.MkdirTemp("/tmp", "devm-rt-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(rtDir) })
	t.Setenv("HOME", rtDir)

	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)
	cache := host.NewStateCache()
	cache.SetBuild(wire.Build{Version: "test"})
	cache.AddProject("x")
	cache.SetIronProxyHealth("x", wire.ProxyHealth{Status: wire.ProxyMissing})
	srv, ops := daemontest.New(t, identity.Prod, cache.Global().Build, cache, route.New(identity.Prod.TLD))
	ops.Running = running

	ln, err := srv.Listen()
	require.NoError(t, err)
	stop := srv.ServeForTest(t, ln)

	return stop
}

// TestRunStatus_StoppedVM_ProxyHealthNil proves the bug fix: with a
// reachable daemon that WOULD answer /handshake (it isn't unreachable
// — that's a separate nil-ProxyHealth path covered by
// TestRunStatus_RoutingZeroWhenDaemonUnreachable), a stopped-VM
// project still leaves res.ProxyHealth nil. Before the fix, RunStatus
// called Handshake unconditionally and this would have been non-nil
// (ProxyMissing), incorrectly triggering the `devm status` exit-4
// path for a VM that was never expected to have a live proxy.
func TestRunStatus_StoppedVM_ProxyHealthNil(t *testing.T) {
	cleanup := startHandshakeDaemon(t, false)
	defer cleanup()

	res, err := RunStatus(identity.Prod, "x", "/tmp/fake", "test-fp")
	require.NoError(t, err)
	assert.Equal(t, "stopped", res.State)
	assert.Nil(t, res.ProxyHealth)
}

// TestRunStatus_RunningVM_MissingProxySet proves the running-VM path
// is unaffected: a running-VM project with no adopted iron-proxy still
// gets a non-nil ProxyHealth (MISSING), same as before the fix.
func TestRunStatus_RunningVM_MissingProxySet(t *testing.T) {
	cleanup := startHandshakeDaemon(t, true)
	defer cleanup()

	res, err := RunStatus(identity.Prod, "x", "/tmp/fake", "test-fp")
	require.NoError(t, err)
	assert.Equal(t, "running", res.State)
	require.NotNil(t, res.ProxyHealth)
	assert.Equal(t, wire.ProxyMissing, res.ProxyHealth.Status)
	require.NotNil(t, res.Egress)
	assert.Equal(t, "restricted", res.Egress.GetPolicy())
	assert.Nil(t, res.EgressError)
}

// startStatusAllDaemon spins up a real operator.Server whose host
// summarizes cache for /status/all, on identity.Prod's socket
// path (so RunStatus's internal client.New() finds it).
// Mirrors startHandshakeDaemon's pattern. Returns a cleanup func.
func startStatusAllDaemon(t *testing.T, cache *host.StateCache) func() {
	t.Helper()
	rtDir, err := os.MkdirTemp("/tmp", "devm-rt-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(rtDir) })
	t.Setenv("HOME", rtDir)

	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)
	srv, _ := daemontest.New(t, identity.Prod, cache.Global().Build, cache, route.New(identity.Prod.TLD))

	ln, err := srv.Listen()
	require.NoError(t, err)
	stop := srv.ServeForTest(t, ln)

	return stop
}

// TestStatus_ProxyHealthyReflectsPerProjectListenerHealth pins that
// the aggregate proxy_healthy is derived from the per-project
// ProxyListenerHealth signals, not the old boot-time boolean: one
// running project healthy, one running project unhealthy → overall
// false, naming the unhealthy one.
func TestStatus_ProxyHealthyReflectsPerProjectListenerHealth(t *testing.T) {
	cache := host.NewStateCache()
	cache.AddProject("proj-a")
	cache.SetVMState("proj-a", host.VMRunning)
	cache.SetProxyListenerHealth("proj-a", true)
	cache.AddProject("proj-b")
	cache.SetVMState("proj-b", host.VMRunning)
	cache.SetProxyListenerHealth("proj-b", false)
	cleanup := startStatusAllDaemon(t, cache)
	defer cleanup()

	res, err := RunStatus(identity.Prod, "x", "/tmp/fake", "test-fp")
	require.NoError(t, err)
	assert.False(t, res.ProxyHealthy)
	assert.Contains(t, res.ProxyError, "proj-b")
}

// TestStatus_ProxyHealthyTrueWhenNoRunningProjects proves the
// aggregate is vacuously true when the cache has no running projects
// — nothing to be unhealthy about.
func TestStatus_ProxyHealthyTrueWhenNoRunningProjects(t *testing.T) {
	cache := host.NewStateCache()
	cache.AddProject("proj-a")
	cache.SetVMState("proj-a", host.VMStopped)
	cleanup := startStatusAllDaemon(t, cache)
	defer cleanup()

	res, err := RunStatus(identity.Prod, "x", "/tmp/fake", "test-fp")
	require.NoError(t, err)
	assert.True(t, res.ProxyHealthy)
	assert.Empty(t, res.ProxyError)
}

// TestStatus_ProxyHealthyTrueWhenAllRunningHealthy proves the
// aggregate is true, with no error, when every running project's
// listener pair is healthy.
func TestStatus_ProxyHealthyTrueWhenAllRunningHealthy(t *testing.T) {
	cache := host.NewStateCache()
	cache.AddProject("proj-a")
	cache.SetVMState("proj-a", host.VMRunning)
	cache.SetProxyListenerHealth("proj-a", true)
	cache.AddProject("proj-b")
	cache.SetVMState("proj-b", host.VMRunning)
	cache.SetProxyListenerHealth("proj-b", true)
	cleanup := startStatusAllDaemon(t, cache)
	defer cleanup()

	res, err := RunStatus(identity.Prod, "x", "/tmp/fake", "test-fp")
	require.NoError(t, err)
	assert.True(t, res.ProxyHealthy)
	assert.Empty(t, res.ProxyError)
}

// TestRunStatus_MutagenHealthPropagatesForCurrentProject proves
// RunStatus picks this project's own MutagenHealth verdict out of
// /status/all's cross-project rows (project "x"), ignoring other
// projects' rows.
func TestRunStatus_MutagenHealthPropagatesForCurrentProject(t *testing.T) {
	cache := host.NewStateCache()
	cache.AddProject("x")
	cache.SetVMState("x", host.VMRunning)
	cache.SetMutagenSessionHealth("x", "repo", host.MutagenSessionHealth{State: wire.MutagenDead, Reason: "missing"})
	cache.AddProject("other-proj")
	cache.SetVMState("other-proj", host.VMRunning)
	cache.SetMutagenSessionHealth("other-proj", "repo", host.MutagenSessionHealth{State: wire.MutagenOK})
	cleanup := startStatusAllDaemon(t, cache)
	defer cleanup()

	res, err := RunStatus(identity.Prod, "x", "/tmp/fake", "test-fp")
	require.NoError(t, err)
	require.NotNil(t, res.MutagenHealth)
	assert.Equal(t, wire.MutagenDead, res.MutagenHealth.State)
	require.Contains(t, res.MutagenHealth.Sessions, "repo")
	assert.Equal(t, wire.MutagenDead, res.MutagenHealth.Sessions["repo"].State)
	assert.Equal(t, "missing", res.MutagenHealth.Sessions["repo"].Reason)
}

// TestRunStatus_MutagenHealthNilWhenUntracked proves res.MutagenHealth
// stays nil rather than claiming a verdict when the cache has never
// recorded one for this project.
func TestRunStatus_MutagenHealthNilWhenUntracked(t *testing.T) {
	cache := host.NewStateCache()
	cache.AddProject("x")
	cache.SetVMState("x", host.VMRunning)
	cleanup := startStatusAllDaemon(t, cache)
	defer cleanup()

	res, err := RunStatus(identity.Prod, "x", "/tmp/fake", "test-fp")
	require.NoError(t, err)
	assert.Nil(t, res.MutagenHealth)
}

// With the daemon gone, status says so: what the host knows comes only
// from the daemon.
func TestRunStatus_DaemonDown(t *testing.T) {
	// HOME at a short tmpdir: identity.Prod.SocketPath() names no
	// socket, whether or not a real daemon runs on this machine.
	home, err := os.MkdirTemp("/tmp", "devm-status-down-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)

	_, err = RunStatus(identity.Prod, "x", "/tmp/fake", "test-fp")
	var down *client.DaemonDownError
	require.ErrorAs(t, err, &down)
}

// A running VM whose egress policy the daemon cannot report shows why,
// rather than leaving the egress line out.
func TestRunStatus_EgressFailureIsShown(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "devm-status-eg-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)

	mux := http.NewServeMux()
	mux.HandleFunc("/project/status", func(w http.ResponseWriter, _ *http.Request) {
		body, err := protojson.Marshal(&hostv1.ProjectStatusResponse{SandboxState: hostv1.SandboxState_SANDBOX_STATE_RUNNING})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(body)
	})
	mux.HandleFunc("/project/egress-status", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "egress state lost", http.StatusInternalServerError)
	})
	ln, err := net.Listen("unix", identity.Prod.SocketPath())
	require.NoError(t, err)
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	res, err := RunStatus(identity.Prod, "x", "/tmp/fake", "test-fp")
	require.NoError(t, err)
	assert.Equal(t, "running", res.State)
	assert.Nil(t, res.Egress)
	require.NotNil(t, res.EgressError)
	assert.Contains(t, *res.EgressError, "egress state lost")
	assert.Contains(t, FormatStatusText(res), "  egress:  unknown: project/egress-status: status 500: egress state lost\n")
	assert.Contains(t, FormatStatusJSON(res), `"egress_error": "project/egress-status: status 500: egress state lost"`)
}

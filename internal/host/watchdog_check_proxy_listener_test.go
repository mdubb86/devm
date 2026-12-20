package host

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
)

// withNoProxyListenerRetryDelay swaps the retry sleep for an instant
// no-op for the duration of the test, so the 500ms production delay
// doesn't slow the suite down.
func withNoProxyListenerRetryDelay(t *testing.T) {
	t.Helper()
	orig := proxyListenerSleep
	proxyListenerSleep = func(time.Duration) {}
	t.Cleanup(func() { proxyListenerSleep = orig })
}

func TestProxyListenerCheck_HealthyReturnsNoDrift(t *testing.T) {
	withNoProxyListenerRetryDelay(t)
	cache := NewStateCache()
	cache.AddProject("proj-a")
	cache.SetVMState("proj-a", VMRunning)
	respawnCalls := 0
	fake := &fakeGroundTruth{
		Projects: []string{"proj-a"},
		ProxyListenerHealthFn: func(ctx context.Context, projectID string) bool {
			return true
		},
		RespawnProxyListenersFn: func(ctx context.Context, projectID string) error {
			respawnCalls++
			return nil
		},
	}
	check := NewProxyListenerCheck()
	drifted, err := check.Run(context.Background(), cache, fake)
	require.NoError(t, err)
	assert.False(t, drifted)
	assert.Equal(t, 0, respawnCalls)
	row, _ := cache.ProjectRow("proj-a")
	assert.True(t, row.ProxyListenerHealth)
}

func TestProxyListenerCheck_UnhealthyTriggersRespawn(t *testing.T) {
	withNoProxyListenerRetryDelay(t)
	cache := NewStateCache()
	cache.AddProject("proj-a")
	cache.SetVMState("proj-a", VMRunning)
	respawnCalls := 0
	fake := &fakeGroundTruth{
		Projects: []string{"proj-a"},
		ProxyListenerHealthFn: func(ctx context.Context, projectID string) bool {
			return false
		},
		RespawnProxyListenersFn: func(ctx context.Context, projectID string) error {
			respawnCalls++
			return nil
		},
	}
	check := NewProxyListenerCheck()
	drifted, err := check.Run(context.Background(), cache, fake)
	require.NoError(t, err)
	assert.True(t, drifted)
	assert.Equal(t, 1, respawnCalls)
	row, _ := cache.ProjectRow("proj-a")
	assert.False(t, row.ProxyListenerHealth)
}

func TestProxyListenerCheck_TransportBlipRetryTolerant(t *testing.T) {
	withNoProxyListenerRetryDelay(t)
	cache := NewStateCache()
	cache.AddProject("proj-a")
	cache.SetVMState("proj-a", VMRunning)
	calls := 0
	respawnCalls := 0
	fake := &fakeGroundTruth{
		Projects: []string{"proj-a"},
		ProxyListenerHealthFn: func(ctx context.Context, projectID string) bool {
			calls++
			return calls > 1
		},
		RespawnProxyListenersFn: func(ctx context.Context, projectID string) error {
			respawnCalls++
			return nil
		},
	}
	check := NewProxyListenerCheck()
	drifted, err := check.Run(context.Background(), cache, fake)
	require.NoError(t, err)
	assert.False(t, drifted, "one bad probe followed by a good probe must not trigger respawn")
	assert.Equal(t, 2, calls, "expected a retry probe after the first failure")
	assert.Equal(t, 0, respawnCalls)
	row, _ := cache.ProjectRow("proj-a")
	assert.True(t, row.ProxyListenerHealth, "final (post-retry) result must be recorded")
}

func TestProxyListenerCheck_SkipsNonRunningProjects(t *testing.T) {
	withNoProxyListenerRetryDelay(t)
	cache := NewStateCache()
	cache.AddProject("proj-running")
	cache.SetVMState("proj-running", VMRunning)
	cache.AddProject("proj-stopped")
	cache.SetVMState("proj-stopped", VMStopped)
	probed := []string{}
	fake := &fakeGroundTruth{
		Projects: []string{"proj-running", "proj-stopped"},
		ProxyListenerHealthFn: func(ctx context.Context, projectID string) bool {
			probed = append(probed, projectID)
			return true
		},
	}
	check := NewProxyListenerCheck()
	drifted, err := check.Run(context.Background(), cache, fake)
	require.NoError(t, err)
	assert.False(t, drifted)
	assert.Equal(t, []string{"proj-running"}, probed)
	stoppedRow, _ := cache.ProjectRow("proj-stopped")
	assert.False(t, stoppedRow.ProxyListenerHealth, "non-running project must not be probed or updated")
}

func TestProxyListenerCheck_RespawnFollowedByHealthProbeUpdatesCache(t *testing.T) {
	withNoProxyListenerRetryDelay(t)
	cache := NewStateCache()
	cache.AddProject("proj-a")
	cache.SetVMState("proj-a", VMRunning)
	calls := 0
	respawnCalls := 0
	fake := &fakeGroundTruth{
		Projects: []string{"proj-a"},
		ProxyListenerHealthFn: func(ctx context.Context, projectID string) bool {
			calls++
			// 1: initial probe, 2: retry probe — both unhealthy.
			// 3: post-respawn re-probe — healthy, listener self-healed.
			return calls >= 3
		},
		RespawnProxyListenersFn: func(ctx context.Context, projectID string) error {
			respawnCalls++
			return nil
		},
	}
	check := NewProxyListenerCheck()
	drifted, err := check.Run(context.Background(), cache, fake)
	require.NoError(t, err)
	assert.True(t, drifted, "a respawn happened this tick, so drift is still reported")
	assert.Equal(t, 1, respawnCalls)
	assert.Equal(t, 3, calls, "expected initial probe, retry probe, and post-respawn re-probe")
	row, _ := cache.ProjectRow("proj-a")
	assert.True(t, row.ProxyListenerHealth, "cache must reflect the post-respawn healthy re-probe")
}

// A failed respawn is logged once, with the project, and is not the
// pass's failure.
func TestProxyListenerCheck_RespawnFailureIsLoggedAndCacheReflectsObserved(t *testing.T) {
	withNoProxyListenerRetryDelay(t)
	records := captureRecords(t)
	cache := NewStateCache()
	cache.AddProject("proj-a")
	cache.SetVMState("proj-a", VMRunning)
	fake := &fakeGroundTruth{
		Projects: []string{"proj-a"},
		ProxyListenerHealthFn: func(ctx context.Context, projectID string) bool {
			return false
		},
		RespawnProxyListenersFn: func(ctx context.Context, projectID string) error {
			return errRespawnFailed
		},
	}
	check := NewProxyListenerCheck()
	drifted, err := check.Run(context.Background(), cache, fake)
	assert.True(t, drifted)
	require.NoError(t, err)
	assert.Equal(t, []string{"proj-a"}, projectsOf(t, records(), "watchdog: drift on proxy-listener for proj-a: repair failed"))
	row, _ := cache.ProjectRow("proj-a")
	assert.False(t, row.ProxyListenerHealth, "cache must reflect observed reality even when repair failed")
}

// A destroy that completes while the check probes the listener removes
// the row; the check's write afterwards must not bring it back.
func TestProxyListenerCheck_RowRemovedDuringProbe_NotRecreated(t *testing.T) {
	withNoProxyListenerRetryDelay(t)
	cache := NewStateCache()
	cache.AddProject("proj-a")
	cache.SetVMState("proj-a", VMRunning)
	fake := &fakeGroundTruth{
		Projects: []string{"proj-a"},
		ProxyListenerHealthFn: func(ctx context.Context, projectID string) bool {
			cache.RemoveProject(projectID)
			return true
		},
	}
	_, err := NewProxyListenerCheck().Run(context.Background(), cache, fake)
	require.NoError(t, err)
	_, ok := cache.ProjectRow("proj-a")
	assert.False(t, ok, "the check must not re-create a row a destroy removed")
}

// The host's check reaches devm serve through softnet's ingress on the
// project's address, not through any browser listener: there is none
// here, and the project is healthy.
func TestProxyListenerCheck_ProbesSoftnetDirectly(t *testing.T) {
	withNoProxyListenerRetryDelay(t)
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Config{Name: "devm-test-softnetprobe", TLD: "test"}

	var gotHost, gotPath string
	serve := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotPath = r.Host, r.URL.Path
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(serve.Close)
	origPort := proxyListenerProbePort
	proxyListenerProbePort = serve.Listener.Addr().(*net.TCPAddr).Port
	t.Cleanup(func() { proxyListenerProbePort = origPort })

	origStore := ironProxyState
	ironProxyState = newIronProxyStore()
	t.Cleanup(func() { ironProxyState = origStore })
	ironProxyState.put("p", projectInfo{ProjectIP: "127.0.0.1"})
	require.NoError(t, WriteStateSnapshot(cfg, "p", StateSnapshot{}))

	cache := NewStateCache()
	cache.AddProject("p")
	cache.SetVMState("p", VMRunning)
	gt := &RealGroundTruth{Cfg: cfg, Locks: NewProjectLocks()}

	drifted, err := NewProxyListenerCheck().Run(context.Background(), cache, gt)
	require.NoError(t, err)
	assert.False(t, drifted)
	row, _ := cache.ProjectRow("p")
	assert.True(t, row.ProxyListenerHealth)
	assert.Equal(t, "_devm.p.test", gotHost)
	assert.Equal(t, "/v1/health", gotPath)
}

// A respawn rebinds the host's own listeners and pushes their fresh
// ports to softnet; the browser listeners are the operator's.
func TestRespawnProxyListeners_RebindsHostGroupsOnly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Config{Name: "devm-test-hostgroups", TLD: "test"}
	_, guestCA := newTestCAs(t, identity.Prod)

	origIron, origSoftnet := ironProxyState, softnetState
	ironProxyState, softnetState = newIronProxyStore(), newSoftnetStore()
	t.Cleanup(func() { ironProxyState, softnetState = origIron, origSoftnet })

	const project = "proj-hostgroups"
	proxy := NewProxyServer(cfg, route.New(cfg.TLD), guestCA)
	t.Cleanup(func() { proxy.StopProjectListeners(project) })
	gh0, ghs0, err := proxy.StartGuestOriginListeners(project, "127.0.0.1")
	require.NoError(t, err)
	ironProxyState.put(project, projectInfo{ProjectIP: "127.0.0.1", GuestHTTPPort: gh0, GuestHTTPSPort: ghs0})
	require.NoError(t, WriteStateSnapshot(cfg, project, StateSnapshot{}))

	dir, err := os.MkdirTemp("/tmp", "hostgroups-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "softnet.sock")
	pushed := recordingSoftnet(t, sock)
	softnetState.put(project, sock)

	old := openProjectListeners(t, proxy, project)
	require.Len(t, old, 2)

	gt := &RealGroundTruth{Cfg: cfg, Proxy: proxy, Locks: NewProjectLocks()}
	require.NoError(t, gt.RespawnProxyListeners(context.Background(), project))

	assertListenersClosed(t, old)
	fresh := openProjectListeners(t, proxy, project)
	assert.ElementsMatch(t, []string{"guest http", "guest https"}, keysOf(fresh))
	info, ok := ironProxyState.get(project)
	require.True(t, ok)
	assert.NotEqual(t, gh0, info.GuestHTTPPort)
	assert.NotEqual(t, ghs0, info.GuestHTTPSPort)

	line := mustRecv(t, pushed, project)
	assert.Contains(t, line, `"policy":"FORWARDING"`)
	assert.Contains(t, line, `"guest_http":"`+ironProxyListenAddr(info.GuestHTTPPort)+`"`)
}

func keysOf(m map[string]net.Listener) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

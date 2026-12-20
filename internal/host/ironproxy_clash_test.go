package host

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/softnet"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/mdubb86/devm/internal/wire"
)

// holdUDP holds a UDP socket on a free loopback port for the test.
func holdUDP(t *testing.T) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", net.JoinHostPort(softnet.HostLoopIP, "0"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close() })
	return pc.LocalAddr().String()
}

func freeUDPAddr(t *testing.T) string {
	t.Helper()
	p, err := pickUDPPort()
	require.NoError(t, err)
	return p.listenAddr()
}

func TestListenerHeld_ProbesEachAddressOnItsOwnProtocol(t *testing.T) {
	tcpHeld := listenTCP(t)
	udpHeld := holdUDP(t)
	for _, tc := range []struct {
		name string
		l    ironProxyListener
		want bool
	}{
		{"tcp held", ironProxyListener{Name: "HTTPS", Proto: "tcp", Addr: tcpHeld}, true},
		{"udp held", ironProxyListener{Name: "DNS", Proto: "udp", Addr: udpHeld}, true},
		{"tcp free", ironProxyListener{Name: "HTTP", Proto: "tcp", Addr: freeTCPAddr(t)}, false},
		{"udp free", ironProxyListener{Name: "DNS", Proto: "udp", Addr: freeUDPAddr(t)}, false},
		// A port held on TCP says nothing about UDP: iron-proxy's DNS
		// listener binds UDP only.
		{"tcp-held port probed on udp", ironProxyListener{Name: "DNS", Proto: "udp", Addr: tcpHeld}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := listenerHeld(tc.l)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestFindIronProxyPortClash_NamesTheHeldAddress(t *testing.T) {
	c := IronProxyConfig{HTTPListen: freeTCPAddr(t), HTTPSListen: freeTCPAddr(t), DNSListen: holdUDP(t)}
	clash, err := findIronProxyPortClash("find-clash", c)
	require.NoError(t, err)
	require.NotNil(t, clash)
	assert.Equal(t, "DNS", clash.Listener)
	assert.Equal(t, "udp", clash.Proto)
	assert.Equal(t, c.DNSListen, clash.Addr)
	assert.WithinDuration(t, time.Now(), clash.SeenAt, 5*time.Second)

	free := IronProxyConfig{HTTPListen: freeTCPAddr(t), HTTPSListen: freeTCPAddr(t), DNSListen: freeUDPAddr(t)}
	clash, err = findIronProxyPortClash("find-clash", free)
	require.NoError(t, err)
	assert.Nil(t, clash)
}

// stubListenerHeld makes the port probe report the listener named held
// as held by another process ("" for none), for the rest of the test.
func stubListenerHeld(t *testing.T, held string) {
	t.Helper()
	orig := ironProxyListenerHeld
	t.Cleanup(func() { ironProxyListenerHeld = orig })
	ironProxyListenerHeld = func(l ironProxyListener) (bool, error) { return l.Name == held, nil }
}

func clashTestConfig() IronProxyConfig {
	return IronProxyConfig{HTTPListen: "127.0.0.1:1001", HTTPSListen: "127.0.0.1:1002", DNSListen: "127.0.0.1:1003"}
}

// An iron-proxy that exits while another process holds one of its
// ports is not run again, its clash is recorded, the cache reads it
// missing with that reason, and the clash is logged once.
func TestIronProxyExitHandler_DeclinesTheRestartOnAPortClash(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const projectID = "exit-clash"
	t.Cleanup(func() { ironProxyClashes.clear(projectID) })
	stubListenerHeld(t, "DNS")
	logs := captureDaemonErrors(t)
	cache := NewStateCache()
	cache.AddProject(projectID)
	cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyOK})

	handler := ironProxyExitHandler(projectID, clashTestConfig(), identity.Prod, nil, cache)
	assert.False(t, handler(), "the supervisor would run iron-proxy again on a held port")
	assert.False(t, handler(), "a second exit on the same clash restarted it")

	clash, ok := ironProxyClashes.get(projectID)
	require.True(t, ok)
	assert.Equal(t, wire.IronProxyPortClash{Listener: "DNS", Proto: "udp", Addr: "127.0.0.1:1003", SeenAt: clash.SeenAt}, clash)
	row, _ := cache.ProjectRow(projectID)
	assert.Equal(t, wire.ProxyMissing, row.IronProxyHealth.Status)
	require.NotNil(t, row.IronProxyHealth.PortClash)
	assert.Equal(t, "127.0.0.1:1003", row.IronProxyHealth.PortClash.Addr)
	assert.Equal(t, 1, strings.Count(logs.String(), "iron-proxy: exit-clash: DNS listen 127.0.0.1:1003/udp in use by another process; not restarting — devm stop && devm start picks new ports"), logs.String())
}

// An ordinary crash, with every port free, is run again as before.
func TestIronProxyExitHandler_RestartsAnOrdinaryCrash(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const projectID = "exit-crash"
	t.Cleanup(func() { ironProxyClashes.clear(projectID) })
	stubListenerHeld(t, "")
	cache := NewStateCache()
	cache.AddProject(projectID)
	cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyOK})

	assert.True(t, ironProxyExitHandler(projectID, clashTestConfig(), identity.Prod, nil, cache)())
	_, ok := ironProxyClashes.get(projectID)
	assert.False(t, ok)
	row, _ := cache.ProjectRow(projectID)
	assert.Equal(t, wire.ProxyHealth{Status: wire.ProxyMissing}, row.IronProxyHealth)
}

// A clash seen again keeps its first record, and the cache carries
// that record, not the later sighting.
func TestIronProxyExitHandler_CachesTheStoredClash(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const projectID = "exit-stored-clash"
	t.Cleanup(func() { ironProxyClashes.clear(projectID) })
	stubListenerHeld(t, "DNS")
	first := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ironProxyClashes.record(projectID, wire.IronProxyPortClash{Listener: "DNS", Proto: "udp", Addr: "127.0.0.1:1003", SeenAt: first})
	cache := NewStateCache()
	cache.AddProject(projectID)

	assert.False(t, ironProxyExitHandler(projectID, clashTestConfig(), identity.Prod, nil, cache)())
	row, _ := cache.ProjectRow(projectID)
	require.NotNil(t, row.IronProxyHealth.PortClash)
	assert.Equal(t, first, row.IronProxyHealth.PortClash.SeenAt)
}

// Two probes of one project's ports never run at once: each binds the
// addresses briefly, and would read the other's bind as a clash.
func TestFindIronProxyPortClash_SerializesAProjectsProbes(t *testing.T) {
	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	orig := ironProxyListenerHeld
	t.Cleanup(func() { ironProxyListenerHeld = orig })
	ironProxyListenerHeld = func(l ironProxyListener) (bool, error) {
		if l.Name == "HTTP" {
			entered <- struct{}{}
			<-release
		}
		return false, nil
	}
	done := make(chan struct{}, 2)
	for range 2 {
		go func() {
			_, _ = findIronProxyPortClash("serialized", clashTestConfig())
			done <- struct{}{}
		}()
	}
	<-entered
	select {
	case <-entered:
		t.Fatal("a second probe of the project ran while the first was binding")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	<-done
	<-done
}

// SpawnIronProxy hands the supervisor the exit handler for the config it
// spawned: a clash on that config's ports declines the restart.
func TestSpawnIronProxy_ExitHandlerDeclinesARestartOnAClash(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const projectID = "spawn-exit-clash"
	t.Cleanup(func() { policyAuthority.StopServing(projectID); ironProxyClashes.clear(projectID) })
	var hook func() bool
	origSpawn := ironProxySpawn
	t.Cleanup(func() { ironProxySpawn = origSpawn })
	ironProxySpawn = func(_ context.Context, _ *supervisor.Supervisor, _ supervisor.Key, _ *exec.Cmd, onUnexpectedExit func() bool, _ supervisor.ShimStore) error {
		hook = onUnexpectedExit
		return nil
	}
	var probed []string
	orig := ironProxyListenerHeld
	t.Cleanup(func() { ironProxyListenerHeld = orig })
	ironProxyListenerHeld = func(l ironProxyListener) (bool, error) {
		probed = append(probed, l.String())
		return l.Name == "HTTPS", nil
	}

	proxyCfg := clashTestConfig()
	require.NoError(t, SpawnIronProxy(context.Background(), identity.Prod, supervisor.New(), projectID, proxyCfg, nil, nil))
	require.NotNil(t, hook)
	assert.False(t, hook())
	assert.Equal(t, []string{"HTTP listen 127.0.0.1:1001/tcp", "HTTPS listen 127.0.0.1:1002/tcp"}, probed)
}

// The heal spawns nothing while another process holds one of the
// project's iron-proxy ports; it records the clash, which the health
// it reports carries.
func TestRespawnDeadIronProxy_DoesNotRespawnOnAPortClash(t *testing.T) {
	const projectID = "heal-clash"
	t.Cleanup(func() { ironProxyClashes.clear(projectID) })
	_, gt, spawns := healFixture(t, projectID, schema.Config{})
	stubListenerHeld(t, "HTTP")
	logs := captureDaemonErrors(t)

	for range 2 {
		respawned, err := gt.RespawnIronProxy(context.Background(), projectID)
		require.NoError(t, err)
		assert.False(t, respawned)
	}
	assert.Empty(t, *spawns, "the heal spawned an iron-proxy onto a held port")
	clash, ok := ironProxyClashes.get(projectID)
	require.True(t, ok)
	assert.Equal(t, "HTTP", clash.Listener)
	health := gt.IronProxyHealth(context.Background(), projectID)
	assert.Equal(t, wire.ProxyMissing, health.Status)
	require.NotNil(t, health.PortClash)
	assert.Equal(t, clash, *health.PortClash)
	assert.Equal(t, 1, strings.Count(logs.String(), "iron-proxy: heal-clash: HTTP listen"), logs.String())
}

// With every port free the heal respawns as before, and a ready
// respawn clears a clash recorded earlier.
func TestRespawnDeadIronProxy_AReadyRespawnClearsTheClash(t *testing.T) {
	const projectID = "heal-clears-clash"
	t.Cleanup(func() { ironProxyClashes.clear(projectID) })
	_, gt, spawns := healFixture(t, projectID, schema.Config{})
	ironProxyClashes.record(projectID, wire.IronProxyPortClash{Listener: "DNS", Proto: "udp", Addr: "127.0.0.1:1"})

	respawned, err := gt.RespawnIronProxy(context.Background(), projectID)
	require.NoError(t, err)
	assert.True(t, respawned)
	assert.Len(t, *spawns, 1)
	_, ok := ironProxyClashes.get(projectID)
	assert.False(t, ok, "a ready iron-proxy left its old clash recorded")
}

// A spawn that does not prove ready is stopped, and when another
// process holds one of its ports the error names that address alone.
func TestProveIronProxyReady_StopsANonReadyIronProxyAndNamesTheClash(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const projectID = "prove-clash"
	t.Cleanup(func() { ironProxyClashes.clear(projectID) })
	sup := supervisor.New()
	key := supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy}
	c := IronProxyConfig{
		HTTPListen:  freeTCPAddr(t),
		HTTPSListen: listenTCP(t), // the squatter
		DNSListen:   silentUDP(t),
		DNSProxyIP:  interceptedEgressIP,
	}
	require.NoError(t, sup.Adopt(key, sleeper(t)))
	stubListenerHeld(t, "HTTPS")

	cache := NewStateCache()
	cache.AddProject(projectID)
	cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyOK})

	err := proveIronProxyReady(context.Background(), sup, projectID, c, identity.Prod, nil, cache)
	var clashErr *ironProxyPortClashError
	require.ErrorAs(t, err, &clashErr)
	assert.Equal(t, c.HTTPSListen, clashErr.Clash.Addr)
	recorded, ok := ironProxyClashes.get(projectID)
	require.True(t, ok, "the clash the probe found was not recorded")
	assert.Equal(t, c.HTTPSListen, recorded.Addr)
	row, _ := cache.ProjectRow(projectID)
	assert.Equal(t, wire.ProxyMissing, row.IronProxyHealth.Status, "status reads the stopped iron-proxy as up")
	require.NotNil(t, row.IronProxyHealth.PortClash)
	assert.Equal(t, recorded, *row.IronProxyHealth.PortClash)
	assert.Contains(t, err.Error(), "HTTPS listen "+c.HTTPSListen+"/tcp")
	assert.NotContains(t, err.Error(), c.HTTPListen)
	assert.NotContains(t, err.Error(), c.DNSListen)
	assert.False(t, sup.Status(key).Present, "the non-ready iron-proxy was left running")
}

// A non-ready spawn with every port free is stopped and returns the
// readiness error.
func TestProveIronProxyReady_StopsANonReadyIronProxyWithoutAClash(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const projectID = "prove-not-ready"
	sup := supervisor.New()
	key := supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy}
	c := IronProxyConfig{
		HTTPListen:  listenTCP(t),
		HTTPSListen: listenTCP(t),
		DNSListen:   serveDNS(t, "10.9.8.7"),
		DNSProxyIP:  interceptedEgressIP,
	}
	require.NoError(t, sup.Adopt(key, sleeper(t)))
	stubListenerHeld(t, "")

	cache := NewStateCache()
	cache.AddProject(projectID)
	cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyOK})

	err := proveIronProxyReady(context.Background(), sup, projectID, c, identity.Prod, nil, cache)
	var notReady *ironProxyListenerNotReadyError
	require.ErrorAs(t, err, &notReady)
	assert.False(t, sup.Status(key).Present, "the non-ready iron-proxy was left running")
	row, _ := cache.ProjectRow(projectID)
	assert.Equal(t, wire.ProxyHealth{Status: wire.ProxyMissing}, row.IronProxyHealth, "status reads the stopped iron-proxy as up")
}

// A spawn that fails while another process holds one of the ports
// fails naming that address, records the clash, and reads missing.
func TestApplyIronProxy_ASpawnFailureNamesTheClash(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sup := supervisor.New()
	const projectID = "p-apply-spawn-clash"
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		exposeClaims.release(projectID)
		ironProxyClashes.clear(projectID)
	})
	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{Cfg: schema.Config{Project: schema.Project{Name: projectID}}}))
	ports, err := pickIronProxyPorts()
	require.NoError(t, err)
	writePreExistingIronProxyConfig(t, projectID, softnet.HostLoopIP, ports.HTTP, ports.HTTPS, ports.DNS)
	origSpawn := spawnIronProxyFn
	t.Cleanup(func() { spawnIronProxyFn = origSpawn })
	spawnIronProxyFn = func(context.Context, identity.Config, *supervisor.Supervisor, string, IronProxyConfig, *ProxyServer, *StateCache) error {
		return fmt.Errorf("supervisor.Spawn(%s/proxy): pid 1 %w; see devm logs --project %s", projectID, supervisor.ErrExitedAtOnce, projectID)
	}
	stubListenerHeld(t, "DNS")
	cache := NewStateCache()
	cache.AddProject(projectID)
	cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyOK})
	ops := NewProjectOps(identity.Prod, sup, nil, 0, NewProjectLocks(), nil, nil, cache, nil)

	req := applyIronProxyRequest{Name: projectID, MacCwd: approvedAllowProject(t, projectID)}
	_, err = applyIronProxyForTest(ops, req)
	assert.Equal(t, codes.Internal, status.Code(err), "%v", err)
	assert.Contains(t, status.Convert(err).Message(), "DNS listen "+ports.DNS.listenAddr()+"/udp is in use by another process")
	assert.Contains(t, status.Convert(err).Message(), "see devm logs --project "+projectID, "the spawn error was dropped")
	assert.NotContains(t, status.Convert(err).Message(), "spawn iron-proxy: iron-proxy")
	_, ok := ironProxyClashes.get(projectID)
	assert.True(t, ok, "the clash was not recorded")
	row, _ := cache.ProjectRow(projectID)
	assert.Equal(t, wire.ProxyMissing, row.IronProxyHealth.Status)
	assert.NotNil(t, row.IronProxyHealth.PortClash)
}

// A spawn that fails before any process starts keeps its own error, with
// no port probe and no clash; it is a failed attempt, so the iron-proxy
// reads missing at once.
func TestIronProxySpawnFailed_APreSpawnFailureKeepsItsError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const projectID = "pre-spawn-failure"
	t.Cleanup(func() { ironProxyClashes.clear(projectID) })
	stubListenerHeld(t, "DNS")
	cache := NewStateCache()
	cache.AddProject(projectID)
	cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyOK})
	cause := errors.New("locate iron-proxy: no such file")

	err := ironProxySpawnFailed(projectID, clashTestConfig(), identity.Prod, nil, cache, cause)
	assert.ErrorIs(t, err, cause)
	assert.Equal(t, "spawn iron-proxy: locate iron-proxy: no such file", err.Error())
	var clashErr *ironProxyPortClashError
	assert.False(t, errors.As(err, &clashErr))
	_, ok := ironProxyClashes.get(projectID)
	assert.False(t, ok)
	row, _ := cache.ProjectRow(projectID)
	assert.Equal(t, wire.ProxyHealth{Status: wire.ProxyMissing}, row.IronProxyHealth, "status reads an iron-proxy that never started as up")
}

// A process that started and exited at once, with a port held, fails
// naming the clash and still carrying the spawn error.
func TestIronProxySpawnFailed_AnExitAtOnceCarriesTheClashAndTheCause(t *testing.T) {
	const projectID = "exit-at-once-clash"
	t.Cleanup(func() { ironProxyClashes.clear(projectID) })
	stubListenerHeld(t, "HTTPS")
	cause := fmt.Errorf("supervisor.Spawn(x): pid 7 %w; see devm logs --project x", supervisor.ErrExitedAtOnce)

	err := ironProxySpawnFailed(projectID, clashTestConfig(), identity.Prod, nil, nil, cause)
	var clashErr *ironProxyPortClashError
	require.ErrorAs(t, err, &clashErr)
	assert.Equal(t, "127.0.0.1:1002", clashErr.Clash.Addr)
	assert.ErrorIs(t, err, supervisor.ErrExitedAtOnce)
	assert.Contains(t, err.Error(), "see devm logs --project x")
	_, ok := ironProxyClashes.get(projectID)
	assert.True(t, ok)
}

// Every path that marks a project's iron-proxy down writes the row
// ComputeProxyHealth computes for the same state: missing, with the
// needs-secrets and rebind notes status shows, not a bare missing row.
func TestMarkIronProxyDown_RowMatchesComputedHealth(t *testing.T) {
	notReady := func(t *testing.T) IronProxyConfig {
		return IronProxyConfig{
			HTTPListen:  listenTCP(t),
			HTTPSListen: listenTCP(t),
			DNSListen:   serveDNS(t, "10.9.8.7"),
			DNSProxyIP:  interceptedEgressIP,
		}
	}
	cases := []struct {
		name  string
		held  string
		clash bool
		down  func(t *testing.T, sup *supervisor.Supervisor, proxy *ProxyServer, cache *StateCache, projectID string)
	}{
		{"readiness failure", "", false, func(t *testing.T, sup *supervisor.Supervisor, proxy *ProxyServer, cache *StateCache, projectID string) {
			require.NoError(t, sup.Adopt(supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy}, sleeper(t)))
			require.Error(t, proveIronProxyReady(context.Background(), sup, projectID, notReady(t), identity.Prod, proxy, cache))
		}},
		{"readiness failure on a clash", "HTTPS", true, func(t *testing.T, sup *supervisor.Supervisor, proxy *ProxyServer, cache *StateCache, projectID string) {
			require.NoError(t, sup.Adopt(supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy}, sleeper(t)))
			require.Error(t, proveIronProxyReady(context.Background(), sup, projectID, notReady(t), identity.Prod, proxy, cache))
		}},
		{"spawn failure before a process started", "", false, func(t *testing.T, _ *supervisor.Supervisor, proxy *ProxyServer, cache *StateCache, projectID string) {
			require.Error(t, ironProxySpawnFailed(projectID, clashTestConfig(), identity.Prod, proxy, cache, errors.New("locate iron-proxy: no such file")))
		}},
		{"exit at once on a clash", "DNS", true, func(t *testing.T, _ *supervisor.Supervisor, proxy *ProxyServer, cache *StateCache, projectID string) {
			cause := fmt.Errorf("supervisor.Spawn(x): pid 7 %w", supervisor.ErrExitedAtOnce)
			require.Error(t, ironProxySpawnFailed(projectID, clashTestConfig(), identity.Prod, proxy, cache, cause))
		}},
		{"exit on a clash", "DNS", true, func(t *testing.T, _ *supervisor.Supervisor, proxy *ProxyServer, cache *StateCache, projectID string) {
			assert.False(t, ironProxyExitHandler(projectID, clashTestConfig(), identity.Prod, proxy, cache)())
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			const projectID = "down-notes"
			t.Cleanup(func() { ironProxyClashes.clear(projectID) })
			stubListenerHeld(t, tc.held)
			captureDaemonErrors(t)
			require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{
				Cfg: schema.Config{Env: map[string]schema.EnvValue{"A": {Secret: &schema.SecretRef{Name: "T"}}}},
			}))
			_, guestCA := newTestCAs(t, identity.Prod)
			proxy := NewProxyServer(identity.Prod, route.New(identity.Prod.TLD), guestCA)
			proxy.RecordRebindStatus(projectID, wire.RebindStatus{State: wire.RebindFailed, Attempts: 3, LastError: "bind :80: refused"})
			sup := supervisor.New()
			cache := NewStateCache()
			cache.AddProject(projectID)
			cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyOK})

			tc.down(t, sup, proxy, cache, projectID)

			row, _ := cache.ProjectRow(projectID)
			want := ComputeProxyHealth(identity.Prod, sup, proxy, projectID)
			require.Equal(t, wire.ProxyMissing, want.Status)
			require.True(t, want.NeedsSecrets)
			require.NotNil(t, want.Rebind)
			assert.Equal(t, tc.clash, want.PortClash != nil)
			assert.Equal(t, want, row.IronProxyHealth)
		})
	}
}

// A clash recorded by an earlier attempt does not outlive a later
// readiness failure that found every port free: the record is cleared
// and the row, like a recompute, carries no clash.
func TestProveIronProxyReady_AFailureWithoutAClashClearsAnOlderOne(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const projectID = "prove-clears-old-clash"
	t.Cleanup(func() { ironProxyClashes.clear(projectID) })
	captureDaemonErrors(t)
	ironProxyClashes.record(projectID, wire.IronProxyPortClash{Listener: "DNS", Proto: "udp", Addr: "127.0.0.1:1003", SeenAt: time.Now()})
	sup := supervisor.New()
	c := IronProxyConfig{
		HTTPListen:  listenTCP(t),
		HTTPSListen: listenTCP(t),
		DNSListen:   serveDNS(t, "10.9.8.7"),
		DNSProxyIP:  interceptedEgressIP,
	}
	require.NoError(t, sup.Adopt(supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy}, sleeper(t)))
	stubListenerHeld(t, "")
	cache := NewStateCache()
	cache.AddProject(projectID)
	cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyOK})

	err := proveIronProxyReady(context.Background(), sup, projectID, c, identity.Prod, nil, cache)
	var notReady *ironProxyListenerNotReadyError
	require.ErrorAs(t, err, &notReady)
	var clashErr *ironProxyPortClashError
	assert.False(t, errors.As(err, &clashErr), "the error named a clash this attempt did not find")
	_, ok := ironProxyClashes.get(projectID)
	assert.False(t, ok, "the older clash record survived a failure without a clash")
	row, _ := cache.ProjectRow(projectID)
	want := ComputeProxyHealth(identity.Prod, sup, nil, projectID)
	assert.Nil(t, want.PortClash)
	assert.Equal(t, want, row.IronProxyHealth)
}

// Re-recording the clash already held, as a probe does on every
// attempt that finds it, logs it once.
func TestRecordClashProbe_LogsARepeatedClashOnce(t *testing.T) {
	const projectID = "mark-repeat-clash"
	t.Cleanup(func() { ironProxyClashes.clear(projectID) })
	logs := captureDaemonErrors(t)
	clash := wire.IronProxyPortClash{Listener: "DNS", Proto: "udp", Addr: "127.0.0.1:1003", SeenAt: time.Now()}

	first := recordClashProbe(projectID, &clash, nil)
	later := clash
	later.SeenAt = clash.SeenAt.Add(time.Minute)
	second := recordClashProbe(projectID, &later, nil)

	require.NotNil(t, first)
	require.NotNil(t, second)
	assert.Equal(t, *first, *second, "a repeated clash replaced the first record")
	assert.Equal(t, 1, strings.Count(logs.String(), "127.0.0.1:1003/udp in use by another process"), logs.String())
}

// A probe that fails proves nothing: a clash recorded earlier stays
// recorded, the error carries the probe failure, and the row, like a
// recompute, still shows the clash.
func TestProveIronProxyReady_AProbeErrorKeepsAnOlderClash(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const projectID = "prove-probe-error-keeps-clash"
	t.Cleanup(func() { ironProxyClashes.clear(projectID) })
	captureDaemonErrors(t)
	old := ironProxyClashes.record(projectID, wire.IronProxyPortClash{Listener: "DNS", Proto: "udp", Addr: "127.0.0.1:1003", SeenAt: time.Now()})
	sup := supervisor.New()
	c := IronProxyConfig{
		HTTPListen:  listenTCP(t),
		HTTPSListen: listenTCP(t),
		DNSListen:   serveDNS(t, "10.9.8.7"),
		DNSProxyIP:  interceptedEgressIP,
	}
	require.NoError(t, sup.Adopt(supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy}, sleeper(t)))
	orig := ironProxyListenerHeld
	t.Cleanup(func() { ironProxyListenerHeld = orig })
	ironProxyListenerHeld = func(l ironProxyListener) (bool, error) {
		return false, fmt.Errorf("probe %s: bind: permission denied", l)
	}
	cache := NewStateCache()
	cache.AddProject(projectID)
	cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyOK})

	err := proveIronProxyReady(context.Background(), sup, projectID, c, identity.Prod, nil, cache)
	var notReady *ironProxyListenerNotReadyError
	require.ErrorAs(t, err, &notReady)
	assert.Contains(t, err.Error(), "probing its listen addresses: probe")
	recorded, ok := ironProxyClashes.get(projectID)
	require.True(t, ok, "a failed probe cleared the clash record")
	assert.Equal(t, old, recorded)
	row, _ := cache.ProjectRow(projectID)
	want := ComputeProxyHealth(identity.Prod, sup, nil, projectID)
	require.NotNil(t, want.PortClash)
	assert.Equal(t, want, row.IronProxyHealth)
}

// A spawn that fails before any process started never probed, so a
// clash recorded earlier stays recorded and the row still shows it.
func TestIronProxySpawnFailed_APreSpawnFailureKeepsAnOlderClash(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const projectID = "pre-spawn-keeps-clash"
	t.Cleanup(func() { ironProxyClashes.clear(projectID) })
	captureDaemonErrors(t)
	old := ironProxyClashes.record(projectID, wire.IronProxyPortClash{Listener: "DNS", Proto: "udp", Addr: "127.0.0.1:1003", SeenAt: time.Now()})
	stubListenerHeld(t, "")
	sup := supervisor.New()
	cache := NewStateCache()
	cache.AddProject(projectID)
	cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyOK})

	err := ironProxySpawnFailed(projectID, clashTestConfig(), identity.Prod, nil, cache, errors.New("write config: disk full"))
	assert.Equal(t, "spawn iron-proxy: write config: disk full", err.Error())
	recorded, ok := ironProxyClashes.get(projectID)
	require.True(t, ok, "a spawn failure that never probed cleared the clash record")
	assert.Equal(t, old, recorded)
	row, _ := cache.ProjectRow(projectID)
	want := ComputeProxyHealth(identity.Prod, sup, nil, projectID)
	require.NotNil(t, want.PortClash)
	assert.Equal(t, want, row.IronProxyHealth)
}

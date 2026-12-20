package host

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/procid"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/secret"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/mdubb86/devm/internal/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRespawnDeadIronProxy_AfterVMStop_DoesNotRespawn stops the VM as
// a stop or teardown does and then runs the watchdog's iron-proxy
// repair, which is the order the project lock forces when a watchdog
// tick lands while the stop is in flight. The state snapshot and
// iron-proxy yaml are still on disk (a plain stop keeps them; teardown
// removes them only in its later steps), so only the cache row can say
// the project is no longer meant to be running.
func TestRespawnDeadIronProxy_AfterVMStop_DoesNotRespawn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		destroy bool
	}{
		{name: "stop", destroy: false},
		{name: "destroy", destroy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			const projectID = "respawn-after-stop"

			binPath := filepath.Join(t.TempDir(), "tart-fake")
			script := "#!/bin/sh\ncase \"$1\" in\n  list) echo '[]' ;;\nesac\nexit 0\n"
			require.NoError(t, os.WriteFile(binPath, []byte(script), 0o755))
			tr := tart.New()
			tr.Path = binPath

			require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{
				Cfg: schema.Config{Project: schema.Project{Name: projectID}},
			}))
			cfgPath, err := IronProxyConfigPath(identity.Prod, projectID)
			require.NoError(t, err)
			require.NoError(t, writeIronProxyConfig(cfgPath, IronProxyConfig{
				HTTPListen:   "127.0.0.1:9280",
				HTTPSListen:  "127.0.0.1:9643",
				DNSListen:    "127.0.0.1:9253",
				PolicyTarget: "unix:///tmp/p.sock",
			}))

			origStopPhase := mutagenStopPhaseFn
			t.Cleanup(func() { mutagenStopPhaseFn = origStopPhase })
			mutagenStopPhaseFn = func(context.Context, identity.Config, string, bool) error { return nil }

			spawned := 0
			origSpawn := spawnIronProxyFn
			t.Cleanup(func() { spawnIronProxyFn = origSpawn })
			spawnIronProxyFn = func(context.Context, identity.Config, *supervisor.Supervisor, string, IronProxyConfig, *ProxyServer, *StateCache) error {
				spawned++
				return nil
			}

			locks := NewProjectLocks()
			sup := supervisor.New()
			cache := NewStateCache()
			cache.AddProject(projectID)
			cache.SetVMState(projectID, VMRunning)
			cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyOK})
			ops := NewProjectOps(identity.Prod, sup, tr, 0, locks, nil, nil, cache, nil)
			t.Cleanup(func() { ironProxyClashes.clear(projectID) })
			ironProxyClashes.record(projectID, wire.IronProxyPortClash{Listener: "DNS", Proto: "udp", Addr: "127.0.0.1:1"})

			require.NoError(t, ops.stopVM(t.Context(), projectID, tc.destroy))
			_, clashed := ironProxyClashes.get(projectID)
			assert.False(t, clashed, "the stop left the project's port clash recorded")

			gt := &RealGroundTruth{Cfg: identity.Prod, Sup: sup, Locks: locks, Cache: cache, Starts: &StartStopRegistry{}}
			respawned, err := gt.RespawnIronProxy(context.Background(), projectID)
			require.NoError(t, err)

			assert.False(t, respawned)
			assert.Equal(t, 0, spawned, "the watchdog must not respawn iron-proxy for a project the stop just stopped")
			row, ok := cache.ProjectRow(projectID)
			if tc.destroy {
				assert.False(t, ok, "the repair must not re-create a destroyed project's cache row")
			} else {
				require.True(t, ok)
				assert.Equal(t, VMStopped, row.VMState)
				assert.Equal(t, wire.ProxyMissing, row.IronProxyHealth.Status)
			}
		})
	}
}

// The gate above must not block the repair it exists for: an iron-proxy
// that died under a running VM.
func TestRespawnDeadIronProxy_RunningVM_Respawns(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const projectID = "respawn-running"

	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{
		Cfg: schema.Config{Project: schema.Project{Name: projectID}},
	}))
	cfgPath, err := IronProxyConfigPath(identity.Prod, projectID)
	require.NoError(t, err)
	ports, err := pickIronProxyPorts()
	require.NoError(t, err)
	require.NoError(t, writeIronProxyConfig(cfgPath, ports.listenOn(IronProxyConfig{
		PolicyTarget: "unix:///tmp/p.sock",
	})))

	spawned := 0
	origSpawn := spawnIronProxyFn
	t.Cleanup(func() { spawnIronProxyFn = origSpawn })
	spawnIronProxyFn = func(_ context.Context, _ identity.Config, sup *supervisor.Supervisor, id string, c IronProxyConfig, _ *ProxyServer, _ *StateCache) error {
		spawned++
		return serveFakeIronProxy(t, sup, id, c)
	}

	cache := NewStateCache()
	cache.AddProject(projectID)
	cache.SetVMState(projectID, VMRunning)
	cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyOK})
	gt := &RealGroundTruth{Cfg: identity.Prod, Sup: supervisor.New(), Locks: NewProjectLocks(), Cache: cache, Starts: &StartStopRegistry{}}

	respawned, err := gt.RespawnIronProxy(context.Background(), projectID)
	require.NoError(t, err)
	assert.True(t, respawned)
	assert.Equal(t, 1, spawned)
}

// An iron-proxy the supervisor is about to run again after a crash is
// the supervisor's to restart: the watchdog's repair spawns none beside
// it.
func TestRespawnDeadIronProxy_LeavesARestartToTheSupervisor(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const projectID = "respawn-restarting"

	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{
		Cfg: schema.Config{Project: schema.Project{Name: projectID}},
	}))
	cfgPath, err := IronProxyConfigPath(identity.Prod, projectID)
	require.NoError(t, err)
	require.NoError(t, writeIronProxyConfig(cfgPath, IronProxyConfig{
		HTTPListen:   "127.0.0.1:9480",
		HTTPSListen:  "127.0.0.1:9843",
		DNSListen:    "127.0.0.1:9453",
		PolicyTarget: "unix:///tmp/p.sock",
	}))

	spawned := 0
	origSpawn := spawnIronProxyFn
	t.Cleanup(func() { spawnIronProxyFn = origSpawn })
	spawnIronProxyFn = func(context.Context, identity.Config, *supervisor.Supervisor, string, IronProxyConfig, *ProxyServer, *StateCache) error {
		spawned++
		return nil
	}

	sup := supervisor.New()
	key := supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy}
	require.NoError(t, sup.Spawn(context.Background(), key, exec.Command("sh", "-c", "exit 1"), nil, discardOut()))
	t.Cleanup(func() { _ = sup.Stop(context.Background(), key) })
	require.Eventually(t, func() bool { return !sup.Status(key).Running }, 900*time.Millisecond, 10*time.Millisecond)
	require.True(t, sup.RestartsOnExit(key))

	cache := NewStateCache()
	cache.AddProject(projectID)
	cache.SetVMState(projectID, VMRunning)
	cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyOK})
	gt := &RealGroundTruth{Cfg: identity.Prod, Sup: sup, Locks: NewProjectLocks(), Cache: cache, Starts: &StartStopRegistry{}}

	respawned, err := gt.RespawnIronProxy(context.Background(), projectID)
	require.NoError(t, err)
	assert.False(t, respawned)
	assert.Equal(t, 0, spawned, "the watchdog spawned an iron-proxy beside the one the supervisor runs again")
}

// An iron-proxy the supervisor holds but will not run again (its
// restart failed) is stopped before the repair spawns a new one.
func TestRespawnDeadIronProxy_StopsAnEndedIronProxyFirst(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const projectID = "respawn-ended"

	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{
		Cfg: schema.Config{Project: schema.Project{Name: projectID}},
	}))
	cfgPath, err := IronProxyConfigPath(identity.Prod, projectID)
	require.NoError(t, err)
	ports, err := pickIronProxyPorts()
	require.NoError(t, err)
	require.NoError(t, writeIronProxyConfig(cfgPath, ports.listenOn(IronProxyConfig{
		PolicyTarget: "unix:///tmp/p.sock",
	})))

	sup := supervisor.New()
	key := supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy}
	script := filepath.Join(t.TempDir(), "crash")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nexit 1\n"), 0o755))
	require.NoError(t, sup.Spawn(context.Background(), key, exec.Command(script), nil, discardOut()))
	require.NoError(t, os.Remove(script))
	require.Eventually(t, func() bool { return !sup.RestartsOnExit(key) }, 5*time.Second, 20*time.Millisecond)
	require.True(t, sup.Status(key).Present)

	var presentAtSpawn bool
	origSpawn := spawnIronProxyFn
	t.Cleanup(func() { spawnIronProxyFn = origSpawn })
	spawnIronProxyFn = func(_ context.Context, _ identity.Config, sup *supervisor.Supervisor, id string, c IronProxyConfig, _ *ProxyServer, _ *StateCache) error {
		presentAtSpawn = sup.Status(key).Present
		return serveFakeIronProxy(t, sup, id, c)
	}

	cache := NewStateCache()
	cache.AddProject(projectID)
	cache.SetVMState(projectID, VMRunning)
	cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyOK})
	gt := &RealGroundTruth{Cfg: identity.Prod, Sup: sup, Locks: NewProjectLocks(), Cache: cache, Starts: &StartStopRegistry{}}

	respawned, err := gt.RespawnIronProxy(context.Background(), projectID)
	require.NoError(t, err)
	assert.True(t, respawned)
	assert.False(t, presentAtSpawn, "the ended iron-proxy was not stopped before the spawn")
}

// healFixture writes a project's baseline and its iron-proxy config, and
// captures what RespawnDeadIronProxy spawns. It returns a running
// project's cache and ground truth, and the spawns seen.
func healFixture(t *testing.T, projectID string, baseline schema.Config) (*StateCache, *RealGroundTruth, *[]healSpawn) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	baseline.Project.Name = projectID
	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{Cfg: baseline}))
	cfgPath, err := IronProxyConfigPath(identity.Prod, projectID)
	require.NoError(t, err)
	ports, err := pickIronProxyPorts()
	require.NoError(t, err)
	require.NoError(t, writeIronProxyConfig(cfgPath, ports.listenOn(IronProxyConfig{
		PolicyTarget: "unix:///tmp/p.sock",
	})))
	var spawns []healSpawn
	origSpawn := spawnIronProxyFn
	t.Cleanup(func() { spawnIronProxyFn = origSpawn })
	spawnIronProxyFn = func(_ context.Context, _ identity.Config, sup *supervisor.Supervisor, id string, c IronProxyConfig, _ *ProxyServer, cache *StateCache) error {
		spawns = append(spawns, healSpawn{cfg: c, cache: cache})
		return serveFakeIronProxy(t, sup, id, c)
	}
	cache := NewStateCache()
	cache.AddProject(projectID)
	cache.SetVMState(projectID, VMRunning)
	cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyMissing})
	gt := &RealGroundTruth{Cfg: identity.Prod, Sup: supervisor.New(), Locks: NewProjectLocks(), Cache: cache, Starts: &StartStopRegistry{}}
	return cache, gt, &spawns
}

type healSpawn struct {
	cfg   IronProxyConfig
	cache *StateCache
}

// A respawned iron-proxy that does not prove ready fails the heal,
// naming the listener: here its DNS listener answers with an address
// other than dns.proxy_ip.
func TestRespawnDeadIronProxy_FailsWhenTheRespawnIsNotReady(t *testing.T) {
	_, gt, _ := healFixture(t, "heal-not-ready", schema.Config{})
	var dnsListen string
	spawnIronProxyFn = func(_ context.Context, _ identity.Config, sup *supervisor.Supervisor, id string, c IronProxyConfig, _ *ProxyServer, _ *StateCache) error {
		dnsListen = c.DNSListen
		c.DNSProxyIP = "10.9.8.7"
		return serveFakeIronProxy(t, sup, id, c)
	}
	_, err := gt.RespawnIronProxy(context.Background(), "heal-not-ready")
	var notReady *ironProxyListenerNotReadyError
	require.ErrorAs(t, err, &notReady)
	assert.Contains(t, err.Error(), "DNS listen "+dnsListen+"/udp")
	assert.False(t, gt.Sup.Status(supervisor.Key{ProjectID: "heal-not-ready", Role: supervisor.RoleProxy}).Present,
		"the non-ready iron-proxy was left running")
}

// The heal rebuilds the iron-proxy from the project's last applied
// config (its baseline) with secret values from the daemon's store, and
// gives the spawn the cache so a later crash reads missing at once. A
// working-copy devm.yaml (which the guest can write through config
// sync) is never read.
func TestRespawnDeadIronProxy_FromTheAppliedConfigWithItsSecrets(t *testing.T) {
	baseline := schema.Config{
		Env: map[string]schema.EnvValue{"TOKEN": {Secret: &schema.SecretRef{Name: "api"}}},
	}
	baseline.Network.Allow = []schema.AllowEntry{{Host: "applied.example.com"}}
	cache, gt, spawns := healFixture(t, "heal-applied", baseline)
	require.NoError(t, secret.NewFileBackend(identity.Prod.SecretsDir()).Set("heal-applied/api", "s3cret"))
	macCwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"),
		[]byte("project:\n  name: heal-applied\nnetwork:\n  allow: [guest-written.example.com]\n"), 0o644))
	snap, err := ReadStateSnapshot(identity.Prod, "heal-applied")
	require.NoError(t, err)
	snap.MacCwd = macCwd
	require.NoError(t, WriteStateSnapshot(identity.Prod, "heal-applied", *snap))

	respawned, err := gt.RespawnIronProxy(context.Background(), "heal-applied")
	require.NoError(t, err)
	require.True(t, respawned)
	require.Len(t, *spawns, 1)
	got := (*spawns)[0]
	assert.Contains(t, got.cfg.AllowList, "applied.example.com")
	assert.NotContains(t, got.cfg.AllowList, "guest-written.example.com")
	require.Len(t, got.cfg.Secrets, 1)
	assert.Equal(t, "api", got.cfg.Secrets[0].Name)
	assert.Equal(t, "s3cret", got.cfg.Secrets[0].Value)
	assert.Same(t, cache, got.cache, "a later crash of the healed proxy must flip the cache")
}

// Each guard that says the project is not meant to get an iron-proxy
// from the heal stops it: a VM that is not running (stopped, a stop
// under way that set it, or torn down: a project with no row reads VM
// state ""), a start provisioning the project, and an iron-proxy that
// runs already (a start or reconcile spawned it first).
func TestRespawnDeadIronProxy_GuardsDecline(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, cache *StateCache, gt *RealGroundTruth){
		"torn down (no row, so the VM state reads not running)": func(_ *testing.T, cache *StateCache, _ *RealGroundTruth) { cache.RemoveProject("heal-guard") },
		"VM stopped": func(_ *testing.T, cache *StateCache, _ *RealGroundTruth) { cache.SetVMState("heal-guard", VMStopped) },
		"start in flight": func(t *testing.T, _ *StateCache, gt *RealGroundTruth) {
			err := gt.Starts.beginStart("heal-guard", func() {}, noRecord)
			require.NoError(t, err)
			t.Cleanup(func() { gt.Starts.endStart("heal-guard") })
		},
		"already running": func(t *testing.T, _ *StateCache, gt *RealGroundTruth) {
			cmd := exec.Command("sleep", "30")
			require.NoError(t, cmd.Start())
			exited := make(chan struct{})
			go func() { _ = cmd.Wait(); close(exited) }()
			t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
			p, err := procid.Lookup(cmd.Process.Pid)
			require.NoError(t, err)
			require.NoError(t, gt.Sup.Adopt(supervisor.Key{ProjectID: "heal-guard", Role: supervisor.RoleProxy}, p))
		},
	} {
		t.Run(name, func(t *testing.T) {
			cache, gt, spawns := healFixture(t, "heal-guard", schema.Config{})
			setup(t, cache, gt)
			respawned, err := gt.RespawnIronProxy(context.Background(), "heal-guard")
			require.NoError(t, err)
			assert.False(t, respawned)
			assert.Empty(t, *spawns)
		})
	}
}

// At daemon startup the warmup's iron-proxy check heals an iron-proxy
// that was already dead (never adopted): the cache row is seeded with no
// health, the VM check finds the VM running, and the check sees the
// iron-proxy missing.
func TestIronProxyCheck_HealsAnIronProxyDeadAtStartup(t *testing.T) {
	cache, gt, spawns := healFixture(t, "heal-startup", schema.Config{})
	cache.RemoveProject("heal-startup")
	seedCacheRows(identity.Prod, cache)
	cache.SetVMState("heal-startup", VMRunning)

	_, err := NewIronProxyCheck().Run(context.Background(), cache, gt)
	require.NoError(t, err)
	assert.Len(t, *spawns, 1)
}

// A heal that fails is not retried by later watchdog passes: the cache
// records the iron-proxy missing, which the check then reads as settled,
// and `devm reconcile` or a start heals it.
func TestIronProxyCheck_AFailedHealIsNotRetried(t *testing.T) {
	cache, gt, spawns := healFixture(t, "heal-fails", schema.Config{})
	cache.SetIronProxyHealth("heal-fails", wire.ProxyHealth{Status: wire.ProxyOK})
	origSpawn := spawnIronProxyFn
	t.Cleanup(func() { spawnIronProxyFn = origSpawn })
	tries := 0
	spawnIronProxyFn = func(context.Context, identity.Config, *supervisor.Supervisor, string, IronProxyConfig, *ProxyServer, *StateCache) error {
		tries++
		return errors.New("bind: address already in use")
	}
	logs := captureDaemonErrors(t)
	_, err := NewIronProxyCheck().Run(context.Background(), cache, gt)
	require.NoError(t, err)
	_, err = NewIronProxyCheck().Run(context.Background(), cache, gt)
	require.NoError(t, err)
	assert.Equal(t, 1, tries)
	assert.Equal(t, 1, strings.Count(logs.String(), "watchdog: drift on iron-proxy for heal-fails: repair failed"), logs.String())
	assert.Empty(t, *spawns)
	row, _ := cache.ProjectRow("heal-fails")
	assert.Equal(t, wire.ProxyMissing, row.IronProxyHealth.Status)
}

// A heal whose iron-proxy fails its readiness check, with no clash, is a
// failed heal: the iron-proxy is stopped, the failure logged once, and
// later watchdog passes do not try again (the spec's "Giving up").
func TestIronProxyCheck_AHealThatFailsReadinessIsNotRetried(t *testing.T) {
	const projectID = "heal-not-ready-once"
	t.Cleanup(func() { ironProxyClashes.clear(projectID) })
	cache, gt, _ := healFixture(t, projectID, schema.Config{})
	cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyOK})
	tries := 0
	spawnIronProxyFn = func(_ context.Context, _ identity.Config, sup *supervisor.Supervisor, id string, c IronProxyConfig, _ *ProxyServer, _ *StateCache) error {
		tries++
		c.DNSProxyIP = "10.9.8.7"
		return serveFakeIronProxy(t, sup, id, c)
	}
	logs := captureDaemonErrors(t)

	_, err := NewIronProxyCheck().Run(context.Background(), cache, gt)
	require.NoError(t, err)
	_, err = NewIronProxyCheck().Run(context.Background(), cache, gt)
	require.NoError(t, err)
	assert.Equal(t, 1, tries, "a heal that failed its readiness check was retried")
	assert.Equal(t, 1, strings.Count(logs.String(), "watchdog: drift on iron-proxy for "+projectID+": repair failed"), logs.String())
	assert.False(t, gt.Sup.Status(supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy}).Present)
	row, _ := cache.ProjectRow(projectID)
	assert.Equal(t, wire.ProxyMissing, row.IronProxyHealth.Status)
}

// An apply whose iron-proxy fails its readiness check, with no clash,
// leaves it missing at once, and the watchdog does not heal it:
// `devm reconcile` or `devm start` does (the spec's "Giving up").
func TestIronProxyCheck_DoesNotHealAReadinessFailure(t *testing.T) {
	const projectID = "apply-not-ready-stays"
	t.Cleanup(func() { ironProxyClashes.clear(projectID) })
	cache, gt, spawns := healFixture(t, projectID, schema.Config{})
	cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyOK})
	proxyCfg, err := rebuildIronProxyConfig(identity.Prod, projectID, schema.Config{Project: schema.Project{Name: projectID}})
	require.NoError(t, err)
	notReady := proxyCfg
	notReady.DNSProxyIP = "10.9.8.7"
	require.NoError(t, serveFakeIronProxy(t, gt.Sup, projectID, notReady))
	require.Error(t, proveIronProxyReady(context.Background(), gt.Sup, projectID, proxyCfg, identity.Prod, nil, cache))
	row, _ := cache.ProjectRow(projectID)
	require.Equal(t, wire.ProxyMissing, row.IronProxyHealth.Status, "status reads the stopped iron-proxy as up")

	for range 2 {
		_, err := NewIronProxyCheck().Run(context.Background(), cache, gt)
		require.NoError(t, err)
	}
	assert.Empty(t, *spawns, "the watchdog retried a failed readiness check")
}

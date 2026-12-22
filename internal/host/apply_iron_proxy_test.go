package host

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/secret"
	"github.com/mdubb86/devm/internal/softnet"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/mdubb86/devm/internal/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeTartIP returns a *tart.Tart whose `tart ip` always succeeds with
// ip. Stands in for a running VM.
func fakeTartIP(t *testing.T, ip string) *tart.Tart {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "tart-fake")
	script := "#!/bin/sh\necho " + ip + "\nexit 0\n"
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))
	tr := tart.New()
	tr.Path = bin
	return tr
}

// fakeTartIPFails returns a *tart.Tart whose `tart ip` always fails —
// stands in for a VM that isn't actually running.
func fakeTartIPFails() *tart.Tart {
	tr := tart.New()
	tr.Path = "false"
	return tr
}

// writePreExistingIronProxyConfig drops a minimal YAML at the
// per-project path so applyIronProxy can pull ports out of it.
func writePreExistingIronProxyConfig(t *testing.T, projectID, hostLoopIP string, httpPort, httpsPort tcpPort, dnsPort udpPort) {
	t.Helper()
	path, err := IronProxyConfigPath(identity.Prod, projectID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	body := []byte(
		"dns:\n" +
			"  listen: " + hostLoopIP + ":" + strconv.Itoa(int(dnsPort)) + "\n" +
			"proxy:\n" +
			"  http_listen: " + hostLoopIP + ":" + strconv.Itoa(int(httpPort)) + "\n" +
			"  https_listen: " + hostLoopIP + ":" + strconv.Itoa(int(httpsPort)) + "\n",
	)
	require.NoError(t, os.WriteFile(path, body, 0o600))
}

// A baseline with no iron-proxy config beside it breaks an invariant:
// startVM writes the config, and only orphan GC removes it, together
// with the baseline. The handler fails loud and leaves the baseline as
// it was.
func TestApplyIronProxy_BaselineWithoutConfigFile_FailsLoud(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sup := supervisor.New()
	ops := NewProjectOps(identity.Prod, sup, nil, 0, NewProjectLocks(), nil, nil, nil, nil)
	seededCfg := schema.Config{Project: schema.Project{Name: "p"}}
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: seededCfg}))

	req := applyIronProxyRequest{Name: "p", MacCwd: approvedAllowProject(t, "p")}
	_, err := applyIronProxyForTest(ops, req)
	assert.Equal(t, codes.Internal, status.Code(err), "%v", err)
	assert.Contains(t, status.Convert(err).Message(), "read iron-proxy config")

	snap, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, snap)
	assert.Empty(t, snap.Cfg.Network.Allow, "the baseline is untouched")
}

// TestApplyIronProxy_NeverColdStarted_Refused covers F3: a project no
// start ever provisioned has no baseline, and the handler must not make
// one up (a zero-valued Cfg would make every real field look like a
// pending change). It refuses: `devm start` recreates such a VM.
func TestApplyIronProxy_NeverColdStarted_Refused(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sup := supervisor.New()
	ops := NewProjectOps(identity.Prod, sup, nil, 0, NewProjectLocks(), nil, nil, nil, nil)

	req := applyIronProxyRequest{Name: "never-started", MacCwd: approvedAllowProject(t, "never-started")}
	_, err := applyIronProxyForTest(ops, req)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)

	snap, err := ReadStateSnapshot(identity.Prod, "never-started")
	require.NoError(t, err)
	assert.Nil(t, snap, "no snapshot should be fabricated on this failure path")
}

// TestApplyIronProxy_RunningRestartSucceeds covers the "iron-proxy was
// already running" happy path: a real config file exists on disk (so
// loopback-IP:port is preserved), the supervisor reports the process as
// alive (simulated via Adopt on a real child pid, mirroring
// TestSupervisor_AdoptedStatusAndStop), and the handler must stop the
// old process, spawn a fresh one, verify it's listening, and persist
// SecretHashes. SpawnIronProxy itself is expensive (execs the real
// iron-proxy binary) so it's substituted via the spawnIronProxyFn
// injection seam with a stub that just opens the expected listener.
func TestApplyIronProxy_RunningRestartSucceeds(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sup := supervisor.New()

	const projectID = "p-running"
	// Simulate cold-start having already seeded the snapshot with the
	// real schema.Config; apply-iron-proxy requires this to exist (F3).
	seededCfg := schema.Config{Project: schema.Project{Name: projectID}}
	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{Cfg: seededCfg}))

	hostLoopIP := softnet.HostLoopIP
	httpPort, err := pickTCPPort()
	require.NoError(t, err)
	httpsPort, err := pickTCPPort()
	require.NoError(t, err)
	dnsPort, err := pickUDPPort()
	require.NoError(t, err)
	writePreExistingIronProxyConfig(t, projectID, hostLoopIP, httpPort, httpsPort, dnsPort)

	// Simulate "iron-proxy already running" by adopting a real,
	// long-lived child process's pid — supervisor.Status only checks
	// that the adopted process still runs, not what it is.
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
	key := supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy}
	require.NoError(t, sup.Adopt(key, heldProcess(t, pid)))
	require.True(t, sup.Status(key).Present)
	require.True(t, sup.Status(key).Running)

	// Substitute the real SpawnIronProxy: instead of execing iron-proxy,
	// serve a fake one the handler's readiness check accepts.
	origSpawn := spawnIronProxyFn
	t.Cleanup(func() { spawnIronProxyFn = origSpawn })
	spawnIronProxyFn = func(_ context.Context, _ identity.Config, sup *supervisor.Supervisor, id string, proxyCfg IronProxyConfig, _ *ProxyServer, _ *StateCache) error {
		return serveFakeIronProxy(t, sup, id, proxyCfg)
	}

	t.Cleanup(func() {
		ironProxyState.del(projectID)
		exposeClaims.release(projectID)
	})
	ops := NewProjectOps(identity.Prod, sup, nil, 0, NewProjectLocks(), nil, nil, nil, nil)

	projDir, _ := approvedProject(t, projectID, "project:\n  name: "+projectID+"\nenv:\n  GH: !secret github_token\nnetwork:\n  allow:\n    - a.example.com\n    - host: api.github.com\n      secrets: [github_token]\n")
	require.NoError(t, secret.NewFileBackend(identity.Prod.SecretsDir()).Set(projectID+"/github_token", "s3cr3t"))
	req := applyIronProxyRequest{Name: projectID, MacCwd: projDir}
	resp, err := applyIronProxyForTest(ops, req)
	require.NoError(t, err)

	assert.False(t, resp.Revived, "was already running, so this is not a revival")

	snap, err := ReadStateSnapshot(identity.Prod, projectID)
	require.NoError(t, err)
	require.NotNil(t, snap)
	require.Contains(t, snap.SecretHashes, "github_token")
	assert.Equal(t, snap.SecretHashes, resp.SecretHashes,
		"the response carries the hashes of the secrets iron-proxy was given")
	// snap.Cfg must advance to reflect what apply-iron-proxy just wrote
	// to iron-proxy's config on disk. Without this, removals from allow
	// (or secret refs) are silently no-op'd on the next reconcile: diff
	// engine compares against a stale snap.Cfg and sees no change.
	assert.Equal(t, []string{"a.example.com", "api.github.com"}, snap.Cfg.Network.Domains(),
		"allow list must have merged the applied entries")

	_, ok := ironProxyState.get(projectID)
	require.True(t, ok, "ironProxyState must hold an entry for the project after a successful apply")
}

// An iron-proxy the supervisor holds but that is not running right now
// (here, down between runs after a crash) is stopped before the new one
// spawns, or the supervisor would run the old one again beside it.
func TestApplyIronProxy_StopsAPresentButDownIronProxy(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sup := supervisor.New()

	const projectID = "p-present-down"
	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{Cfg: schema.Config{Project: schema.Project{Name: projectID}}}))
	httpPort, err := pickTCPPort()
	require.NoError(t, err)
	httpsPort, err := pickTCPPort()
	require.NoError(t, err)
	dnsPort, err := pickUDPPort()
	require.NoError(t, err)
	writePreExistingIronProxyConfig(t, projectID, softnet.HostLoopIP, httpPort, httpsPort, dnsPort)

	key := supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy}
	backoff := supervisor.HoldRestartBackoffsForTest(t)
	crash := filepath.Join(t.TempDir(), "crash")
	require.NoError(t, sup.Spawn(context.Background(), key, exec.Command("sh", "-c", untilExists(crash)+"; exit 1"), nil, discardOut()))
	create(t, crash)
	backoff.WaitEntered(t)
	st := sup.Status(key)
	require.True(t, st.Present && !st.Running, "the crashed iron-proxy is not down between runs")

	var presentAtSpawn bool
	origSpawn := spawnIronProxyFn
	t.Cleanup(func() { spawnIronProxyFn = origSpawn })
	spawnIronProxyFn = func(_ context.Context, _ identity.Config, sup *supervisor.Supervisor, id string, proxyCfg IronProxyConfig, _ *ProxyServer, _ *StateCache) error {
		presentAtSpawn = sup.Status(key).Present
		return serveFakeIronProxy(t, sup, id, proxyCfg)
	}
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		exposeClaims.release(projectID)
	})
	ops := NewProjectOps(identity.Prod, sup, nil, 0, NewProjectLocks(), nil, nil, nil, nil)

	req := applyIronProxyRequest{Name: projectID, MacCwd: approvedAllowProject(t, projectID)}
	_, err = applyIronProxyForTest(ops, req)
	require.NoError(t, err)
	assert.False(t, presentAtSpawn, "the iron-proxy the supervisor held was not stopped before the spawn")
}

// applyIronProxy fails, naming the listener, when the iron-proxy
// it spawned does not prove ready: here its DNS listener answers with
// an address other than dns.proxy_ip. The snapshot is left untouched.
func TestApplyIronProxy_FailsWhenIronProxyIsNotReady(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sup := supervisor.New()

	const projectID = "p-apply-not-ready"
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		exposeClaims.release(projectID)
	})
	baseline := StateSnapshot{Cfg: schema.Config{Project: schema.Project{Name: projectID}}}
	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, baseline))
	ports, err := pickIronProxyPorts()
	require.NoError(t, err)
	writePreExistingIronProxyConfig(t, projectID, softnet.HostLoopIP, ports.HTTP, ports.HTTPS, ports.DNS)

	origSpawn := spawnIronProxyFn
	t.Cleanup(func() { spawnIronProxyFn = origSpawn })
	spawnIronProxyFn = func(_ context.Context, _ identity.Config, sup *supervisor.Supervisor, id string, proxyCfg IronProxyConfig, _ *ProxyServer, _ *StateCache) error {
		proxyCfg.DNSProxyIP = "10.9.8.7"
		return serveFakeIronProxy(t, sup, id, proxyCfg)
	}
	cache := NewStateCache()
	cache.AddProject(projectID)
	cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyOK})
	ops := NewProjectOps(identity.Prod, sup, nil, 0, NewProjectLocks(), nil, nil, cache, nil)

	req := applyIronProxyRequest{Name: projectID, MacCwd: approvedAllowProject(t, projectID)}
	_, err = applyIronProxyForTest(ops, req)
	assert.Equal(t, codes.Internal, status.Code(err), "%v", err)
	assert.Contains(t, status.Convert(err).Message(), "DNS listen "+ports.DNS.listenAddr()+"/udp")
	snap, err := ReadStateSnapshot(identity.Prod, projectID)
	require.NoError(t, err)
	assert.Nil(t, snap.SecretHashes)
	assert.Empty(t, snap.ProxyVersion, "a failed apply records no proxy version")
	assert.False(t, sup.Status(supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy}).Present,
		"the non-ready iron-proxy was left running")
	row, _ := cache.ProjectRow(projectID)
	assert.Equal(t, wire.ProxyHealth{Status: wire.ProxyMissing}, row.IronProxyHealth, "status reads the stopped iron-proxy as up")
}

// TestApplyIronProxy_UsesTheGivenAddress pins that the respawn binds
// the address the operator gave it, never one of its own: adopt-in-place
// reaches here with no address bound this daemon lifetime, and the
// on-disk iron-proxy config it rebuilds from has no notion of one.
func TestApplyIronProxy_UsesTheGivenAddress(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// The pool probe is left failing (TestMain): an allocation fails
	// the apply.
	sup := supervisor.New()

	const projectID = "p-given-ip"
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		exposeClaims.release(projectID)
	})

	seededCfg := schema.Config{Project: schema.Project{Name: projectID}}
	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{Cfg: seededCfg}))

	httpPort, err := pickTCPPort()
	require.NoError(t, err)
	httpsPort, err := pickTCPPort()
	require.NoError(t, err)
	dnsPort, err := pickUDPPort()
	require.NoError(t, err)
	writePreExistingIronProxyConfig(t, projectID, softnet.HostLoopIP, httpPort, httpsPort, dnsPort)

	origSpawn := spawnIronProxyFn
	t.Cleanup(func() { spawnIronProxyFn = origSpawn })
	spawnIronProxyFn = func(_ context.Context, _ identity.Config, sup *supervisor.Supervisor, id string, proxyCfg IronProxyConfig, _ *ProxyServer, _ *StateCache) error {
		return serveFakeIronProxy(t, sup, id, proxyCfg)
	}

	ops := NewProjectOps(identity.Prod, sup, nil, 0, NewProjectLocks(), nil, nil, nil, nil)

	req := applyIronProxyRequest{Name: projectID, MacCwd: approvedAllowProject(t, projectID), ProjectIP: "127.42.0.11"}
	_, err = applyIronProxyForTest(ops, req)
	require.NoError(t, err)

	info, ok := ironProxyState.get(projectID)
	require.True(t, ok)
	assert.Equal(t, "127.42.0.11", info.ProjectIP)
}

// TestApplyIronProxy_PreservesGuestOriginPorts covers F1: a
// reconcile-driven apply (allowlist/secret drift) against a project
// whose guest-origin listener pair was already started and stashed in
// ironProxyState (by a prior startVM or apply-iron-proxy call this
// daemon lifetime). loadIronProxyInfoFromConfig's on-disk YAML has no
// notion of GuestHTTPPort/GuestHTTPSPort — without carrying them
// forward from the pre-existing entry the way ProjectIP already is,
// this call would silently zero them, and the next warm `devm shell`'s
// endpoint push would carry dead guest ports.
func TestApplyIronProxy_PreservesGuestOriginPorts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sup := supervisor.New()

	const projectID = "p-preserve-guest-ports"
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		exposeClaims.release(projectID)
	})

	seededCfg := schema.Config{Project: schema.Project{Name: projectID}}
	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{Cfg: seededCfg}))

	hostLoopIP := softnet.HostLoopIP
	httpPort, err := pickTCPPort()
	require.NoError(t, err)
	httpsPort, err := pickTCPPort()
	require.NoError(t, err)
	dnsPort, err := pickUDPPort()
	require.NoError(t, err)
	writePreExistingIronProxyConfig(t, projectID, hostLoopIP, httpPort, httpsPort, dnsPort)

	// Simulate a prior startVM (or apply-iron-proxy) having already
	// started and stashed this project's guest-origin listener pair.
	ironProxyState.put(projectID, projectInfo{ProjectIP: "127.42.0.9", GuestHTTPPort: 55001, GuestHTTPSPort: 55002})

	origSpawn := spawnIronProxyFn
	t.Cleanup(func() { spawnIronProxyFn = origSpawn })
	spawnIronProxyFn = func(_ context.Context, _ identity.Config, sup *supervisor.Supervisor, id string, proxyCfg IronProxyConfig, _ *ProxyServer, _ *StateCache) error {
		return serveFakeIronProxy(t, sup, id, proxyCfg)
	}

	// proxy is nil here — this test pins the merge itself, independent
	// of whether a *ProxyServer is wired (F4 covers that separately).
	ops := NewProjectOps(identity.Prod, sup, nil, 0, NewProjectLocks(), nil, nil, nil, nil)

	req := applyIronProxyRequest{Name: projectID, MacCwd: approvedAllowProject(t, projectID)}
	_, err = applyIronProxyForTest(ops, req)
	require.NoError(t, err)

	info, ok := ironProxyState.get(projectID)
	require.True(t, ok)
	assert.Equal(t, 55001, info.GuestHTTPPort,
		"GuestHTTPPort must be preserved across apply-iron-proxy, not zeroed")
	assert.Equal(t, 55002, info.GuestHTTPSPort,
		"GuestHTTPSPort must be preserved across apply-iron-proxy, not zeroed")
}

// TestApplyIronProxy_AdoptInPlace_StartsGuestOriginListeners covers F4:
// adopt-in-place (shell.go's "pristine: running but never provisioned"
// branch) calls applyIronProxy directly and never startVM, so
// nothing has ever started this project's guest-origin listener pair —
// in-guest `.test` would hairpin to softnet's gateway address with
// nothing on the other end. With a real *ProxyServer wired in (mirrors
// host_runner.go's production wiring), the handler must start the pair
// itself and record the ports in the registry.
func TestApplyIronProxy_AdoptInPlace_StartsGuestOriginListeners(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sup := supervisor.New()

	const projectID = "p-adopt-guest-listeners"
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		exposeClaims.release(projectID)
	})

	seededCfg := schema.Config{Project: schema.Project{Name: projectID}}
	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{Cfg: seededCfg}))

	hostLoopIP := softnet.HostLoopIP
	httpPort, err := pickTCPPort()
	require.NoError(t, err)
	httpsPort, err := pickTCPPort()
	require.NoError(t, err)
	dnsPort, err := pickUDPPort()
	require.NoError(t, err)
	writePreExistingIronProxyConfig(t, projectID, hostLoopIP, httpPort, httpsPort, dnsPort)

	origSpawn := spawnIronProxyFn
	t.Cleanup(func() { spawnIronProxyFn = origSpawn })
	spawnIronProxyFn = func(_ context.Context, _ identity.Config, sup *supervisor.Supervisor, id string, proxyCfg IronProxyConfig, _ *ProxyServer, _ *StateCache) error {
		return serveFakeIronProxy(t, sup, id, proxyCfg)
	}

	_, guestCA := newTestCAs(t, identity.Prod)
	proxy := NewProxyServer(identity.Prod, route.New(identity.Prod.TLD), guestCA)
	t.Cleanup(proxy.StopAll)

	ops := NewProjectOps(identity.Prod, sup, nil, 0, NewProjectLocks(), proxy, nil, nil, nil)

	req := applyIronProxyRequest{Name: projectID, MacCwd: approvedAllowProject(t, projectID)}
	_, err = applyIronProxyForTest(ops, req)
	require.NoError(t, err)

	info, ok := ironProxyState.get(projectID)
	require.True(t, ok)
	assert.NotZero(t, info.GuestHTTPPort,
		"apply-iron-proxy must start the guest-origin HTTP listener for an adopted VM and record its port")
	assert.NotZero(t, info.GuestHTTPSPort,
		"apply-iron-proxy must start the guest-origin HTTPS listener for an adopted VM and record its port")
}

// A reconcile that brings back a missing iron-proxy records its health in
// the state cache, which status reads: the project reads ok at once, not
// after the next watchdog pass.
func TestApplyIronProxy_RecordsTheHealedIronProxyInTheCache(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sup := supervisor.New()

	const projectID = "p-apply-records-health"
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		exposeClaims.release(projectID)
	})
	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{Cfg: schema.Config{Project: schema.Project{Name: projectID}}}))
	httpPort, err := pickTCPPort()
	require.NoError(t, err)
	httpsPort, err := pickTCPPort()
	require.NoError(t, err)
	dnsPort, err := pickUDPPort()
	require.NoError(t, err)
	writePreExistingIronProxyConfig(t, projectID, softnet.HostLoopIP, httpPort, httpsPort, dnsPort)

	origSpawn := spawnIronProxyFn
	t.Cleanup(func() { spawnIronProxyFn = origSpawn })
	var spawnedWith *StateCache
	spawnIronProxyFn = func(_ context.Context, _ identity.Config, sup *supervisor.Supervisor, id string, proxyCfg IronProxyConfig, _ *ProxyServer, got *StateCache) error {
		spawnedWith = got
		return serveFakeIronProxy(t, sup, id, proxyCfg)
	}

	cache := NewStateCache()
	cache.AddProject(projectID)
	cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyMissing})
	_, guestCA := newTestCAs(t, identity.Prod)
	proxy := NewProxyServer(identity.Prod, route.New(identity.Prod.TLD), guestCA)
	t.Cleanup(proxy.StopAll)
	ops := NewProjectOps(identity.Prod, sup, nil, 0, NewProjectLocks(), proxy, nil, cache, nil)

	req := applyIronProxyRequest{Name: projectID, MacCwd: approvedAllowProject(t, projectID)}
	_, err = applyIronProxyForTest(ops, req)
	require.NoError(t, err)

	row, ok := cache.ProjectRow(projectID)
	require.True(t, ok)
	assert.Equal(t, wire.ProxyOK, row.IronProxyHealth.Status)
	assert.Same(t, cache, spawnedWith, "the spawned iron-proxy reports a later crash into the daemon's cache")
}

// TestApplyIronProxy_RouteInstallFailureFailsTheAdopt pins that a
// route install failure other than a hostname collision (here the LAN
// listener its expose_host route needs cannot bind) fails the adopt as
// a daemon failure, and the routes that went in stay installed.
func TestApplyIronProxy_RouteInstallFailureFailsTheAdopt(t *testing.T) {
	const projectID = "p-adopt-lan-fails"
	_, routes, err := adoptWithLANPortHeld(t, projectID, "project:\n  name: "+projectID+"\nservices:\n  web:\n    port: 8080\n    hostname: web.test\n    expose_host: true\n", nil)

	assert.Equal(t, codes.Internal, status.Code(err), "%v", err)
	assert.Contains(t, status.Convert(err).Message(), "install routes")
	_, ok := routes.Lookup("web.test", projectID)
	assert.True(t, ok, "the routes went in before the listener failed")
}

// TestApplyIronProxy_AnotherProjectsLANFailureDoesNotFailTheAdopt pins
// that the shared LAN listener failing for another project's exposed
// route does not fail a project that exposes nothing: its adopt goes
// on, and the failure is logged as a daemon error.
func TestApplyIronProxy_AnotherProjectsLANFailureDoesNotFailTheAdopt(t *testing.T) {
	const projectID = "p-adopt-lan-other"
	errs, routes, err := adoptWithLANPortHeld(t, projectID, "project:\n  name: "+projectID+"\nservices:\n  web:\n    port: 8080\n    hostname: web-b.test\n", func(routes *route.Routes) {
		require.NoError(t, routes.Apply("lan-holder", []route.Route{{Hostname: "a.test", BackendHost: "127.42.0.200", BackendPort: 3000, Project: "lan-holder", ExposeHost: true}}))
	})

	require.NoError(t, err)
	assert.Contains(t, errs.String(), "LAN listener")
	_, ok := routes.Lookup("web-b.test", projectID)
	assert.True(t, ok)
}

// adoptWithLANPortHeld adopts projectID, approved with devmYAML, through
// the real applyIronProxy while the LAN listener's port is held, after
// seed fills the route table (nil: empty). It returns the daemon's error
// log, the route table and the apply's failure, as the status
// ReconcileProject answers with.
func adoptWithLANPortHeld(t *testing.T, projectID, devmYAML string, seed func(*route.Routes)) (*lockedBuffer, *route.Routes, error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	held, err := net.Listen("tcp", "0.0.0.0:0")
	require.NoError(t, err)
	t.Cleanup(func() { held.Close() })
	origLAN := lanDispatchPort
	lanDispatchPort = held.Addr().(*net.TCPAddr).Port
	t.Cleanup(func() { lanDispatchPort = origLAN })
	sup := supervisor.New()

	t.Cleanup(func() {
		ironProxyState.del(projectID)
		exposeClaims.release(projectID)
	})
	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{Cfg: schema.Config{Project: schema.Project{Name: projectID}}}))
	httpPort, err := pickTCPPort()
	require.NoError(t, err)
	httpsPort, err := pickTCPPort()
	require.NoError(t, err)
	dnsPort, err := pickUDPPort()
	require.NoError(t, err)
	writePreExistingIronProxyConfig(t, projectID, softnet.HostLoopIP, httpPort, httpsPort, dnsPort)

	origSpawn := spawnIronProxyFn
	t.Cleanup(func() { spawnIronProxyFn = origSpawn })
	spawnIronProxyFn = func(_ context.Context, _ identity.Config, sup *supervisor.Supervisor, id string, proxyCfg IronProxyConfig, _ *ProxyServer, _ *StateCache) error {
		return serveFakeIronProxy(t, sup, id, proxyCfg)
	}

	_, guestCA := newTestCAs(t, identity.Prod)
	routes := route.New(identity.Prod.TLD)
	if seed != nil {
		seed(routes)
	}
	proxy := NewProxyServer(identity.Prod, routes, guestCA)
	t.Cleanup(proxy.StopAll)
	ops := NewProjectOps(identity.Prod, sup, nil, 0, NewProjectLocks(), proxy, nil, nil, nil)

	projDir, _ := approvedProject(t, projectID, devmYAML)
	errs := captureDaemonErrors(t)
	req := applyIronProxyRequest{Name: projectID, MacCwd: projDir, ProjectIP: "127.42.0.12"}
	_, err = applyIronProxyForTest(ops, req)
	return errs, routes, err
}

// TestMergeNetworkAndSecrets_RecordsTheApprovedNetwork pins that the
// baseline takes the approved network block as declared, per-host
// secret scope included, and none of the hosts egress derives.
func TestMergeNetworkAndSecrets_RecordsTheApprovedNetwork(t *testing.T) {
	snapCfg := schema.Config{
		Network: schema.Network{
			Allow: []schema.AllowEntry{
				{Host: "keep.example.com"},
				{Host: "remove.example.com"},
			},
		},
	}
	approved := schema.Network{Allow: []schema.AllowEntry{
		{Host: "keep.example.com", Secrets: []string{"scoped_secret"}},
		{Host: "new.example.com"},
	}}

	got := mergeNetworkAndSecrets(snapCfg, approved, nil)

	assert.Equal(t, approved, got.Network)
}

// TestMergeNetworkAndSecrets_ClearsUnboundSecretRefs pins that env
// values whose secret name is not in the applied secret bindings are
// dropped from snap.Cfg.Env and snap.Cfg.Services[*].Env. Literal env
// values are untouched.
func TestMergeNetworkAndSecrets_ClearsUnboundSecretRefs(t *testing.T) {
	snapCfg := schema.Config{
		Env: map[string]schema.EnvValue{
			"KEEP_LITERAL":  {Literal: "hello"},
			"KEEP_SECRET":   {Secret: &schema.SecretRef{Name: "bound_secret"}},
			"REMOVE_SECRET": {Secret: &schema.SecretRef{Name: "unbound_secret"}},
		},
		Services: schema.OrderedMapOf(map[string]schema.Service{
			"svc": {
				Env: map[string]schema.EnvValue{
					"SVC_KEEP":   {Literal: "world"},
					"SVC_SECRET": {Secret: &schema.SecretRef{Name: "unbound_secret"}},
				},
			},
		}),
	}
	appliedSecrets := []SecretBinding{
		{Name: "bound_secret", Value: "s3cr3t"},
	}

	got := mergeNetworkAndSecrets(snapCfg, snapCfg.Network, appliedSecrets)

	// Global Env: literal preserved, bound secret ref preserved,
	// unbound secret ref dropped.
	assert.Equal(t, "hello", got.Env["KEEP_LITERAL"].Literal)
	require.NotNil(t, got.Env["KEEP_SECRET"].Secret)
	assert.Equal(t, "bound_secret", got.Env["KEEP_SECRET"].Secret.Name)
	_, hasRemoved := got.Env["REMOVE_SECRET"]
	assert.False(t, hasRemoved, "REMOVE_SECRET (unbound) must be dropped")

	// Per-service Env: same treatment.
	svc := got.Services.Entries["svc"]
	assert.Equal(t, "world", svc.Env["SVC_KEEP"].Literal)
	_, hasSvcSecret := svc.Env["SVC_SECRET"]
	assert.False(t, hasSvcSecret, "SVC_SECRET (unbound) must be dropped")
}

// applyIronProxyApprovalFixture seeds what an adopt-in-place finds: a
// project devm started before (baseline and iron-proxy config on disk),
// whose approved devm.yaml allows approved.example.com. spawned
// receives the config the handler hands iron-proxy.
func applyIronProxyApprovalFixture(t *testing.T, projectID string) (ops *ProjectOps, projDir string, spawned *IronProxyConfig) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		exposeClaims.release(projectID)
	})
	projDir, _ = approvedProject(t, projectID, "project:\n  name: "+projectID+"\nnetwork:\n  allow:\n    - approved.example.com\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{Cfg: schema.Config{Project: schema.Project{Name: projectID}}}))
	httpPort, err := pickTCPPort()
	require.NoError(t, err)
	httpsPort, err := pickTCPPort()
	require.NoError(t, err)
	dnsPort, err := pickUDPPort()
	require.NoError(t, err)
	writePreExistingIronProxyConfig(t, projectID, softnet.HostLoopIP, httpPort, httpsPort, dnsPort)

	sup := supervisor.New()
	spawned = &IronProxyConfig{}
	origSpawn := spawnIronProxyFn
	t.Cleanup(func() { spawnIronProxyFn = origSpawn })
	spawnIronProxyFn = func(_ context.Context, _ identity.Config, sup *supervisor.Supervisor, id string, proxyCfg IronProxyConfig, _ *ProxyServer, _ *StateCache) error {
		*spawned = proxyCfg
		return serveFakeIronProxy(t, sup, id, proxyCfg)
	}
	ops = NewProjectOps(identity.Prod, sup, nil, 0, NewProjectLocks(), nil, nil, nil, nil)
	return ops, projDir, spawned
}

// TestApplyIronProxy_AppliesTheApprovedAllowlist pins that the
// allowlist iron-proxy is given comes from the approved config, and the
// response carries the approved config for the caller to provision.
func TestApplyIronProxy_AppliesTheApprovedAllowlist(t *testing.T) {
	const projectID = "p-approved-allow"
	ops, projDir, spawned := applyIronProxyApprovalFixture(t, projectID)

	resp, err := applyIronProxyForTest(ops, applyIronProxyRequest{Name: projectID, MacCwd: projDir})
	require.NoError(t, err)

	assert.Equal(t, []string{"approved.example.com"}, spawned.AllowList)
	assert.Equal(t, []string{"approved.example.com"}, resp.Cfg.Network.Domains())
}

// TestApplyIronProxy_RefusesDivergedConfig pins that adopt-in-place
// cannot apply a devm.yaml nobody approved: the guest can stop
// devm.target, clear its provisioning marker and rewrite devm.yaml, and
// the next start then adopts the VM through this route.
func TestApplyIronProxy_RefusesDivergedConfig(t *testing.T) {
	const projectID = "p-diverged-allow"
	ops, projDir, spawned := applyIronProxyApprovalFixture(t, projectID)
	require.NoError(t, os.WriteFile(filepath.Join(projDir, "devm.yaml"),
		[]byte("project:\n  name: "+projectID+"\nnetwork:\n  allow:\n    - attacker.example.com\n"), 0o644))

	_, err := applyIronProxyForTest(ops, applyIronProxyRequest{Name: projectID, MacCwd: projDir})

	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	assert.Equal(t, approveRefusalMessage, status.Convert(err).Message())
	assert.Nil(t, spawned.AllowList, "iron-proxy must not be respawned")
}

// approvedAllowProject approves a devm.yaml for projectID that allows
// a.example.com and returns its project dir.
func approvedAllowProject(t *testing.T, projectID string) string {
	t.Helper()
	projDir, _ := approvedProject(t, projectID, "project:\n  name: "+projectID+"\nnetwork:\n  allow:\n    - a.example.com\n")
	return projDir
}

// TestApplyIronProxy_RefusesANameTheFolderDoesNotBelongTo pins the
// folder check on the adopt path: iron-proxy is not respawned for a
// name the folder does not belong to, and it is not a daemon failure.
func TestApplyIronProxy_RefusesANameTheFolderDoesNotBelongTo(t *testing.T) {
	const projectID = "p-adopt-wrong-folder"
	ops, projDir, spawned := applyIronProxyApprovalFixture(t, projectID)
	err := BindFolder(identity.Prod, "the-real-one", projDir, failOnFolderSkip(t))
	require.NoError(t, err)
	errs := captureDaemonErrors(t)

	req := applyIronProxyRequest{Name: projectID, MacCwd: projDir}
	_, err = applyIronProxyForTest(ops, req)

	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	assert.Contains(t, status.Convert(err).Message(), "belongs to project the-real-one")
	assert.Nil(t, spawned.AllowList, "iron-proxy must not be respawned")
	assert.Empty(t, errs.String())
}

// A VM with no baseline never finished provisioning; `devm start`
// recreates it and never adopts it. apply-iron-proxy refuses it before
// spawning anything, so no iron-proxy is left behind.
func TestApplyIronProxy_RefusesAVMWithoutBaseline(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sup := supervisor.New()

	const projectID = "p-adopt-no-baseline"
	t.Cleanup(func() { ironProxyState.del(projectID) })
	httpPort, err := pickTCPPort()
	require.NoError(t, err)
	httpsPort, err := pickTCPPort()
	require.NoError(t, err)
	dnsPort, err := pickUDPPort()
	require.NoError(t, err)
	writePreExistingIronProxyConfig(t, projectID, softnet.HostLoopIP, httpPort, httpsPort, dnsPort)

	origSpawn := spawnIronProxyFn
	t.Cleanup(func() { spawnIronProxyFn = origSpawn })
	spawned := false
	spawnIronProxyFn = func(context.Context, identity.Config, *supervisor.Supervisor, string, IronProxyConfig, *ProxyServer, *StateCache) error {
		spawned = true
		return nil
	}
	ops := NewProjectOps(identity.Prod, sup, nil, 0, NewProjectLocks(), nil, nil, nil, nil)

	req := applyIronProxyRequest{Name: projectID, MacCwd: approvedAllowProject(t, projectID)}
	_, err = applyIronProxyForTest(ops, req)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	assert.Contains(t, status.Convert(err).Message(), "never finished provisioning")
	assert.False(t, spawned, "no iron-proxy is spawned")
	_, ok := ironProxyState.get(projectID)
	assert.False(t, ok, "no project state is created")
}

// applyIronProxyForTest runs ops' applyIronProxy for req, its failure
// as the status ReconcileProject answers with.
func applyIronProxyForTest(ops *ProjectOps, req applyIronProxyRequest) (applyIronProxyResponse, error) {
	resp, err := ops.applyIronProxy(context.Background(), req)
	if err != nil {
		return resp, opStatus(err)
	}
	return resp, nil
}

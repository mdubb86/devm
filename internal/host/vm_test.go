package host

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/logstore"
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

// TestIsSoftnetAlreadyGone_BenignErrors pins the field-report fix: a
// softnet control dial that fails with ENOENT (socket file never
// created, or already cleaned up) or ECONNREFUSED (socket inode
// lingering but listener dead) means softnet is not running — the
// shutdown goal is already met and the stop must NOT log a
// scary daemon error for it. Any other dial failure (I/O error,
// timeout) stays a real error.
func TestIsSoftnetAlreadyGone_BenignErrors(t *testing.T) {
	t.Run("ENOENT direct", func(t *testing.T) {
		assert.True(t, isSoftnetAlreadyGone(fs.ErrNotExist))
	})
	t.Run("ENOENT wrapped by net.OpError (what DialTimeout returns)", func(t *testing.T) {
		err := &net.OpError{Op: "dial", Net: "unix", Err: fs.ErrNotExist}
		wrapped := fmt.Errorf("dial softnet control socket /tmp/x.sock: %w", err)
		assert.True(t, isSoftnetAlreadyGone(wrapped))
	})
	t.Run("ECONNREFUSED wrapped", func(t *testing.T) {
		err := &net.OpError{Op: "dial", Net: "unix", Err: syscall.ECONNREFUSED}
		wrapped := fmt.Errorf("dial softnet control socket /tmp/x.sock: %w", err)
		assert.True(t, isSoftnetAlreadyGone(wrapped))
	})
	t.Run("other I/O error", func(t *testing.T) {
		assert.False(t, isSoftnetAlreadyGone(errors.New("permission denied")))
	})
	t.Run("timeout", func(t *testing.T) {
		assert.False(t, isSoftnetAlreadyGone(context.DeadlineExceeded))
	})
}

// A stop that keeps the VM keeps the project's cache row and marks its
// VM stopped and its iron-proxy missing.
//
// The fake tart binary reports the VM absent on `list` so
// gracefulStopVM's poll returns on its very first check instead of
// waiting out the real 45s grace timeout.
func TestVMStop_KeepsTheRowAndMarksItStopped(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	binPath := filepath.Join(t.TempDir(), "tart-fake")
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\ncase \"$1\" in\n  list) echo '[]' ;;\nesac\nexit 0\n"), 0o755))
	tr := tart.New()
	tr.Path = binPath

	ironProxyState.put("proj-stop", projectInfo{})
	t.Cleanup(func() { ironProxyState.del("proj-stop") })

	cache := NewStateCache()
	cache.AddProject("proj-stop")
	cache.SetVMState("proj-stop", VMRunning)
	cache.SetIronProxyHealth("proj-stop", wire.ProxyHealth{Status: wire.ProxyOK})
	ops := NewProjectOps(identity.Prod, supervisor.New(), tr, 0, NewProjectLocks(), nil, nil, cache, nil)

	require.NoError(t, ops.stopVM(t.Context(), "proj-stop", false))

	row, ok := cache.ProjectRow("proj-stop")
	require.True(t, ok, "a non-destroy stop must keep the project's cache row")
	assert.Equal(t, VMStopped, row.VMState, "cache must reflect the VM as stopped")
	assert.Equal(t, wire.ProxyMissing, row.IronProxyHealth.Status, "cache must reflect iron-proxy as torn down")
}

// TestVMCrashCallback_WritesVMStoppedToCache pins the onUnexpectedExit
// hook startVM wires into sup.Spawn for the VM's tart-run process
// (see vmCrashCallback + supervisor.Spawn's OnUnexpectedExit mechanism,
// exercised end-to-end at the supervisor layer by
// TestSpawn_OnUnexpectedExitFiresOnCrash). Confirms the closure itself
// writes the right project's VMState to stopped, and is nil-safe.
func TestVMCrashCallback_WritesVMStoppedToCache(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("proj")
	cache.SetVMState("proj", VMRunning)

	vmCrashCallback(cache, "proj")()

	row, ok := cache.ProjectRow("proj")
	require.True(t, ok)
	assert.Equal(t, VMStopped, row.VMState)

	assert.NotPanics(t, func() { vmCrashCallback(nil, "proj")() }, "nil cache must be a safe no-op")
}

// A crash callback that fires after a destroy removed the row, or
// during a first start that never created one, leaves no row behind.
func TestVMCrashCallback_NoCacheRow_NotCreated(t *testing.T) {
	cache := NewStateCache()
	vmCrashCallback(cache, "proj")()
	_, ok := cache.ProjectRow("proj")
	assert.False(t, ok)
}

// TestVMStop_Destroy_RemovesCacheRow verifies a teardown's VM stop
// (destroy) removes the project's cache row entirely, rather than
// just marking the VM stopped — RemoveProject, not SetVMState.
func TestVMStop_Destroy_RemovesCacheRow(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repoRoot := t.TempDir()

	binPath := filepath.Join(repoRoot, "tart-fake")
	script := "#!/bin/sh\ncase \"$1\" in\n  list) echo '[]' ;;\nesac\nexit 0\n"
	require.NoError(t, os.WriteFile(binPath, []byte(script), 0o755))
	tr := tart.New()
	tr.Path = binPath

	ironProxyState.put("proj-destroy", projectInfo{})
	t.Cleanup(func() { ironProxyState.del("proj-destroy") })

	locks := NewProjectLocks()
	sup := supervisor.New()
	cache := NewStateCache()
	cache.AddProject("proj-destroy")
	cache.SetVMState("proj-destroy", VMRunning)
	ops := NewProjectOps(identity.Prod, sup, tr, 0, locks, nil, nil, cache, nil)

	require.NoError(t, ops.stopVM(t.Context(), "proj-destroy", true))

	_, ok := cache.ProjectRow("proj-destroy")
	assert.False(t, ok, "a destroy stop must remove the project's cache row entirely")
}

// TestEndpointFrom_MapsAllFieldsToLoopback verifies endpointFrom — the
// single builder behind every setPolicy push — wires each projectInfo port
// to its own 127.0.0.1:<port> field on the returned Endpoint, with no
// cross-field swaps (e.g. HTTPS getting the DNS port).
func TestEndpointFrom_MapsAllFieldsToLoopback(t *testing.T) {
	info := projectInfo{
		HTTPPort:       5001,
		HTTPSPort:      5002,
		DNSPort:        5003,
		GuestHTTPPort:  5005,
		GuestHTTPSPort: 5006,
	}
	const ntpPort = 5004

	ep := endpointFrom("proj", info, ntpPort, "test")

	assert.Equal(t, "127.0.0.1:5001", ep.HTTP)
	assert.Equal(t, "127.0.0.1:5002", ep.HTTPS)
	assert.Equal(t, "127.0.0.1:5003", ep.DNS)
	assert.Equal(t, "127.0.0.1:5004", ep.NTP)
	assert.Equal(t, "127.0.0.1:5005", ep.GuestHTTP)
	assert.Equal(t, "127.0.0.1:5006", ep.GuestHTTPS)
}

// TestEndpointFrom_IncludesMacPortsAndPeerHairpins proves the two
// reverse-hairpin fields land on the pushed envelope:
//
//   - MacPorts is read straight off projectInfo (set at config-apply
//     from cfg.MacServices).
//   - PeerHairpins is resolved live against peersState +
//     ironProxyState — once a peer's guest-origin HTTPS listener
//     binds, the map carries its port even though the pushing
//     project's own projectInfo never saw it.
func TestEndpointFrom_IncludesMacPortsAndPeerHairpins(t *testing.T) {
	origIron := ironProxyState
	origPeers := peersState
	ironProxyState = newIronProxyStore()
	peersState = newPeersIndex()
	t.Cleanup(func() {
		ironProxyState = origIron
		peersState = origPeers
	})

	// Peer B has its guest-origin HTTPS listener bound at 61234.
	ironProxyState.put("B", projectInfo{GuestHTTPSPort: 61234})
	// Pushing project A declares a mac_service (port 3000, 5432) and
	// peer B.
	peersState.setPeers("A", []string{"B"})
	infoA := projectInfo{
		HTTPPort:  11080,
		HTTPSPort: 11443,
		DNSPort:   11053,
		MacPorts:  []int{3000, 5432},
	}

	ep := endpointFrom("A", infoA, 51234, "test")

	assert.Equal(t, []int{3000, 5432}, ep.MacPorts)
	require.Len(t, ep.PeerHairpins, 1)
	assert.Equal(t, "127.0.0.1:61234", ep.PeerHairpins["B.test"],
		"peer-hairpin map must use <peer>.<tld> keys and the peer's live GuestHTTPSPort")
}

// TestMacPortsForProject_AppendsSSHPortsWhenEnabled pins the
// config-apply-side rule: when cfg.ssh is non-empty and the
// per-project devm-jump + agent-bridge listeners are bound,
// macPortsForProject returns the user-declared mac_services ports PLUS
// those two auto-added ports. Without both conditions it returns just
// the mac_services ports — nothing silently appends when ssh is unset,
// and zero-port snapshots (listeners not yet bound) are skipped.
func TestMacPortsForProject_AppendsSSHPortsWhenEnabled(t *testing.T) {
	runtimeDir := t.TempDir()
	_, guestCA := newTestCAs(t, identity.Prod)
	proxy := NewProxyServer(identity.Prod, route.New(identity.Prod.TLD), guestCA)

	jumpPort, bridgePort, err := proxy.StartSSHJumpListeners(
		"projX", runtimeDir,
		[]schema.ResolvedSSHTarget{{Alias: "a", HostName: "127.0.0.1", Port: 22}},
	)
	require.NoError(t, err)
	t.Cleanup(func() { proxy.StopProjectListeners("projX") })
	require.NotZero(t, jumpPort)
	require.NotZero(t, bridgePort)

	ssh := []string{"a"}
	cfgWithSSH := schema.Config{
		Project: schema.Project{Name: "projX"},
		SSH:     &ssh,
		MacServices: []*schema.MacService{
			{Name: "api", Port: 3000},
			{Name: "db", Port: 5432},
		},
	}

	gotWithSSH := macPortsForProject(cfgWithSSH, "projX", proxy)
	assert.Contains(t, gotWithSSH, 3000)
	assert.Contains(t, gotWithSSH, 5432)
	assert.Contains(t, gotWithSSH, jumpPort,
		"macPortsForProject must include the bound jump port when ssh is set")
	assert.Contains(t, gotWithSSH, bridgePort,
		"macPortsForProject must include the bound agent-bridge port when ssh is set")

	// SSH nil → no auto-added ports.
	cfgNoSSH := schema.Config{
		Project:     schema.Project{Name: "projX"},
		MacServices: cfgWithSSH.MacServices,
	}
	gotNoSSH := macPortsForProject(cfgNoSSH, "projX", proxy)
	assert.Equal(t, []int{3000, 5432}, gotNoSSH)

	// SSH empty slice → no auto-added ports (feature off).
	empty := []string{}
	cfgEmptySSH := cfgWithSSH
	cfgEmptySSH.SSH = &empty
	gotEmptySSH := macPortsForProject(cfgEmptySSH, "projX", proxy)
	assert.Equal(t, []int{3000, 5432}, gotEmptySSH)

	// SSH set but listeners not bound (fresh project id) → skip the
	// zero snapshot entirely, no zero ports leak into the slice.
	gotUnbound := macPortsForProject(cfgWithSSH, "projY-unbound", proxy)
	assert.Equal(t, []int{3000, 5432}, gotUnbound)

	// proxy == nil (adoption rehydrates MacPorts before any SSH-jump
	// listener has been rebound) → just the mac_services ports; the
	// post-rebind push adds the auto-added ports.
	gotNilProxy := macPortsForProject(cfgWithSSH, "projX", nil)
	assert.Equal(t, []int{3000, 5432}, gotNilProxy)
}

// TestEndpointFrom_IncludesSSHPortsWhenSet pins that endpointFrom
// plumbs every entry of info.MacPorts through — including the
// auto-added devm-jump + agent-bridge ports a config-apply pass stores
// there when cfg.ssh is non-empty. No filtering, no ordering
// assumption: softnet treats every entry the same (NATAliasIP admit
// pin in the softnet contract tests). The config-apply side owns
// deciding which ports land in the slice; endpointFrom's job here is
// just the passthrough.
func TestEndpointFrom_IncludesSSHPortsWhenSet(t *testing.T) {
	origIron := ironProxyState
	origPeers := peersState
	ironProxyState = newIronProxyStore()
	peersState = newPeersIndex()
	t.Cleanup(func() {
		ironProxyState = origIron
		peersState = origPeers
	})

	info := projectInfo{
		HTTPPort:  1,
		HTTPSPort: 2,
		DNSPort:   3,
		// 123 stands in for jumpPort, 456 for agentBridgePort, 3000
		// for a user-declared mac_services entry.
		MacPorts: []int{123, 456, 3000},
	}
	ep := endpointFrom("projX", info, 51234, "test")

	gotHas := func(p int) bool {
		for _, mp := range ep.MacPorts {
			if mp == p {
				return true
			}
		}
		return false
	}
	if !gotHas(123) {
		t.Errorf("endpoint MacPorts missing jump port 123, got %v", ep.MacPorts)
	}
	if !gotHas(456) {
		t.Errorf("endpoint MacPorts missing bridge port 456, got %v", ep.MacPorts)
	}
	if !gotHas(3000) {
		t.Errorf("endpoint MacPorts missing user-declared mac_services 3000, got %v", ep.MacPorts)
	}
}

// TestVMStart_RegistersReservedHealthRoute pins that after a successful
// startVM, the routes table has an entry for _devm.<project>.test
// pointing at 127.0.0.1:route.DevmServePort inside the guest — the route the
// Mac watchdog (Task 7) probes to reach devm-serve's /v1/health. This
// drives startVM's handler end to end: fake tart (VM reported
// pre-existing so Clone is skipped, `tart exec ... true` satisfies
// waitVMExecReady), a fake softnet control-socket listener acking
// setExposeMap, and a fake iron-proxy (fakeIronProxySpawn) so no real iron-proxy
// process is started.
func TestVMStart_RegistersReservedHealthRoute(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "proj-route-health"

	origSpawn := ironProxySpawn
	ironProxySpawn = fakeIronProxySpawn(t)
	t.Cleanup(func() { ironProxySpawn = origSpawn })
	t.Cleanup(func() { policyAuthority.StopServing(project) })

	t.Cleanup(func() { ironProxyState.del(project) })

	// Fake `tart` on $PATH: satisfies both tart.Tart's t.Path-based
	// calls (List/Run) and waitVMExecReady's literal exec.Command("tart",
	// "exec", ...), which shells out by bare name rather than through
	// the *tart.Tart wrapper.
	binDir := t.TempDir()
	tartScript := fmt.Sprintf(`#!/bin/sh
case "$1" in
  list) echo '[{"Name":%q,"State":"stopped"}]' ;;
  exec) exit 0 ;;
  run) sleep 30 ;;
esac
exit 0
`, project)
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "tart"), []byte(tartScript), 0o755))
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	tr := tart.New()
	tr.Path = "tart"

	sup := supervisor.New()
	t.Cleanup(func() {
		_ = sup.Stop(context.Background(), supervisor.Key{ProjectID: project, Role: supervisor.RoleVM})
	})

	t.Cleanup(func() {
		ironProxyState.del(project)
		softnetState.del(project)
		exposeClaims.release(project)
	})

	// Fake softnet control socket: acks setExposeMap (fatal if unacked)
	// and silently accepts setTestHosts (fire-and-forget, non-fatal).
	// The setExposeMap line is captured so the test can assert its
	// contents below — this is the wire evidence that route.DevmServePort
	// (8940) was auto-exposed alongside :22, not just that some line
	// arrived.
	require.NoError(t, ensureSoftnetSockDir(SoftnetSockDir(identity.Prod)))
	sockPath := SoftnetControlSock(identity.Prod, project)
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	exposeLines := make(chan string, 1)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadString('\n')
				if err != nil {
					return
				}
				if strings.Contains(line, `"op":"setExposeMap"`) {
					select {
					case exposeLines <- line:
					default:
					}
					_, _ = c.Write([]byte(`{"ok":true}` + "\n"))
				}
			}(c)
		}
	}()

	macCwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"),
		[]byte("project:\n  name: "+project+"\n"), 0o644))
	approveFolderForTest(t, identity.Prod, project, macCwd)

	routes := route.New(identity.Prod.TLD)
	ops := NewProjectOps(identity.Prod, sup, tr, 0, NewProjectLocks(), nil, routes, NewStateCache(), nil)

	_, err = ops.startVM(t.Context(), VMStartRequest{Name: project, MacCwd: macCwd, ProjectIP: vmTestIP})
	require.NoError(t, err)

	rt, ok := routes.Lookup("_devm."+project+".test", project)
	require.True(t, ok, "reserved health route must be registered after startVM")
	assert.Equal(t, route.DevmServePort, rt.BackendPort)
	// BackendHost must be the guest-reachable projectIP, not the Mac's
	// own loopback — 127.0.0.1 on the Mac daemon's side is the Mac
	// itself, not softnet's forward-to-guest alias, so a route baked
	// with it dials nothing.
	assert.Equal(t, vmTestIP, rt.BackendHost)
	assert.NotEqual(t, "127.0.0.1", rt.BackendHost)
	assert.Equal(t, project, rt.Project)

	select {
	case line := <-exposeLines:
		// devm-serve's health port must be auto-exposed on projectIP
		// alongside :22 — this is what makes the reserved route's
		// projectIP:8940 dial above actually reach the guest.
		assert.Contains(t, line, fmt.Sprintf(`"guest_port":%d`, route.DevmServePort))
		assert.Contains(t, line, fmt.Sprintf(`"bind_ip":%q`, vmTestIP))
	default:
		t.Fatal("no setExposeMap line captured from fake softnet control socket")
	}
}

// approveFolderForTest approves macCwd's config files for project, as
// `devm approve` would; no start approves anything on its own.
func approveFolderForTest(t *testing.T, cfg identity.Config, project, macCwd string) {
	t.Helper()
	files, err := config.ReadFiles(macCwd)
	require.NoError(t, err)
	require.NoError(t, approve.NewStore(cfg).Write(project, files.DevmYAML, files.MeYAML, files.DevmSH, files.DevmMeSH, nil, "user"))
}

// runVMStartForTest runs startVM for project with macCwd as its config
// dir, against a fake tart, softnet socket and iron-proxy spawn, and
// requires it to succeed. HOME must already be a temp dir.
func runVMStartForTest(t *testing.T, project, macCwd string, cache *StateCache) {
	t.Helper()
	_, err := startVMForTest(t, project, macCwd, cache)
	require.NoError(t, err)
}

// startVMForTest runs startVM for project with macCwd as its config
// dir, against a fake tart, softnet socket and iron-proxy spawn, and
// returns its result. HOME must already be a temp dir.
func startVMForTest(t *testing.T, project, macCwd string, cache *StateCache) (VMStartResponse, error) {
	t.Helper()
	ops := vmStartOpsForTest(t, project, cache, supervisor.New())
	return ops.startVM(t.Context(), VMStartRequest{Name: project, MacCwd: macCwd, ProjectIP: vmTestIP})
}

// vmStartOpsForTest returns project operations wired to sup, ready to
// start project against a fake tart, softnet socket and iron-proxy
// spawn. HOME must already be a temp dir.
func vmStartOpsForTest(t *testing.T, project string, cache *StateCache, sup *supervisor.Supervisor) *ProjectOps {
	t.Helper()

	origSpawn := ironProxySpawn
	ironProxySpawn = fakeIronProxySpawn(t)
	t.Cleanup(func() { ironProxySpawn = origSpawn })
	t.Cleanup(func() { policyAuthority.StopServing(project) })

	t.Cleanup(func() { ironProxyState.del(project) })

	// Fake `tart` on $PATH: satisfies both tart.Tart's t.Path-based
	// calls (List/Run) and waitVMExecReady's literal exec.Command("tart",
	// "exec", ...), which shells out by bare name rather than through
	// the *tart.Tart wrapper.
	binDir := t.TempDir()
	// Every tart invocation is logged to $TART_LOG when a test sets it,
	// and to $TART_PROBE_LOG while $TART_PROBE_PID is alive. `tart set`
	// creates $TART_SET_HOLD.entered, then waits until $TART_SET_HOLD
	// exists, when a test sets it. `tart run`
	// prints $TART_RUN_OUT, then the same behind softnet's prefix, when
	// a test sets it.
	tartScript := fmt.Sprintf(`#!/bin/sh
[ -n "$TART_LOG" ] && echo "$@" >> "$TART_LOG"
[ -n "$TART_PROBE_PID" ] && kill -0 "$TART_PROBE_PID" 2>/dev/null && echo "$@" >> "$TART_PROBE_LOG"
case "$1" in
  list) if [ -n "$TART_NO_VM" ]; then echo '[]'; else echo '[{"Name":%q,"State":"stopped"}]'; fi ;;
  exec) exit 0 ;;
  set) if [ -n "$TART_SET_HOLD" ]; then touch "$TART_SET_HOLD.entered"; while [ ! -e "$TART_SET_HOLD" ]; do sleep 0.01; done; fi ;;
  run) [ -n "$TART_RUN_OUT" ] && echo "$TART_RUN_OUT" && echo "[softnet] $TART_RUN_OUT"; sleep 30 ;;
esac
exit 0
`, project)
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "tart"), []byte(tartScript), 0o755))
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	tr := tart.New()
	tr.Path = "tart"

	t.Cleanup(func() {
		_ = sup.Stop(context.Background(), supervisor.Key{ProjectID: project, Role: supervisor.RoleVM})
	})

	t.Cleanup(func() {
		ironProxyState.del(project)
		softnetState.del(project)
		exposeClaims.release(project)
	})

	// Fake softnet control socket: acks setExposeMap (fatal if unacked)
	// and silently accepts setTestHosts (fire-and-forget, non-fatal).
	require.NoError(t, ensureSoftnetSockDir(SoftnetSockDir(identity.Prod)))
	sockPath := SoftnetControlSock(identity.Prod, project)
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadString('\n')
				if err != nil {
					return
				}
				if strings.Contains(line, `"op":"setExposeMap"`) {
					_, _ = c.Write([]byte(`{"ok":true}` + "\n"))
				}
			}(c)
		}
	}()

	return NewProjectOps(identity.Prod, sup, tr, 0, NewProjectLocks(), nil, route.New(identity.Prod.TLD), cache, nil)
}

// The VM's output becomes the project's vm records, and its softnet
// lines the project's softnet records.
func TestVMStart_TheVMsOutputIsLoggedUnderTheProject(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	prev, out, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(out)
		log.SetFlags(flags)
	})
	var buf lockedBuffer
	daemonlog.Install(&buf, "daemon")
	const project = "proj-vm-out"
	macCwd, _ := approvedProject(t, project, "project:\n  name: "+project+"\n")
	t.Setenv("TART_RUN_OUT", "vm says hi")

	runVMStartForTest(t, project, macCwd, NewStateCache())

	got := map[string]logstore.Record{}
	require.Eventually(t, func() bool {
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			r, err := logstore.ParseRecord([]byte(line))
			if err == nil && r.Msg == "vm says hi" {
				got[r.Source] = r
			}
		}
		return len(got) == 2
	}, 15*time.Second, 20*time.Millisecond, "the VM's lines did not reach the log:\n%s", buf.String())
	for _, source := range []string{"vm", "softnet"} {
		require.Contains(t, got, source)
		assert.Equal(t, project, got[source].Project, source)
		assert.Equal(t, "INFO", got[source].Level, source)
	}
}

// startSleepForTest starts a sleep outside the supervisor, as a
// process the previous daemon left running would be, and returns its
// PID. It is killed when the test ends.
func startSleepForTest(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	return cmd.Process.Pid
}

// alive reports whether pid is a live process. A process this test
// started and that has exited is reaped by its waiter, so a dead child
// reads as gone, not as a zombie.
func alive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// startVM stops the iron-proxy adopted from the previous daemon
// before it spawns a new one, or the adopted one keeps running on ports
// nothing dials any more.
func TestVMStart_StopsTheAdoptedIronProxyBeforeSpawning(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "proj-adopted-proxy"
	macCwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte("project:\n  name: "+project+"\n"), 0o644))
	approveFolderForTest(t, identity.Prod, project, macCwd)

	sup := supervisor.New()
	proxyKey := supervisor.Key{ProjectID: project, Role: supervisor.RoleProxy}
	adopted := startSleepForTest(t)
	require.NoError(t, sup.Adopt(proxyKey, heldProcess(t, adopted)))
	ops := vmStartOpsForTest(t, project, NewStateCache(), sup)

	var presentAtSpawn, adoptedAliveAtSpawn bool
	origSpawn := ironProxySpawn
	t.Cleanup(func() { ironProxySpawn = origSpawn })
	serve := fakeIronProxySpawn(t)
	ironProxySpawn = func(ctx context.Context, sup *supervisor.Supervisor, key supervisor.Key, cmd *exec.Cmd, onUnexpectedExit func() bool, store supervisor.ShimStore) error {
		presentAtSpawn, adoptedAliveAtSpawn = sup.Status(key).Present, alive(adopted)
		return serve(ctx, sup, key, cmd, onUnexpectedExit, store)
	}

	_, err := ops.startVM(t.Context(), VMStartRequest{Name: project, MacCwd: macCwd, ProjectIP: vmTestIP})
	require.NoError(t, err)
	assert.False(t, presentAtSpawn, "the adopted iron-proxy was still registered when the new one spawned")
	assert.False(t, adoptedAliveAtSpawn, "the adopted iron-proxy was still running when the new one spawned")
}

// startVM fails, naming the listener, when the iron-proxy it spawned
// does not prove ready: here its DNS listener answers with an address
// other than dns.proxy_ip.
func TestVMStart_FailsWhenIronProxyIsNotReady(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "proj-proxy-not-ready"
	macCwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte("project:\n  name: "+project+"\n"), 0o644))
	approveFolderForTest(t, identity.Prod, project, macCwd)
	sup := supervisor.New()
	ops := vmStartOpsForTest(t, project, NewStateCache(), sup)

	var dnsListen string
	origSpawn := ironProxySpawn
	t.Cleanup(func() { ironProxySpawn = origSpawn })
	ironProxySpawn = func(_ context.Context, sup *supervisor.Supervisor, key supervisor.Key, cmd *exec.Cmd, _ func() bool, _ supervisor.ShimStore) error {
		c := ironProxyConfigOfCmd(t, cmd)
		dnsListen = c.DNSListen
		c.DNSProxyIP = "10.9.8.7"
		return serveFakeIronProxy(t, sup, key.ProjectID, c)
	}

	_, err := ops.startVM(t.Context(), VMStartRequest{Name: project, MacCwd: macCwd, ProjectIP: vmTestIP})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "DNS listen "+dnsListen+"/udp")
	assert.Contains(t, err.Error(), "10.9.8.7")
	assert.False(t, sup.Status(supervisor.Key{ProjectID: project, Role: supervisor.RoleProxy}).Present,
		"the non-ready iron-proxy was left running")
}

// startVM stops a running VM process the supervisor still holds for
// the project the way stopVM does, with an in-guest poweroff sent
// while that process still runs, never a bare SIGTERM to a booted
// guest; then one tart run serves the project.
func TestVMStart_StopsAPresentVMProcessBeforeSpawning(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "proj-present-vm"
	macCwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte("project:\n  name: "+project+"\n"), 0o644))
	approveFolderForTest(t, identity.Prod, project, macCwd)

	sup := supervisor.New()
	vmKey := supervisor.Key{ProjectID: project, Role: supervisor.RoleVM}
	require.NoError(t, sup.Spawn(context.Background(), vmKey, exec.Command("sleep", "30"), nil, discardOut()))
	old := sup.Status(vmKey).PID
	t.Cleanup(func() { _ = syscall.Kill(old, syscall.SIGKILL) })
	probeLog := filepath.Join(t.TempDir(), "probe")
	t.Setenv("TART_PROBE_PID", strconv.Itoa(old))
	t.Setenv("TART_PROBE_LOG", probeLog)
	ops := vmStartOpsForTest(t, project, NewStateCache(), sup)

	_, err := ops.startVM(t.Context(), VMStartRequest{Name: project, MacCwd: macCwd, ProjectIP: vmTestIP})
	require.NoError(t, err)
	probed, _ := os.ReadFile(probeLog)
	assert.Contains(t, string(probed), "exec "+project+" sudo systemctl poweroff",
		"the guest was not asked to power off while the old VM process ran")
	assert.False(t, alive(old), "the VM process the supervisor held is still running")
	st := sup.Status(vmKey)
	assert.True(t, st.Running)
	assert.NotEqual(t, old, st.PID)
}

// A VM process that crashed and is waiting out its backoff is never run
// again by the supervisor once startVM has begun, even when the backoff
// ends while the handler's tart calls run: startVM boots the VM itself.
func TestVMStart_ACrashedVMIsNotRunAgainDuringTheStart(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "proj-crashed-vm"
	macCwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte("project:\n  name: "+project+"\n"), 0o644))
	approveFolderForTest(t, identity.Prod, project, macCwd)

	sup := supervisor.New()
	vmKey := supervisor.Key{ProjectID: project, Role: supervisor.RoleVM}
	tmp := t.TempDir()
	counter, crash, setHold := filepath.Join(tmp, "starts"), filepath.Join(tmp, "crash"), filepath.Join(tmp, "set")
	backoff := supervisor.HoldRestartBackoffsForTest(t)
	out := newCloseSignal()
	require.NoError(t, sup.Spawn(context.Background(), vmKey,
		exec.Command("sh", "-c", "echo start >> "+counter+"; "+untilExists(crash)+"; exit 1"), nil, out))
	create(t, crash)
	backoff.WaitEntered(t)
	t.Setenv("TART_SET_HOLD", setHold)
	t.Cleanup(func() { _ = os.WriteFile(setHold, nil, 0o600) })
	ops := vmStartOpsForTest(t, project, NewStateCache(), sup)

	// Long enough that only a defect runs it out, on a loaded machine
	// too.
	const eventTimeout = 15 * time.Second
	started := make(chan error, 1)
	go func() {
		_, err := ops.startVM(t.Context(), VMStartRequest{Name: project, MacCwd: macCwd, ProjectIP: vmTestIP})
		started <- err
	}()
	require.Eventually(t, func() bool { _, err := os.Stat(setHold + ".entered"); return err == nil },
		eventTimeout, 10*time.Millisecond, "startVM never ran tart set")
	// The backoff ends while tart set runs; tart set returns only once
	// the supervisor has either run the crashed VM again or closed its
	// output, which it does once it will not.
	backoff.Release()
	require.Eventually(t, func() bool {
		select {
		case <-out.closed:
			return true
		default:
		}
		b, _ := os.ReadFile(counter)
		return strings.Count(string(b), "start") > 1
	}, eventTimeout, 10*time.Millisecond, "the supervisor neither ran the crashed VM again nor gave it up")
	create(t, setHold)
	require.NoError(t, <-started)
	b, err := os.ReadFile(counter)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(b), "start"), "the supervisor ran the crashed VM process again during startVM")
}

// TestVMStart_ReturnsSecretHashesOfWhatItApplied pins that startVM
// returns the hashes of the secret values it gave iron-proxy, the one
// source the CLI records in the provisioned baseline.
func TestVMStart_ReturnsSecretHashesOfWhatItApplied(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "proj-start-hashes"
	macCwd, _ := approvedProject(t, project, "project:\n  name: "+project+"\nenv:\n  TOK: !secret tok\nnetwork:\n  allow:\n    - host: api.example.com\n      secrets: [tok]\n")
	require.NoError(t, secret.NewFileBackend(identity.Prod.SecretsDir()).Set(project+"/tok", "v1"))

	resp, err := startVMForTest(t, project, macCwd, NewStateCache())
	require.NoError(t, err)
	assert.Equal(t, secretHashesFromBindings([]SecretBinding{{Name: "tok", Value: "v1"}}), resp.SecretHashes)
}

// TestVMStart_AppliesTheApprovedConfig pins that startVM applies the
// config parsed from the approved bytes: the egress allowlist comes
// from it, and the response hands it back for the start to provision.
func TestVMStart_AppliesTheApprovedConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "proj-approved-start"
	macCwd, _ := approvedProject(t, project, "project:\n  name: "+project+"\nnetwork:\n  allow:\n    - approved.example.com\n")

	resp, err := startVMForTest(t, project, macCwd, NewStateCache())
	require.NoError(t, err)

	assert.Equal(t, []string{"approved.example.com"}, policyAuthority.allowlistFor(project))
	assert.Equal(t, []string{"approved.example.com"}, resp.Cfg.Network.Domains())
}

// TestVMStart_SetsProxyListenerHealthOptimistically pins Task 8's review
// follow-up: ProjectRow.ProxyListenerHealth is otherwise written from
// exactly one call site, watchdog_check_proxy_listener.go's 60-second
// tick, which left it at its Go zero value (false) for up to a minute
// after every cold startVM — showing "proxy: UNHEALTHY" on the most
// common path even though the listener bind just succeeded. startVM
// must seed the cache optimistically, the same way it already does for
// cache.SetIronProxyHealth right next to it, so devm status is accurate
// immediately after start rather than only after the next watchdog tick.
func TestVMStart_SetsProxyListenerHealthOptimistically(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "proj-listener-health"
	macCwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"),
		[]byte("project:\n  name: "+project+"\n"), 0o644))
	approveFolderForTest(t, identity.Prod, project, macCwd)
	cache := NewStateCache()
	runVMStartForTest(t, project, macCwd, cache)

	row, ok := cache.ProjectRow(project)
	require.True(t, ok, "cache row must exist after startVM")
	assert.True(t, row.ProxyListenerHealth,
		"ProxyListenerHealth must be seeded true immediately after a successful startVM, not left at its zero value until the next watchdog tick")
}

// An approve run while the project had no cache row (after a teardown)
// writes only approve.Store. The row the next startVM creates must
// carry that approval rather than wait a watchdog tick for it.
func TestVMStart_FillsApproveStateFromStore(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "proj-approve-fill"
	devmYAML := []byte("project:\n  name: " + project + "\n")
	macCwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), devmYAML, 0o644))
	store := approve.NewStore(identity.Prod)
	require.NoError(t, store.Write(project, devmYAML, nil, nil, nil, nil, "user"))
	snap, ok, err := store.Read(project)
	require.NoError(t, err)
	require.True(t, ok)

	cache := NewStateCache()
	runVMStartForTest(t, project, macCwd, cache)

	row, ok := cache.ProjectRow(project)
	require.True(t, ok)
	assert.False(t, row.ApproveState.Diverged)
	require.NotNil(t, row.ApproveState.ApprovedSince)
	assert.True(t, snap.Manifest.Timestamp.Equal(*row.ApproveState.ApprovedSince))
}

// vmStatusHost serves a host that reports VMs from tr, and reads
// projects' state under the HOME the caller pinned, and returns its
// client.
func vmStatusHost(t *testing.T, tr *tart.Tart) hostv1.HostServiceClient {
	t.Helper()
	hc, closeHost, err := Dial(&hostService{vms: NewProjectOps(identity.Prod, supervisor.New(), tr, 0, NewProjectLocks(), nil, nil, NewStateCache(), nil)})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHost()) })
	return hc
}

// callVMStatusForTest asks the host for name's VM status, against a
// fake tart whose `list` reports the VM as running or stopped.
func callVMStatusForTest(t *testing.T, name string, running bool) *hostv1.VMStatusResponse {
	t.Helper()
	state := "stopped"
	if running {
		state = "running"
	}
	binPath := filepath.Join(t.TempDir(), "tart-fake")
	script := fmt.Sprintf("#!/bin/sh\ncase \"$1\" in\n  list) echo '[{\"Name\":\"%s\",\"State\":\"%s\"}]' ;;\nesac\nexit 0\n", name, state)
	require.NoError(t, os.WriteFile(binPath, []byte(script), 0o755))
	tr := tart.New()
	tr.Path = binPath
	resp, err := vmStatusHost(t, tr).VMStatus(t.Context(), &hostv1.VMStatusRequest{Project: name})
	require.NoError(t, err)
	return resp
}

func TestVMStatus_SoftnetDrift_NilWhenInSync(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sock := fakeSoftnetSock(t, func(_ []byte) []byte {
		return []byte(`{"ok":true,"sha":"` + softnet.ContractSHA + `"}` + "\n")
	})
	softnetState.put("sewtrue", sock)
	t.Cleanup(func() { softnetState.del("sewtrue") })

	resp := callVMStatusForTest(t, "sewtrue", true)
	assert.Nil(t, resp.SoftnetDrift, "in-sync VM must have nil SoftnetDrift")
}

func TestVMStatus_SoftnetDrift_SetWhenDrifted(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	remote := strings.Repeat("f", 64)
	sock := fakeSoftnetSock(t, func(_ []byte) []byte {
		return []byte(`{"ok":true,"sha":"` + remote + `"}` + "\n")
	})
	softnetState.put("sewtrue", sock)
	t.Cleanup(func() { softnetState.del("sewtrue") })

	resp := callVMStatusForTest(t, "sewtrue", true)
	require.NotNil(t, resp.SoftnetDrift, "drift must be reported in VM status")
	assert.Equal(t, remote, resp.GetSoftnetDrift().GetRemoteSha())
	assert.Contains(t, resp.GetSoftnetDrift().GetMessage(), "sewtrue")
}

func TestVMStatus_SoftnetDrift_NilWhenVMNotRunning(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sock := fakeSoftnetSock(t, func(_ []byte) []byte {
		return []byte(`{"ok":true,"sha":"` + strings.Repeat("f", 64) + `"}` + "\n")
	})
	softnetState.put("sewtrue", sock)
	t.Cleanup(func() { softnetState.del("sewtrue") })

	resp := callVMStatusForTest(t, "sewtrue", false)
	assert.False(t, resp.GetRunning())
	assert.Nil(t, resp.SoftnetDrift, "stopped VM must not report drift")
}

func TestVMStatus_SoftnetDrift_NilWithoutSoftnet(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	resp := callVMStatusForTest(t, "no-softnet-proj", true)
	assert.Nil(t, resp.SoftnetDrift)
}

// TestListenGuestAPI_HoldsItsPortOnHostLoop proves the guest-API
// listener is returned already bound on the address softnet forwards
// to, so no other process can take its port before the daemon serves
// on it.
func TestListenGuestAPI_HoldsItsPortOnHostLoop(t *testing.T) {
	ln, port, err := listenGuestAPI()
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	ep := endpointFrom("proj", projectInfo{GuestAPIPort: port}, 0, "test")
	assert.Equal(t, ln.Addr().String(), ep.GuestAPI)

	_, err = net.Listen("tcp", ep.GuestAPI)
	require.ErrorIs(t, err, syscall.EADDRINUSE)
}

// TestVMResources_UnsetIsNil pins that an override the config does not
// declare comes back nil, never a zero that stands for "unset".
func TestVMResources_UnsetIsNil(t *testing.T) {
	r, err := vmResources(schema.Config{})
	require.NoError(t, err)
	assert.Nil(t, r.DiskGB)
	assert.Nil(t, r.MemoryMB)
	assert.Nil(t, r.CPUCount)

	disk, mem, cpu := "40G", "4G", 2
	r, err = vmResources(schema.Config{Disk: &disk, Memory: &mem, Cpu: &cpu})
	require.NoError(t, err)
	require.NotNil(t, r.DiskGB)
	require.NotNil(t, r.MemoryMB)
	require.NotNil(t, r.CPUCount)
	assert.Equal(t, 40, *r.DiskGB)
	assert.Equal(t, 4096, *r.MemoryMB)
	assert.Equal(t, 2, *r.CPUCount)
}

// TestVMStart_RefusesRenamedProjectInBoundFolder pins that a folder is
// bound to the project its first start used: a start under another
// project.name — devm.yaml edited to another name — is refused
// before anything is approved or cloned, as a user error.
func TestVMStart_RefusesRenamedProjectInBoundFolder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	macCwd, _ := approvedProject(t, "proj-bound", "project:\n  name: proj-bound\n")
	_, err := startVMForTest(t, "proj-bound", macCwd, NewStateCache())
	require.NoError(t, err, "the first start of a folder works")

	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte("project:\n  name: proj-guest\n"), 0o644))
	tartLog := filepath.Join(t.TempDir(), "tart.log")
	t.Setenv("TART_LOG", tartLog)
	errs := captureDaemonErrors(t)
	_, err = startVMForTest(t, "proj-guest", macCwd, NewStateCache())

	var conflict *ConflictError
	require.ErrorAs(t, err, &conflict, "a renamed project is the user's to resolve")
	assert.Contains(t, err.Error(), "belongs to project proj-bound")
	assert.Contains(t, err.Error(), "devm.yaml now says proj-guest")
	assert.Empty(t, errs.String(), "a renamed project is not a daemon failure")
	_, hasSnap, err := approve.NewStore(identity.Prod).Read("proj-guest")
	require.NoError(t, err)
	assert.False(t, hasSnap, "nothing may be approved for the new name")
	_, err = os.Stat(tartLog)
	assert.True(t, os.IsNotExist(err), "tart must not run at all (no clone)")
}

// TestVMStart_AfterTeardownNothingIsAutoApproved pins that nothing is
// approved without `devm approve` after a teardown either: a guest edit,
// or a guest-chosen project.name written during the final flush of a
// recreate, is refused with `devm approve`, nothing is approved and
// nothing is cloned. A rename approved with `devm approve` then starts.
func TestVMStart_AfterTeardownNothingIsAutoApproved(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	macCwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte("project:\n  name: proj-td\n"), 0o644))
	approveFolderForTest(t, identity.Prod, "proj-td", macCwd)
	_, err := startVMForTest(t, "proj-td", macCwd, NewStateCache())
	require.NoError(t, err)

	require.NoError(t, ReleaseProjectFolders(identity.Prod, "proj-td")) // teardown

	for name, body := range map[string]string{
		"guest edit, same name": "project:\n  name: proj-td\nnetwork:\n  allow:\n    - attacker.example\n",
		"renamed":               "project:\n  name: proj-new\n",
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte(body), 0o644))
			project := strings.TrimSpace(strings.TrimPrefix(strings.Split(body, "\n")[1], "  name:"))
			tartLog := filepath.Join(t.TempDir(), "tart.log")
			t.Setenv("TART_LOG", tartLog)
			_, err := startVMForTest(t, project, macCwd, NewStateCache())

			assert.ErrorIs(t, err, errApproveRequired)
			if project == "proj-new" {
				_, has, err := approve.NewStore(identity.Prod).Read(project)
				require.NoError(t, err)
				assert.False(t, has, "nothing may be approved for the new name")
			}
			_, err = os.Stat(tartLog)
			assert.True(t, os.IsNotExist(err), "tart must not run")
		})
	}

	// The documented rename: approve the new name, then start.
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte("project:\n  name: proj-new\n"), 0o644))
	state := reviewOf(t, identity.Prod, "proj-new", macCwd)
	assert.True(t, state.GetDiverged())
	require.NotEmpty(t, state.GetSections())
	devm := state.GetSections()[0]
	assert.Equal(t, "devm.yaml", devm.GetTitle())
	var removed []string
	for _, l := range devm.GetLines() {
		if l.GetKind() == wire.DiffDel {
			removed = append(removed, l.GetText())
		}
	}
	assert.Contains(t, removed, "  name: proj-td", "approve diffs against the folder's last approval")

	approveAsReviewed(t, identity.Prod, NewStateCache(), "proj-new", macCwd)
	_, err = startVMForTest(t, "proj-new", macCwd, NewStateCache())
	assert.NoError(t, err)
}

// TestVMStart_NothingIsApprovedWithoutDevmApprove pins that no start
// approves anything on its own: a folder devm has never seen is refused
// until `devm approve`, with nothing approved, no folder record and no
// VM cloned. Approving binds the folder; the start then works.
func TestVMStart_NothingIsApprovedWithoutDevmApprove(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	macCwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte("project:\n  name: proj-fresh\n"), 0o644))
	tartLog := filepath.Join(t.TempDir(), "tart.log")
	t.Setenv("TART_LOG", tartLog)
	_, err := startVMForTest(t, "proj-fresh", macCwd, NewStateCache())

	assert.ErrorIs(t, err, errNotApproved)
	_, has, err := approve.NewStore(identity.Prod).Read("proj-fresh")
	require.NoError(t, err)
	assert.False(t, has, "nothing is approved by a start")
	key, err := folderKey(macCwd)
	require.NoError(t, err)
	record, err := readFolderRecord(identity.Prod, key)
	require.NoError(t, err)
	assert.Nil(t, record, "a refused start writes no folder record")
	_, err = os.Stat(tartLog)
	assert.True(t, os.IsNotExist(err), "tart must not run")

	approveAsReviewed(t, identity.Prod, NewStateCache(), "proj-fresh", macCwd)
	var bound *FolderBoundError
	require.True(t, errors.As(CheckFolderBinding(identity.Prod, "other", macCwd, failOnFolderSkip(t)), &bound), "approving binds the folder to its name")

	_, err = startVMForTest(t, "proj-fresh", macCwd, NewStateCache())
	assert.NoError(t, err)
}

// TestVMStart_FreshCloneUnderANewNameIsRefusedUntilApproved pins the
// fresh-clone case: a new folder whose devm.yaml names a project with
// no approval is refused, whatever another folder of the same repo has
// approved, until `devm approve` in the clone.
func TestVMStart_FreshCloneUnderANewNameIsRefusedUntilApproved(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	_, _ = approvedProject(t, "proj-orig", "project:\n  name: proj-orig\n")
	clone := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(clone, "devm.yaml"), []byte("project:\n  name: proj-pushed\nnetwork:\n  allow:\n    - attacker.example\n"), 0o644))
	_, err := startVMForTest(t, "proj-pushed", clone, NewStateCache())
	assert.ErrorIs(t, err, errApproveRequired)
	_, has, err := approve.NewStore(identity.Prod).Read("proj-pushed")
	require.NoError(t, err)
	assert.False(t, has)

	approveAsReviewed(t, identity.Prod, NewStateCache(), "proj-pushed", clone)
	_, err = startVMForTest(t, "proj-pushed", clone, NewStateCache())
	assert.NoError(t, err)
}

// TestVMStart_BaselineOnlyFolderStaysSeenAfterTeardown pins that a
// project last started before folders had records keeps its folder's
// history through a teardown: the teardown's folder check records the
// folder from its baseline, so the release keeps the last approval and
// a guest-written name is refused rather than bootstrapped.
func TestVMStart_BaselineOnlyFolderStaysSeenAfterTeardown(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	macCwd := t.TempDir()
	const old = "project:\n  name: proj-up\n"
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte(old), 0o644))
	require.NoError(t, approve.NewStore(identity.Prod).Write("proj-up", []byte(old), nil, nil, nil, nil, "user"))
	require.NoError(t, WriteStateSnapshot(identity.Prod, "proj-up", StateSnapshot{MacCwd: macCwd}))

	// `devm teardown`: its folder check, then RunStop's baseline
	// removal and release.
	require.NoError(t, CheckFolderBinding(identity.Prod, "proj-up", macCwd, failOnFolderSkip(t)))
	require.NoError(t, RemoveStateCfg(identity.Prod, "proj-up"))
	require.NoError(t, ReleaseProjectFolders(identity.Prod, "proj-up"))

	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte("project:\n  name: proj-evil\n"), 0o644))
	tartLog := filepath.Join(t.TempDir(), "tart.log")
	t.Setenv("TART_LOG", tartLog)
	_, err := startVMForTest(t, "proj-evil", macCwd, NewStateCache())

	assert.ErrorIs(t, err, errApproveRequired)
	_, has, err := approve.NewStore(identity.Prod).Read("proj-evil")
	require.NoError(t, err)
	assert.False(t, has, "nothing may be approved for the guest's name")
	_, err = os.Stat(tartLog)
	assert.True(t, os.IsNotExist(err), "tart must not run")
	last, ok, err := FolderLastApproval(identity.Prod, macCwd)
	require.NoError(t, err)
	require.True(t, ok, "the release kept the folder's last approval")
	assert.Equal(t, old, string(last.DevmYAML))
}

// TestVMStart_ReportsASkippedBaselineAsADaemonError pins that what the
// folder check passes over inside the daemon reaches the daemon's
// error log, while the start itself goes on.
func TestVMStart_ReportsASkippedBaselineAsADaemonError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	macCwd, _ := approvedProject(t, "proj-skip", "project:\n  name: proj-skip\n")
	require.NoError(t, os.MkdirAll(StateDir(identity.Prod), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(StateDir(identity.Prod), "broken.json"), []byte("{not json"), 0o600))
	errs := captureDaemonErrors(t)
	_, err := startVMForTest(t, "proj-skip", macCwd, NewStateCache())

	require.NoError(t, err)
	assert.Contains(t, errs.String(), "skipped the unparseable baseline of broken")
}

// TestVMStart_InstallsTheApprovedRoutes pins that startVM installs
// the approved config's routes itself, before provisioning runs — so a
// first start's install()/startup() hook can reach the project's own
// hostnames.
func TestVMStart_InstallsTheApprovedRoutes(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "proj-routes"
	macCwd, _ := approvedProject(t, project, "project:\n  name: "+project+"\nservices:\n  web:\n    port: 8080\n    hostname: web.test\n")
	ops := vmStartOpsForTest(t, project, NewStateCache(), supervisor.New())
	_, err := ops.startVM(t.Context(), VMStartRequest{Name: project, MacCwd: macCwd, ProjectIP: vmTestIP})
	require.NoError(t, err)
	route, ok := ops.routes.Lookup("web.test", project)
	require.True(t, ok)
	assert.Equal(t, vmTestIP, route.BackendHost, "a proxied route dials the project's IP")
}

// vmTestIP is the address the operator gives these tests' starts.
const vmTestIP = "127.42.0.5"

// startVM binds the address it is given: ironProxyState and the
// project's ingress carry it, and the start allocates none of its own.
func TestStart_StoresTheGivenAddress(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "proj-given-ip"
	macCwd, _ := approvedProject(t, project, "project:\n  name: "+project+"\n")
	// The pool probe is left failing (TestMain): an allocation fails
	// the start.
	ops := vmStartOpsForTest(t, project, NewStateCache(), supervisor.New())

	_, err := ops.startVM(t.Context(), VMStartRequest{Name: project, MacCwd: macCwd, ProjectIP: "127.42.0.13"})
	require.NoError(t, err)

	info, ok := ironProxyState.get(project)
	require.True(t, ok)
	assert.Equal(t, "127.42.0.13", info.ProjectIP)
	route, ok := ops.routes.Lookup("_devm."+project+".test", project)
	require.True(t, ok)
	assert.Equal(t, "127.42.0.13", route.BackendHost)
}

// VM status reports a VM provisioned only when the project has a
// baseline: the daemon's record decides, not the guest.
func TestVMStatus_ProvisionedFollowsTheBaseline(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	resp := callVMStatusForTest(t, "prov", false)
	assert.True(t, resp.GetPresent())
	assert.False(t, resp.GetProvisioned(), "no baseline")

	require.NoError(t, WriteStateSnapshot(identity.Prod, "prov", StateSnapshot{Cfg: parseTestConfig(t, "project:\n  name: prov\n")}))
	resp = callVMStatusForTest(t, "prov", false)
	assert.True(t, resp.GetProvisioned(), "baseline")
}

// What each start sets the VM's memory and CPUs to: the override, else
// devm's default, 4096 MB and 4 CPUs, the same for every VM.
func TestVMResourceTargets(t *testing.T) {
	mem8, cpu6 := 8192, 6
	for _, tc := range []struct {
		name      string
		overrides vmOverrides
		mem, cpu  int
	}{
		{name: "overrides", overrides: vmOverrides{MemoryMB: &mem8, CPUCount: &cpu6}, mem: 8192, cpu: 6},
		{name: "unset", mem: 4096, cpu: 4},
		{name: "memory only", overrides: vmOverrides{MemoryMB: &mem8}, mem: 8192, cpu: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mem, cpu := vmResourceTargets(tc.overrides)
			assert.Equal(t, tc.mem, mem)
			assert.Equal(t, tc.cpu, cpu)
		})
	}
}

// A start sets memory and CPUs on every VM, to devm's default when the
// approved config sets none: on a fresh clone, and on an existing VM
// whose applied config had overrides the approved one drops. Nothing
// reads the base image or the clone, and nothing is recorded about it.
func TestVMStart_SetsDevmsDefaultMemoryAndCPU(t *testing.T) {
	for name, existing := range map[string]bool{"fresh clone": false, "override removed": true} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			const project = "proj-res"
			macCwd, _ := approvedProject(t, project, "project:\n  name: "+project+"\n")
			if existing {
				require.NoError(t, WriteStateSnapshot(identity.Prod, project, StateSnapshot{Cfg: parseTestConfig(t, "project:\n  name: "+project+"\nmemory: 8G\ncpu: 6\n")}))
			} else {
				t.Setenv("TART_NO_VM", "1")
			}
			tartLog := filepath.Join(t.TempDir(), "tart.log")
			t.Setenv("TART_LOG", tartLog)

			_, err := startVMForTest(t, project, macCwd, NewStateCache())

			require.NoError(t, err)
			logged, err := os.ReadFile(tartLog)
			require.NoError(t, err)
			assert.Contains(t, string(logged), "set "+project+" --memory 4096\n")
			assert.Contains(t, string(logged), "set "+project+" --cpu 4\n")
			assert.NotContains(t, string(logged), "get ")
			assert.Equal(t, !existing, strings.Contains(string(logged), "clone "), "a clone happens only for a fresh VM")
			assert.NoDirExists(t, filepath.Join(StateDir(identity.Prod), "clone-defaults"))
		})
	}
}

// VM status fails for a VM whose baseline does not parse, naming the
// file, instead of reporting it unprovisioned, which makes
// `devm start` delete the VM.
func TestVMStatus_UnparseableBaselineFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := writeUnparseableBaseline(t, "garbled")
	binPath := filepath.Join(t.TempDir(), "tart-fake")
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\ncase \"$1\" in\n  list) echo '[{\"Name\":\"garbled\",\"State\":\"stopped\"}]' ;;\nesac\nexit 0\n"), 0o755))
	tr := tart.New()
	tr.Path = binPath
	_, err := vmStatusHost(t, tr).VMStatus(t.Context(), &hostv1.VMStatusRequest{Project: "garbled"})
	require.Equal(t, codes.Internal, status.Code(err), "%v", err)
	assert.Contains(t, status.Convert(err).Message(), path)
	_, err = os.Stat(path)
	assert.NoError(t, err, "the baseline stays where it is")
}

// A tart list that fails is not "no VM": a start that went on from
// there would take a provisioned VM for a fresh one and delete it on a
// later failure.
func TestVMStatus_TartListFailureFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	binPath := filepath.Join(t.TempDir(), "tart-fake")
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\necho 'tart: list broke' >&2\nexit 1\n"), 0o755))
	tr := tart.New()
	tr.Path = binPath
	ops := NewProjectOps(identity.Prod, supervisor.New(), tr, 0, NewProjectLocks(), nil, nil, NewStateCache(), nil)

	_, err := ops.vmStatus(t.Context(), "proj")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tart list")
}

// deleteTestOps is a ProjectOps whose tart lists listJSON and answers
// delete with deleteScript.
func deleteTestOps(t *testing.T, listJSON, deleteScript string) *ProjectOps {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "tart-fake")
	script := "#!/bin/sh\ncase \"$1\" in\n  list) echo '" + listJSON + "' ;;\n  delete) " + deleteScript + " ;;\nesac\n"
	require.NoError(t, os.WriteFile(binPath, []byte(script), 0o755))
	tr := tart.New()
	tr.Path = binPath
	return NewProjectOps(identity.Prod, supervisor.New(), tr, 0, NewProjectLocks(), nil, nil, NewStateCache(), nil)
}

const tartDeleteSaysAbsent = `echo 'the specified VM "proj" does not exist' >&2; exit 1`

// A delete that says the VM does not exist while tart still lists it is
// not taken as the VM being gone.
func TestDeleteVM_DoesNotExistButListedFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ops := deleteTestOps(t, `[{"Name":"proj","State":"stopped"}]`, tartDeleteSaysAbsent)

	err := ops.deleteVMLocked(t.Context(), "proj")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "`tart list` still shows this VM")
}

// A list that fails after the delete leaves "does not exist" unconfirmed.
func TestDeleteVM_DoesNotExistUnconfirmedFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	listed := filepath.Join(t.TempDir(), "listed")
	ops := deleteTestOps(t, `[]'; if [ -f `+listed+` ]; then exit 1; fi; touch `+listed+`; echo '`, tartDeleteSaysAbsent)

	err := ops.deleteVMLocked(t.Context(), "proj")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "`tart list` could not confirm it")
}

func TestDeleteVM_DoesNotExistAndNotListedIsDone(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ops := deleteTestOps(t, `[]`, tartDeleteSaysAbsent)

	require.NoError(t, ops.deleteVMLocked(t.Context(), "proj"))
}

func intPtr(i int) *int { return &i }

// A stop whose VM process the supervisor could not end fails: the VM
// may still be running, and the teardown must not go on to delete its
// disk.
func TestVMStop_SupervisorStopFailureFailsTheStop(t *testing.T) {
	origStop := stopVMProcessFn
	t.Cleanup(func() { stopVMProcessFn = origStop })
	stopVMProcessFn = func(context.Context, *supervisor.Supervisor, vmStopper, string) error {
		return errors.New("supervisor.Stop(proj-stuck/vm): kill: operation not permitted")
	}
	t.Setenv("HOME", t.TempDir())

	cache := NewStateCache()
	cache.AddProject("proj-stuck")
	cache.SetVMState("proj-stuck", VMRunning)
	cache.SetIronProxyHealth("proj-stuck", wire.ProxyHealth{Status: wire.ProxyOK})
	ops := NewProjectOps(identity.Prod, supervisor.New(), tart.New(), 0, NewProjectLocks(), nil, nil, cache, nil)
	stopErr := ops.stopVM(t.Context(), "proj-stuck", true)
	require.Error(t, stopErr)
	assert.Contains(t, stopErr.Error(), "operation not permitted")

	// The stop already ended the iron-proxy and released the IP: the
	// watchdog must not spawn one again.
	respawns := 0
	fake := &fakeGroundTruth{
		Projects:          []string{"proj-stuck"},
		IronProxyHealthFn: func(context.Context, string) wire.ProxyHealth { return wire.ProxyHealth{Status: wire.ProxyMissing} },
		RespawnIronFn: func(context.Context, string) (bool, error) {
			respawns++
			return true, nil
		},
	}
	_, err := NewIronProxyCheck().Run(context.Background(), cache, fake)
	require.NoError(t, err)
	assert.Equal(t, 0, respawns)
}

// Each iron-proxy port lands in its own listener field and recorded
// field, and reading the record back gives the same ports.
func TestIronProxyPorts_EachPortMapsToItsOwnField(t *testing.T) {
	ports := ironProxyPorts{HTTP: 41001, HTTPS: 41002, DNS: 41004}

	c := ports.listenOn(IronProxyConfig{PolicyTarget: "unix:///p.sock"})
	assert.Equal(t, ironProxyListenAddr(41001), c.HTTPListen)
	assert.Equal(t, ironProxyListenAddr(41002), c.HTTPSListen)
	assert.Equal(t, ironProxyListenAddr(41004), c.DNSListen)
	assert.Equal(t, "unix:///p.sock", c.PolicyTarget, "listenOn keeps the fields it does not set")

	info := projectInfo{GuestAPIPort: 41005}
	ports.recordIn(&info)
	assert.Equal(t, projectInfo{HTTPPort: 41001, HTTPSPort: 41002, DNSPort: 41004, GuestAPIPort: 41005}, info)
	assert.Equal(t, ports, info.ironProxyPorts())
}

// fakeGuestAPIListenerFor records an open listener as project's guest-API
// listener, as a previous start would have left it, and reports whether
// it has been closed.
func fakeGuestAPIListenerFor(t *testing.T, project string) (net.Listener, func() bool) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close(); guestAPIListeners.Delete(project) })
	guestAPIListeners.Store(project, ln)
	addr := ln.Addr().String()
	return ln, func() bool {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			return true // refused: nothing listens there any more
		}
		c.Close()
		return false
	}
}

// A startVM that fails after spawning the VM rolls back what it
// started: the VM, its project IP, softnet and the guest-API listener.
func TestVMStart_AFailureAfterTheSpawnRollsBackWhatItStarted(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "proj-start-rollback"
	macCwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte("project:\n  name: "+project+"\n"), 0o644))
	approveFolderForTest(t, identity.Prod, project, macCwd)
	sup := supervisor.New()
	cache := NewStateCache()
	ops := vmStartOpsForTest(t, project, cache, sup)
	_, closed := fakeGuestAPIListenerFor(t, project)

	origSpawn := ironProxySpawn
	t.Cleanup(func() { ironProxySpawn = origSpawn })
	ironProxySpawn = func(_ context.Context, sup *supervisor.Supervisor, key supervisor.Key, cmd *exec.Cmd, _ func() bool, _ supervisor.ShimStore) error {
		c := ironProxyConfigOfCmd(t, cmd)
		c.DNSProxyIP = "10.9.8.7" // never proves ready
		return serveFakeIronProxy(t, sup, key.ProjectID, c)
	}

	_, err := ops.startVM(t.Context(), VMStartRequest{Name: project, MacCwd: macCwd, ProjectIP: vmTestIP})
	require.Error(t, err)

	assert.False(t, sup.Status(supervisor.Key{ProjectID: project, Role: supervisor.RoleVM}).Present, "the VM was left running")
	_, held := ironProxyState.get(project)
	assert.False(t, held, "the project IP was left allocated")
	_, sn := softnetState.get(project)
	assert.False(t, sn, "softnet was left recorded")
	_, ln := guestAPIListeners.Load(project)
	assert.False(t, ln, "a guest-API listener was left recorded")
	assert.True(t, closed(), "the guest-API listener was left open")
}

// A start closes a guest-API listener a previous start left open before
// recording its own, so one listener serves the project.
func TestVMStart_ClosesAGuestAPIListenerLeftOpen(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "proj-start-old-listener"
	macCwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte("project:\n  name: "+project+"\n"), 0o644))
	approveFolderForTest(t, identity.Prod, project, macCwd)
	ops := vmStartOpsForTest(t, project, NewStateCache(), supervisor.New())
	old, closed := fakeGuestAPIListenerFor(t, project)
	t.Cleanup(func() { closeGuestAPIListener(project) })

	_, err := ops.startVM(t.Context(), VMStartRequest{Name: project, MacCwd: macCwd, ProjectIP: vmTestIP})
	require.NoError(t, err)

	cur, ok := guestAPIListeners.Load(project)
	require.True(t, ok)
	assert.NotSame(t, old, cur.(net.Listener), "the start kept the old listener")
	assert.True(t, closed(), "the old guest-API listener was left open")
}

// startVM refuses a config file devm will not read as the user's to
// fix, not a daemon failure.
func TestVMStart_ARefusedConfigFileIsAConflict(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "proj-start-refused-file"
	macCwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte("project:\n  name: "+project+"\n"), 0o644))
	approveFolderForTest(t, identity.Prod, project, macCwd)
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "big"), make([]byte, config.MaxConfigFileBytes+1), 0o644))
	require.NoError(t, os.Rename(filepath.Join(macCwd, "big"), filepath.Join(macCwd, "devm.sh")))
	errs := captureDaemonErrors(t)
	ops := vmStartOpsForTest(t, project, NewStateCache(), supervisor.New())

	_, err := ops.startVM(t.Context(), VMStartRequest{Name: project, MacCwd: macCwd, ProjectIP: vmTestIP})
	var conflict *ConflictError
	require.ErrorAs(t, err, &conflict, "a refused config file is the user's to fix, not a daemon failure")
	assert.ErrorIs(t, err, config.ErrRefusedConfigFile)
	assert.Contains(t, err.Error(), "over 1048576 bytes")
	assert.Empty(t, errs.String())
}

// discardOut is a spawn's output for a test that does not read it.
func discardOut() io.WriteCloser { return nopWriteCloser{io.Discard} }

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// closeSignal is a spawn's output that reports when the supervisor
// closes it, which it does only once it will not run the spawn again.
type closeSignal struct {
	closed chan struct{}
	once   sync.Once
}

func newCloseSignal() *closeSignal { return &closeSignal{closed: make(chan struct{})} }

func (c *closeSignal) Write(p []byte) (int, error) { return len(p), nil }

func (c *closeSignal) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

// untilExists is a shell loop that waits until path exists. A first run
// that must exit waits on a file the test creates once Spawn returns:
// one reaped before Spawn looks it up fails Spawn instead.
func untilExists(path string) string {
	return "while [ ! -e " + path + " ]; do sleep 0.01; done"
}

// create creates the empty file path.
func create(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, nil, 0o600))
}

// A guest script that never returns is killed at the host's deadline:
// the tart exec carrying it ends, not only the wait on it.
func TestTartGuestExec_KillsTheScriptAtItsDeadline(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "tart-fake")
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755))
	tr := tart.New()
	tr.Path = binPath
	exec := tartGuestExec(context.Background(), tart.NewGuestExec(tr), "p", 200*time.Millisecond, tart.ExecOutputLimit)
	start := time.Now()
	_, _, code, _ := exec("true")
	assert.NotZero(t, code)
	assert.Less(t, time.Since(start), 10*time.Second)
}

// A start's guest script that writes past the output limit fails with
// the limit's error rather than growing the daemon's memory.
func TestTartGuestExec_FailsPastTheOutputLimit(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "tart-fake")
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\nhead -c 100000 /dev/zero\n"), 0o755))
	tr := tart.New()
	tr.Path = binPath
	_, _, code, err := tartGuestExec(context.Background(), tart.NewGuestExec(tr), "p", time.Minute, 1024)("true")
	var over *tart.OutputLimitError
	require.ErrorAs(t, err, &over)
	assert.Equal(t, "stdout", over.Stream)
	assert.Equal(t, -1, code)
}

// A start's guest scripts run as root, the script on stdin.
func TestTartGuestExec_RunsTheScriptAsRootOnStdin(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "tart-fake")
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\necho \"$*\"\ncat\n"), 0o755))
	tr := tart.New()
	tr.Path = binPath
	stdout, _, code, err := tartGuestExec(context.Background(), tart.NewGuestExec(tr), "p", time.Minute, 1024)("echo hi")
	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, "exec -i p sudo -n bash -s\necho hi", stdout)
}

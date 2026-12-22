package host

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/identity"
	transformv1 "github.com/mdubb86/devm/internal/ironproxy/transformv1"
	"github.com/mdubb86/devm/internal/procid"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/supervisor"
)

func TestParseIronProxyProjectID(t *testing.T) {
	cases := []struct {
		name          string
		command       string
		wantProjectID string
		wantOK        bool
	}{
		{
			name:          "canonical path with space in Application Support",
			command:       "/Users/michael/workspace/devm/bin/iron-proxy -config /Users/michael/Library/Application Support/devm/iron-proxy/myproj.yaml",
			wantProjectID: "myproj",
			wantOK:        true,
		},
		{
			name:          "project id with hyphens and dots",
			command:       "/opt/iron-proxy -config /tmp/iron-proxy/foo-bar.baz.yaml",
			wantProjectID: "foo-bar.baz",
			wantOK:        true,
		},
		{
			name:    "no /iron-proxy/ in argv",
			command: "/bin/sh -c true",
			wantOK:  false,
		},
		{
			name:    "no .yaml suffix",
			command: "/bin/iron-proxy -config /tmp/iron-proxy/myproj.json",
			wantOK:  false,
		},
		{
			name:    "empty project id",
			command: "/bin/iron-proxy -config /tmp/iron-proxy/.yaml",
			wantOK:  false,
		},
		{
			name:    "binary path component only (no -config arg)",
			command: "/path/iron-proxy --version",
			wantOK:  false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			projectID, ok := parseIronProxyProjectID(tc.command)
			assert.Equal(t, tc.wantOK, ok)
			if tc.wantOK {
				assert.Equal(t, tc.wantProjectID, projectID)
			}
		})
	}
}

// ironProxyTestBinary has a space in it, as the real one under
// ~/Library/Application Support does.
const ironProxyTestBinary = "/Users/michael/Library/Application Support/devm/bin/iron-proxy"

func TestParseIronProxyProcesses(t *testing.T) {
	binary := ironProxyTestBinary
	psOutput := `  100    01:02 /usr/sbin/syslogd
  200 01-02:03:04 ` + binary + ` -config /Users/michael/Library/Application Support/devm/iron-proxy/projA.yaml
  300    00:07 ` + binary + ` -config /Users/michael/Library/Application Support/devm/iron-proxy/projB.yaml
  400    00:07 /opt/homebrew/bin/iron-proxy -config /tmp/iron-proxy/strangerprojC.yaml
  450    00:07 /usr/bin/grep ` + binary + ` -config /tmp/iron-proxy/projD.yaml
notanint 00:07 /usr/sbin/notanint
  600 notatime /usr/sbin/notatime
`
	got, bad := parseIronProxyProcesses(psOutput, binary)
	require.Empty(t, bad)
	byID := map[string]listedIronProxy{}
	for _, p := range got {
		byID[p.ProjectID] = p
	}

	assert.Equal(t, 200, byID["projA"].PID)
	assert.Equal(t, 26*time.Hour+3*time.Minute+4*time.Second, byID["projA"].Elapsed)
	assert.Equal(t, 300, byID["projB"].PID)
	assert.Equal(t, 7*time.Second, byID["projB"].Elapsed)
	assert.NotContains(t, byID, "strangerprojC", "wrong binary path must not be adopted")
	assert.NotContains(t, byID, "projD", "a process that only names the binary in its arguments must not be adopted")
	assert.Len(t, got, 2)
}

// A line running devm's iron-proxy that cannot be adopted is reported,
// naming the line, and never stops the lines around it from being
// adopted: skipping it silently would leave that iron-proxy running
// untracked, and failing the whole pass would leave all of them so.
func TestParseIronProxyProcesses_ALineThatCannotBeAdoptedIsReported(t *testing.T) {
	binary := ironProxyTestBinary
	for name, line := range map[string]string{
		"pid":        "notanint 00:07 " + binary + " -config /tmp/iron-proxy/bad.yaml",
		"etime":      "  600 notatime " + binary + " -config /tmp/iron-proxy/badtime.yaml",
		"no etime":   "  600 " + binary + " -config /tmp/iron-proxy/noetime.yaml",
		"project id": "  600    00:07 " + binary + " --help",
		"long line":  "  600 notatime " + binary + " -config /tmp/iron-proxy/" + strings.Repeat("x", 70*1024) + ".yaml",
	} {
		t.Run(name, func(t *testing.T) {
			good := func(pid int, id string) string {
				return fmt.Sprintf("  %d    00:07 %s -config /tmp/iron-proxy/%s.yaml\n", pid, binary, id)
			}
			got, bad := parseIronProxyProcesses(good(200, "projA")+line+"\n"+good(300, "projB"), binary)
			require.Len(t, bad, 1)
			assert.Contains(t, bad[0].Error(), strings.TrimSpace(line))
			require.Len(t, got, 2)
			assert.Equal(t, "projA", got[0].ProjectID)
			assert.Equal(t, "projB", got[1].ProjectID)
		})
	}
}

// Discovery logs each line it cannot adopt as an error and returns the
// rest.
func TestAdoptableIronProxies_LogsEachLineItCannotAdopt(t *testing.T) {
	errs := captureDaemonErrors(t)
	binary := ironProxyTestBinary
	got := adoptableIronProxies(context.Background(), "  200    00:07 "+binary+" -config /tmp/iron-proxy/projA.yaml\n"+
		"  300 notatime "+binary+" -config /tmp/iron-proxy/projB.yaml\n"+
		"  400    00:07 "+binary+" --help\n", binary)
	require.Len(t, got, 1)
	assert.Equal(t, "projA", got[0].ProjectID)
	logged := errs.String()
	assert.Contains(t, logged, "300 notatime")
	assert.Contains(t, logged, "400    00:07")
}

func TestParseIronProxyProcesses_EmptyInput(t *testing.T) {
	got, bad := parseIronProxyProcesses("", "/anywhere/iron-proxy")
	assert.Empty(t, bad)
	assert.Empty(t, got)
}

func TestLoadIronProxyInfoFromConfig(t *testing.T) {
	// Round-trip: write an IronProxyConfig via YAML(), then read it back
	// via loadIronProxyInfoFromConfig. Pins that the reader stays
	// in sync with the writer — if either shifts, rehydration silently
	// starts returning zero values and the daemon rebuilds the softnet
	// enforced-policy endpoint with the wrong ports after a restart.
	cfg := IronProxyConfig{
		HTTPListen:   "192.168.64.1:59481",
		HTTPSListen:  "192.168.64.1:59482",
		DNSListen:    "192.168.64.1:59483",
		DNSProxyIP:   "192.0.2.1",
		CACertPath:   "/tmp/ca.crt",
		CAKeyPath:    "/tmp/ca.key",
		PolicyTarget: "unix:///tmp/p.sock",
	}
	blob, err := cfg.YAML()
	require.NoError(t, err)

	dir := t.TempDir()
	path := filepath.Join(dir, "proj.yaml")
	require.NoError(t, os.WriteFile(path, blob, 0600))

	info, err := loadIronProxyInfoFromConfig(path)
	require.NoError(t, err)
	assert.Equal(t, projectInfo{
		PolicySocket: "/tmp/p.sock",
		HTTPPort:     59481,
		HTTPSPort:    59482,
		DNSPort:      59483,
	}, info)
}

// Keys the loader does not read are ignored, so a config written by
// another devm build still loads.
func TestLoadIronProxyInfoFromConfig_IgnoresKeysItDoesNotRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proj.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`dns:
  listen: 127.0.0.1:59483
proxy:
  http_listen: 127.0.0.1:59481
  https_listen: 127.0.0.1:59482
  tunnel_listen: 127.0.0.1:59484
transforms:
  - name: grpc
    config:
      target: unix:///tmp/p.sock
`), 0o600))

	info, err := loadIronProxyInfoFromConfig(path)
	require.NoError(t, err)
	assert.Equal(t, projectInfo{
		PolicySocket: "/tmp/p.sock",
		HTTPPort:     59481,
		HTTPSPort:    59482,
		DNSPort:      59483,
	}, info)
}

func TestLoadIronProxyInfoFromConfig_MissingFile(t *testing.T) {
	_, err := loadIronProxyInfoFromConfig("/nonexistent/nowhere.yaml")
	assert.Error(t, err)
}

// TestRecoverProjectState_RecomputesRoutesFromAppliedConfig covers the
// daemon-restart adoption path (AdoptIronProxies calls this per
// recovered project): the project's routes are recomputed from the
// applied config in its state snapshot, with a proxied route dialing the
// restored project IP.
func TestRecoverProjectState_RecomputesRoutesFromAppliedConfig(t *testing.T) {
	const projectID = "p"
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		policyAuthority.PurgeProject(projectID)
	})

	require.NoError(t, WriteStateSnapshot(identity.E2E, projectID, StateSnapshot{
		Cfg: schema.Config{
			Project: schema.Project{Name: projectID},
			Services: schema.OrderedMapOf(map[string]schema.Service{
				"web": {Port: 3000, Hostname: "web.p.e2e.test"},
			}),
		},
	}))

	routes := route.New(identity.E2E.TLD)
	recoverProjectState(t.Context(), identity.E2E, routes, projectID, strPtr("127.42.0.7"))

	user := projectUserRoutes(routes, projectID, identity.E2E.TLD)
	require.Len(t, user, 1, "exactly the applied config's one route")
	assert.Equal(t, "web.p.e2e.test", user[0].Hostname)
	assert.Equal(t, "127.42.0.7", user[0].BackendHost)
	assert.Equal(t, 3000, user[0].BackendPort)
}

// TestRecoverProjectState_DirectServiceKeepsNoBackendHost pins that a
// direct service's recovered route is DNS-only: no backend to dial.
func TestRecoverProjectState_DirectServiceKeepsNoBackendHost(t *testing.T) {
	const projectID = "p-direct"
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		policyAuthority.PurgeProject(projectID)
	})

	require.NoError(t, WriteStateSnapshot(identity.E2E, projectID, StateSnapshot{
		Cfg: schema.Config{
			Project: schema.Project{Name: projectID},
			Services: schema.OrderedMapOf(map[string]schema.Service{
				"db": {Port: 5432, Hostname: "db.p-direct.e2e.test", Direct: true},
			}),
		},
	}))

	routes := route.New(identity.E2E.TLD)
	recoverProjectState(t.Context(), identity.E2E, routes, projectID, strPtr("127.42.0.8"))

	rt, ok := findRoute(routes, "db.p-direct.e2e.test")
	require.True(t, ok)
	assert.True(t, rt.Direct)
	assert.Equal(t, "", rt.BackendHost)
}

// TestRecoverProjectState_RestoresReservedHealthRoute pins that
// recoverProjectState re-installs the _devm.<project>.<tld> reserved
// route on daemon restart. Without this, an adopted project's mac
// proxy-listener watchdog probes 502 no-route on every 60s tick,
// declares drift, and respawns the project's listeners forever — each
// respawn briefly drops real traffic. The snapshot's Routes
// never carries the reserved route (Apply rejects reserved
// hostnames from user input), so recover has to install it separately.
func TestRecoverProjectState_RestoresReservedHealthRoute(t *testing.T) {
	const projectID = "recover-reserved-proj"
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		policyAuthority.PurgeProject(projectID)
	})

	ironProxyState.put(projectID, projectInfo{HTTPPort: 40001, HTTPSPort: 40002, DNSPort: 40003})

	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{
		Cfg: schema.Config{Project: schema.Project{Name: projectID}},
	}))

	routes := route.New(identity.Prod.TLD)
	recoverProjectState(t.Context(), identity.Prod, routes, projectID, strPtr("127.42.0.17"))

	reservedHost := "_devm." + projectID + "." + identity.Prod.TLD
	r, ok := routes.Lookup(reservedHost, projectID)
	require.True(t, ok, "recoverProjectState must install the reserved health route %q", reservedHost)
	assert.Equal(t, "127.42.0.17", r.BackendHost, "reserved route must target the recovered project IP")
	assert.Equal(t, route.DevmServePort, r.BackendPort, "reserved route must target devm serve's port")

	reservedFilesHost := "files." + projectID + "." + identity.Prod.TLD
	rf, ok := routes.Lookup(reservedFilesHost, projectID)
	require.True(t, ok, "recoverProjectState must install the reserved filestash route %q", reservedFilesHost)
	assert.Equal(t, "127.42.0.17", rf.BackendHost)
	assert.Equal(t, route.FilestashServePort, rf.BackendPort)

	reservedPreviewHost := "preview." + projectID + "." + identity.Prod.TLD
	rp, ok := routes.Lookup(reservedPreviewHost, projectID)
	require.True(t, ok, "recoverProjectState must install the reserved preview route %q", reservedPreviewHost)
	assert.Equal(t, "127.42.0.17", rp.BackendHost)
	assert.Equal(t, route.DevmServePort, rp.BackendPort)
}

// After a daemon restart, recoverProjectState must re-serve the adopted
// project's policy socket with the allowlist recomputed from the state
// snapshot — until it runs, every guest request fail-closes with a 502.
func TestRecoverProjectState_ServesSnapshotAllowlist(t *testing.T) {
	const projectID = "recover-policy-proj"
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		policyAuthority.PurgeProject(projectID)
	})

	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{
		Cfg: schema.Config{
			Network: schema.Network{Allow: []schema.AllowEntry{{Host: "example.com"}}},
		},
	}))

	recoverProjectState(t.Context(), identity.Prod, route.New(identity.Prod.TLD), projectID, nil)

	sockPath, err := IronPolicySocketPath(identity.Prod, projectID)
	require.NoError(t, err)
	client := dialPolicy(t, sockPath)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := client.TransformRequest(ctx, policyReq("example.com", "GET", "/"))
	require.NoError(t, err)
	require.Equal(t, transformv1.TransformAction_TRANSFORM_ACTION_CONTINUE, resp.GetAction())
	resp, err = client.TransformRequest(ctx, policyReq("blocked.example", "GET", "/"))
	require.NoError(t, err)
	require.Equal(t, transformv1.TransformAction_TRANSFORM_ACTION_REJECT, resp.GetAction())
}

// TestAdoptOneIronProxy_UnreadableConfig_StillServesPolicy covers the
// adoption gap where a discovered iron-proxy's on-disk config is
// missing (or otherwise unreadable) — historically this `continue`d
// past recoverProjectState entirely, leaving the running adopted VM's
// egress fail-closed at 502 forever, since the policy socket was never
// re-served. loadIronProxyInfoFromConfig failing must not stop the
// policy re-serve from happening: ports go unrecovered, but the socket
// still comes up with the allowlist recomputed from the state
// snapshot.
// An adopted iron-proxy whose project has no tart VM at all — not even a
// stopped one — serves nothing and never will: startVM spawns a fresh
// proxy, and nothing else dials this one. Adoption must stop it and
// leave no daemon state behind, instead of preserving it forever (the
// accumulation that produced 29 strays and a squatted pool IP in the
// field). A real process stands in for the proxy so the stop path's
// signal delivery is exercised, not stubbed.
func TestAdoptOneIronProxy_StopsProxyWithNoVM(t *testing.T) {
	const projectID = "gc-no-vm-proj"
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		policyAuthority.PurgeProject(projectID)
	})

	stand := exec.Command("sleep", "300")
	require.NoError(t, stand.Start())
	t.Cleanup(func() { _ = stand.Process.Kill() })
	// Reap immediately on death: the test is the stand-in's parent, so
	// without a waiter the killed child would linger as a zombie that
	// still answers signal 0 — fooling both this test's liveness check
	// and the supervisor's own death poll. Production adopted pids are
	// never the daemon's children, so no zombie exists there.
	waitCh := make(chan error, 1)
	go func() { waitCh <- stand.Wait() }()

	sup := supervisor.New()
	vmNames := map[string]bool{"some-other-project": true}
	adoptOneIronProxy(context.Background(), identity.Prod, sup, route.New(identity.Prod.TLD), DiscoveredIronProxy{Process: heldProcess(t, stand.Process.Pid), ProjectID: projectID}, nil, vmNames)

	select {
	case err := <-waitCh:
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr, "stand-in must have been signalled, not exited cleanly")
		require.Equal(t, syscall.SIGTERM, exitErr.Sys().(syscall.WaitStatus).Signal(),
			"orphan stop must deliver graceful TERM first")
	case <-time.After(15 * time.Second):
		t.Fatal("orphaned proxy process was not stopped")
	}

	// No state, no policy socket.
	_, ok := ironProxyState.get(projectID)
	assert.False(t, ok, "orphaned project must not enter ironProxyState")
	sockPath, err := IronPolicySocketPath(identity.Prod, projectID)
	require.NoError(t, err)
	_, statErr := os.Stat(sockPath)
	assert.True(t, os.IsNotExist(statErr), "no policy socket may be served for an orphaned project")
}

// Adoption serves the policy socket at the path RECORDED in iron-proxy's
// config (the grpc transform's target — the path the running proxy
// actually dials), never a re-derived one. Re-derivation can disagree
// with the recording when os.TempDir()'s TMPDIR context differs between
// the spawning and adopting daemon runs; the config file is the one
// source of truth for where the proxy dials.
func TestAdoptOneIronProxy_ServesRecordedPolicyTarget(t *testing.T) {
	const projectID = "adopt-recorded-target-proj"
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		policyAuthority.PurgeProject(projectID)
	})

	// A recorded target the deriver would never produce.
	recDir, err := os.MkdirTemp("", "polrec")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(recDir) })
	recPath := filepath.Join(recDir, "rec.sock")

	cfgPath, err := IronProxyConfigPath(identity.Prod, projectID)
	require.NoError(t, err)
	require.NoError(t, writeIronProxyConfig(cfgPath, IronProxyConfig{
		HTTPListen:   "127.0.0.1:18080",
		HTTPSListen:  "127.0.0.1:18443",
		DNSListen:    "127.0.0.1:18053",
		DNSProxyIP:   "192.0.2.1",
		CACertPath:   "/tmp/ca.crt",
		CAKeyPath:    "/tmp/ca.key",
		PolicyTarget: "unix://" + recPath,
	}))
	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{
		Cfg: schema.Config{
			Network: schema.Network{Allow: []schema.AllowEntry{{Host: "example.com"}}},
		},
	}))

	sup := supervisor.New()
	adoptOneIronProxy(context.Background(), identity.Prod, sup, route.New(identity.Prod.TLD), DiscoveredIronProxy{Process: standInProxy(t), ProjectID: projectID}, nil, map[string]bool{projectID: true})

	client := dialPolicy(t, recPath)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := client.TransformRequest(ctx, policyReq("example.com", "GET", "/"))
	require.NoError(t, err, "policy must be served at the recorded target, where the proxy dials")
	require.Equal(t, transformv1.TransformAction_TRANSFORM_ACTION_CONTINUE, resp.GetAction())

	// And nothing serves at the re-derived location — the recorded path
	// is authoritative, not merely an alias.
	derived, err := IronPolicySocketPath(identity.Prod, projectID)
	require.NoError(t, err)
	_, statErr := os.Stat(derived)
	assert.True(t, os.IsNotExist(statErr),
		"no socket may exist at the re-derived path %s when the config records %s", derived, recPath)
}

func TestAdoptOneIronProxy_UnreadableConfig_StillServesPolicy(t *testing.T) {
	const projectID = "adopt-no-config-proj"
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		policyAuthority.PurgeProject(projectID)
	})

	// No IronProxyConfigPath file is ever written for this project —
	// loadIronProxyInfoFromConfig must fail with ENOENT.
	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{
		Cfg: schema.Config{
			Network: schema.Network{Allow: []schema.AllowEntry{{Host: "example.com"}}},
		},
	}))

	sup := supervisor.New()
	adoptOneIronProxy(context.Background(), identity.Prod, sup, route.New(identity.Prod.TLD), DiscoveredIronProxy{Process: standInProxy(t), ProjectID: projectID}, nil, map[string]bool{projectID: true})

	// With no prior ironProxyState entry, an unreadable config, and no
	// address from the operator, no entry must be created at
	// all — a bare zero-port/zero-everything entry would make
	// SetProjectAddress push a FORWARDING rule at HostLoopIP:0 and make
	// the iron-proxy watchdog check treat a perfectly healthy adopted proxy
	// as ProxyMissing and try to kill+respawn it.
	_, ok := ironProxyState.get(projectID)
	assert.False(t, ok, "no ironProxyState entry must be created when the config is unreadable and the operator holds no address")

	sockPath, err := IronPolicySocketPath(identity.Prod, projectID)
	require.NoError(t, err)
	client := dialPolicy(t, sockPath)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := client.TransformRequest(ctx, policyReq("example.com", "GET", "/"))
	require.NoError(t, err, "policy socket must still be served despite the unreadable config")
	require.Equal(t, transformv1.TransformAction_TRANSFORM_ACTION_CONTINUE, resp.GetAction())
	resp, err = client.TransformRequest(ctx, policyReq("blocked.example", "GET", "/"))
	require.NoError(t, err)
	require.Equal(t, transformv1.TransformAction_TRANSFORM_ACTION_REJECT, resp.GetAction())
}

// TestAdoptOneIronProxy_UnreadableConfig_ProjectIPStillRestored covers
// the other half of the ironProxyState contract for an unreadable
// config: when the operator holds an address for the project, an entry
// must still be created to carry it, even though the config-load
// failure means no ports get rehydrated.
func TestAdoptOneIronProxy_UnreadableConfig_ProjectIPStillRestored(t *testing.T) {
	const projectID = "adopt-no-config-ip-proj"
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		policyAuthority.PurgeProject(projectID)
	})

	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{
		Cfg: schema.Config{Project: schema.Project{Name: projectID}},
	}))

	sup := supervisor.New()
	adoptOneIronProxy(context.Background(), identity.Prod, sup, route.New(identity.Prod.TLD), DiscoveredIronProxy{Process: standInProxy(t), ProjectID: projectID}, strPtr("127.42.0.11"), map[string]bool{projectID: true})

	info, ok := ironProxyState.get(projectID)
	require.True(t, ok, "an entry must be created to carry the restored ProjectIP")
	assert.Equal(t, "127.42.0.11", info.ProjectIP)
	assert.Zero(t, info.HTTPPort, "ports must not be recovered when the config file is unreadable")
}

// TestRecoverProjectState_MissingSnapshot_LeavesStateUntouched covers a
// project whose config was never written to disk (or the snapshot is
// malformed) — recoverProjectState has nothing to restore or rebuild,
// so it must return without touching the pre-seeded ironProxyState
// entry or the routes table.
func TestRecoverProjectState_MissingSnapshot_LeavesStateUntouched(t *testing.T) {
	const projectID = "no-snapshot-proj"
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		policyAuthority.PurgeProject(projectID)
	})

	seeded := projectInfo{HTTPPort: 111, HTTPSPort: 222, DNSPort: 333}
	ironProxyState.put(projectID, seeded)

	routes := route.New(identity.Prod.TLD)
	recoverProjectState(t.Context(), identity.Prod, routes, projectID, strPtr("127.42.0.5"))

	info, ok := ironProxyState.get(projectID)
	assert.True(t, ok)
	assert.Equal(t, seeded, info, "no snapshot means nothing to restore — entry must be untouched")

	assert.Empty(t, routes.AllByProject()[projectID])
}

// TestRecoverProjectState_NoPriorEntry_SnapshotStillAppliesRoutes covers
// the defensive case where ironProxyState holds no entry yet for the
// project (e.g. called outside AdoptIronProxies's normal
// config-rehydration-first order): given only a state snapshot,
// recoverProjectState must still create an entry and install the
// applied config's routes on the operator's address.
func TestRecoverProjectState_NoPriorEntry_SnapshotStillAppliesRoutes(t *testing.T) {
	const projectID = "vm-down-proj"
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		policyAuthority.PurgeProject(projectID)
	})

	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{
		Cfg: schema.Config{
			Project: schema.Project{Name: projectID},
			Services: schema.OrderedMapOf(map[string]schema.Service{
				"db": {Port: 5432, Hostname: "db.vm-down-proj.test", Direct: true},
			}),
		},
	}))

	routes := route.New(identity.Prod.TLD)
	recoverProjectState(t.Context(), identity.Prod, routes, projectID, strPtr("127.42.0.6"))

	_, ok := ironProxyState.get(projectID)
	assert.True(t, ok)

	route, ok := findRoute(routes, "db.vm-down-proj.test")
	require.True(t, ok)
	assert.True(t, route.Direct, "the direct flag must survive the snapshot round-trip")
	assert.Equal(t, projectID, route.Project)
}

// TestRecoverProjectState_UsesTheGivenAddress pins that an adopted
// project's address is the operator's: the snapshot holds none, and
// iron-proxy's on-disk config holds none either.
func TestRecoverProjectState_UsesTheGivenAddress(t *testing.T) {
	const projectID = "recover-ip-proj"
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		policyAuthority.PurgeProject(projectID)
	})

	ironProxyState.put(projectID, projectInfo{HTTPPort: 59481, HTTPSPort: 59482, DNSPort: 59483})

	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{
		Cfg: schema.Config{Project: schema.Project{Name: projectID}},
	}))

	routes := route.New(identity.Prod.TLD)
	recoverProjectState(t.Context(), identity.Prod, routes, projectID, strPtr("127.42.0.7"))

	info, ok := ironProxyState.get(projectID)
	require.True(t, ok)
	assert.Equal(t, "127.42.0.7", info.ProjectIP)
	assert.Equal(t, 59481, info.HTTPPort, "pre-seeded ports must survive setting the address")
	health, ok := routes.Lookup("_devm."+projectID+"."+identity.Prod.TLD, projectID)
	require.True(t, ok, "the reserved routes come up on the given address")
	assert.Equal(t, "127.42.0.7", health.BackendHost)
}

// TestRecoverProjectState_NoAddressWaits pins that a project the
// operator holds no address for gets no address and no routes: they
// wait for SetProjectAddress.
func TestRecoverProjectState_NoAddressWaits(t *testing.T) {
	const projectID = "recover-noaddr-proj"
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		policyAuthority.PurgeProject(projectID)
	})

	ironProxyState.put(projectID, projectInfo{HTTPPort: 59481, HTTPSPort: 59482, DNSPort: 59483})
	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{
		Cfg: schema.Config{
			Project: schema.Project{Name: projectID},
			Services: schema.OrderedMapOf(map[string]schema.Service{
				"db": {Port: 5432, Hostname: "db.recover-noaddr-proj.test", Direct: true},
			}),
		},
	}))

	routes := route.New(identity.Prod.TLD)
	recoverProjectState(t.Context(), identity.Prod, routes, projectID, nil)

	info, ok := ironProxyState.get(projectID)
	require.True(t, ok)
	assert.Empty(t, info.ProjectIP)
	assert.Empty(t, routes.AllByProject()[projectID], "no route comes up before the project has an address")
}

func TestLoadIronProxyInfoFromConfig_MalformedListen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
dns:
  listen: "not-a-hostport"
proxy:
  http_listen: "192.168.64.1:80"
  https_listen: "192.168.64.1:443"
`), 0600))
	_, err := loadIronProxyInfoFromConfig(path)
	assert.Error(t, err)
}

// TestRecoverProjectState_SetsRestrictedMode verifies that on daemon
// startup, recoverProjectState (called per adopted project) forces the
// project back to restricted mode — the fail-safe default. This ensures
// that even if a project was left in passthrough mode when the daemon
// died, recovery resets it to restricted on the next startup.
func TestRecoverProjectState_SetsRestrictedMode(t *testing.T) {
	const projectID = "recover-restrict-proj"
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() { ironProxyState.del(projectID) })

	// Seed the authority with passthrough mode BEFORE recovery, to prove
	// recovery actively resets it (not just leaves it at the default).
	// tempAuth is captured in a local so cleanup can purge it directly:
	// t.Cleanup callbacks run AFTER this function's own defers, so by
	// the time a cleanup fires the `defer` below has already restored
	// the package-level policyAuthority back to orig — a cleanup that
	// referenced the package-level var would purge orig (a no-op) and
	// leak tempAuth's grpc listener and socket file.
	orig := policyAuthority
	tempAuth := NewPolicyAuthority()
	t.Cleanup(func() { tempAuth.PurgeProject(projectID) })
	policyAuthority = tempAuth
	policyAuthority.SetMode(projectID, ModePassthrough)
	defer func() { policyAuthority = orig }()

	// Create a state snapshot with the project's allowlist.
	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{
		Cfg: schema.Config{
			Network: schema.Network{Allow: []schema.AllowEntry{{Host: "github.com"}}},
		},
	}))

	recoverProjectState(t.Context(), identity.Prod, route.New(identity.Prod.TLD), projectID, nil)

	if got := policyAuthority.modeFor(projectID); got != ModeRestricted {
		t.Fatalf("recovery should force mode=restricted; got %v", got)
	}
}

// startReapedSleep starts a sleep as a stand-in for a running
// iron-proxy and reaps it when it dies, so a killed stand-in reads as
// gone rather than as a zombie.
// standInProxy is a live process standing in for an adopted
// iron-proxy, stopped when the test ends.
func standInProxy(t *testing.T) procid.Process {
	t.Helper()
	pid, _ := startReapedSleep(t)
	return heldProcess(t, pid)
}

func startReapedSleep(t *testing.T) (int, <-chan struct{}) {
	t.Helper()
	cmd := exec.Command("sleep", "300")
	require.NoError(t, cmd.Start())
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	return cmd.Process.Pid, done
}

// Two live iron-proxies for one project: the one adopted first is kept,
// and the second is stopped and logged, never left running untracked.
func TestAdoptOneIronProxy_SecondLiveProxyIsStopped(t *testing.T) {
	const projectID = "adopt-duplicate-proj"
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		policyAuthority.PurgeProject(projectID)
	})
	kept, _ := startReapedSleep(t)
	dup, dupDone := startReapedSleep(t)

	sup := supervisor.New()
	vmNames := map[string]bool{projectID: true}
	adoptOneIronProxy(context.Background(), identity.Prod, sup, route.New(identity.Prod.TLD), DiscoveredIronProxy{Process: heldProcess(t, kept), ProjectID: projectID}, nil, vmNames)
	adoptOneIronProxy(context.Background(), identity.Prod, sup, route.New(identity.Prod.TLD), DiscoveredIronProxy{Process: heldProcess(t, dup), ProjectID: projectID}, nil, vmNames)

	select {
	case <-dupDone:
	case <-time.After(15 * time.Second):
		t.Fatal("the second iron-proxy for the project was not stopped")
	}
	assert.Equal(t, kept, sup.Status(supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy}).PID,
		"the first adopted iron-proxy is not the one held")
}

func TestParseEtime(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"00:07":      7 * time.Second,
		"12:34":      12*time.Minute + 34*time.Second,
		"01:02:03":   time.Hour + 2*time.Minute + 3*time.Second,
		"2-01:02:03": 49*time.Hour + 2*time.Minute + 3*time.Second,
	} {
		got, err := parseEtime(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"", "7", "1:2:3:4", "x:01", "x-01:02"} {
		_, err := parseEtime(in)
		assert.Error(t, err, in)
	}
}

// Adoption keeps the newest iron-proxy of a project: it is ordered
// first, so it is adopted and any older one is the duplicate stopped.
func TestNewestFirst(t *testing.T) {
	got := newestFirst([]listedIronProxy{
		{PID: 1109, ProjectID: "p", Elapsed: 2 * time.Hour},
		{PID: 26570, ProjectID: "p", Elapsed: time.Minute},
		{PID: 300, ProjectID: "q", Elapsed: time.Minute},
	})
	assert.Equal(t, []int{26570, 300, 1109}, []int{got[0].PID, got[1].PID, got[2].PID})
}

// exitedProcess is a process found while it ran, which has since exited
// and been reaped.
func exitedProcess(t *testing.T) procid.Process {
	t.Helper()
	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())
	p := heldProcess(t, cmd.Process.Pid)
	require.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait()
	return p
}

// An iron-proxy that exits between discovery and Adopt is neither a
// duplicate nor an orphan to stop: it is skipped, with no error logged,
// whatever the VM listing says.
func TestAdoptOneIronProxy_AProxyThatExitedIsSkippedQuietly(t *testing.T) {
	const projectID = "adopt-exited-proj"
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() {
		ironProxyState.del(projectID)
		policyAuthority.PurgeProject(projectID)
	})
	for name, vmNames := range map[string]map[string]bool{
		"orphan":   {"some-other-project": true},
		"has a VM": {projectID: true},
	} {
		t.Run(name, func(t *testing.T) {
			errs := captureDaemonErrors(t)
			sup := supervisor.New()
			adoptOneIronProxy(context.Background(), identity.Prod, sup, route.New(identity.Prod.TLD), DiscoveredIronProxy{Process: exitedProcess(t), ProjectID: projectID}, nil, vmNames)
			assert.Empty(t, errs.String())
			assert.False(t, sup.Status(supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy}).Present)
		})
	}
}

// Discovery identifies each process as ps listed it: a PID now held by a
// process that started at another time than its line implies is not
// that iron-proxy, and neither is a PID no process holds.
func TestIdentifyIronProxies(t *testing.T) {
	livePID, _ := startReapedSleep(t)
	live := heldProcess(t, livePID)
	listedAt := time.Now()
	started, err := live.StartedAt()
	require.NoError(t, err)
	sinceStart := listedAt.Sub(started).Truncate(time.Second)

	got := identifyIronProxies(context.Background(), []listedIronProxy{
		{PID: livePID, ProjectID: "listed", Elapsed: sinceStart},
		{PID: livePID, ProjectID: "reused", Elapsed: sinceStart + time.Hour},
		{PID: exitedPID(t), ProjectID: "exited", Elapsed: time.Second},
	}, listedAt, listedAt)
	require.Len(t, got, 1)
	assert.Equal(t, "listed", got[0].ProjectID)
	assert.Equal(t, live, got[0].Process)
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

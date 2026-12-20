package host

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/ironproxy"
	transformv1 "github.com/mdubb86/devm/internal/ironproxy/transformv1"
	"github.com/mdubb86/devm/internal/setsidshim"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/mdubb86/devm/internal/wire"
)

// TestIronPolicySocketPath_ShortHome pins the common case: a normal-length
// HOME produces a debuggable projectID-named socket path. Uses "/tmp"
// rather than t.TempDir() — t.TempDir() nests under macOS's deep TMPDIR
// and would itself blow the sun_path cap, exercising the fallback branch
// instead of the primary one this test targets. "/tmp" is short,
// world-writable (no sudo), and independent of ambient machine state
// (unlike the real $HOME, whose length isn't guaranteed and which would
// make this test touch the live prod runtime dir).
func TestIronPolicySocketPath_ShortHome(t *testing.T) {
	t.Setenv("HOME", "/tmp")
	p, err := IronPolicySocketPath(identity.Prod, "myproj")
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(p, "/iron-proxy/myproj.sock"), p)
	assert.LessOrEqual(t, len(p), 100)
}

// TestIronPolicySocketPath_DeepHomeFallsBackToTempDir pins that a deep
// $HOME (which blows macOS's 104-byte sun_path cap even after hashing
// under runDir) falls back to a short, deterministic path under
// os.TempDir() instead of erroring.
func TestIronPolicySocketPath_DeepHomeFallsBackToTempDir(t *testing.T) {
	t.Setenv("HOME", filepath.Join(t.TempDir(), strings.Repeat("d", 60)))
	p, err := IronPolicySocketPath(identity.Prod, "myproj")
	require.NoError(t, err)
	assert.LessOrEqual(t, len(p), 100)
	// Falls back into a dedicated devm-pol subdir of os.TempDir(), not
	// loose in the shared temp dir — a stray world-readable socket
	// there would let any other user on the box connect to the policy
	// transform.
	wantDir := filepath.Join(os.TempDir(), "devm-pol")
	assert.Equal(t, wantDir, filepath.Dir(p), "fallback socket must live under a dedicated devm-pol subdir")
	info, err := os.Stat(wantDir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0700), info.Mode().Perm(), "devm-pol dir must be 0700")
	// Deterministic: adoption after a daemon restart must re-derive the
	// same path SpawnIronProxy used.
	p2, err := IronPolicySocketPath(identity.Prod, "myproj")
	require.NoError(t, err)
	assert.Equal(t, p, p2)
	// Distinct per project and per identity.
	q, err := IronPolicySocketPath(identity.Prod, "otherproj")
	require.NoError(t, err)
	assert.NotEqual(t, p, q)
}

// TestIronPolicySocketPath_FallbackKeyedOnRuntimeDir pins that the
// temp-dir fallback is keyed on the runtime dir, not just the identity
// name: two daemons with the same identity and project but different
// runtime dirs must never share a policy socket.
func TestIronPolicySocketPath_FallbackKeyedOnRuntimeDir(t *testing.T) {
	deep := strings.Repeat("d", 60)
	t.Setenv("HOME", filepath.Join(t.TempDir(), deep))
	a, err := IronPolicySocketPath(identity.Prod, "myproj")
	require.NoError(t, err)
	again, err := IronPolicySocketPath(identity.Prod, "myproj")
	require.NoError(t, err)
	assert.Equal(t, a, again, "same runtime dir and project must derive the same path")

	t.Setenv("HOME", filepath.Join(t.TempDir(), deep))
	b, err := IronPolicySocketPath(identity.Prod, "myproj")
	require.NoError(t, err)
	assert.NotEqual(t, a, b, "different runtime dirs must derive different paths")

	for _, p := range []string{a, b} {
		assert.Equal(t, filepath.Join(os.TempDir(), "devm-pol"), filepath.Dir(p), "both must take the fallback branch")
		assert.LessOrEqual(t, len(p), 100)
	}
}

// TestSpawnIronProxy_WrapsWithSetsidShim pins that iron-proxy is
// started via the setsid shim (not directly). Without the shim,
// iron-proxy runs in the daemon's session and dies on `launchctl
// bootout` during devm upgrade.
func TestSpawnIronProxy_WrapsWithSetsidShim(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() { policyAuthority.StopServing("p-shim-test") })

	// Substitute the low-level spawn seam so this test never execs the
	// shim or iron-proxy — it only inspects the *exec.Cmd that
	// SpawnIronProxy built.
	var gotCmd *exec.Cmd
	var gotStore supervisor.ShimStore
	origSpawn := ironProxySpawn
	t.Cleanup(func() { ironProxySpawn = origSpawn })
	ironProxySpawn = func(_ context.Context, _ *supervisor.Supervisor, _ supervisor.Key, cmd *exec.Cmd, _ func() bool, store supervisor.ShimStore) error {
		gotCmd, gotStore = cmd, store
		return nil
	}

	sup := supervisor.New()
	proxyCfg := IronProxyConfig{
		HTTPListen:  "127.0.0.1:0",
		HTTPSListen: "127.0.0.1:0",
		CACertPath:  "/tmp/ca.crt",
		CAKeyPath:   "/tmp/ca.key",
	}
	err := SpawnIronProxy(context.Background(), identity.Prod, sup, "p-shim-test", proxyCfg, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, gotCmd)

	require.NoError(t, identity.Prod.EnsureRuntimeDir())
	runDir := identity.Prod.RuntimeDir()
	shimPath, err := setsidshim.Ensure(runDir)
	require.NoError(t, err)
	binaryPath, err := ironproxy.Ensure(runDir)
	require.NoError(t, err)

	assert.Equal(t, shimPath, gotCmd.Path, "argv[0] (Path) must be the setsid shim")
	require.GreaterOrEqual(t, len(gotCmd.Args), 4, "want shim, binary, -config, path")
	assert.Equal(t, shimPath, gotCmd.Args[0])
	assert.Equal(t, binaryPath, gotCmd.Args[1], "argv[1] must be the iron-proxy binary path")
	assert.Equal(t, "-config", gotCmd.Args[2])

	assert.Equal(t, supervisor.ShimStore{
		Dir:     filepath.Join(identity.Prod.LogStoreRoot(), "p-shim-test-proxy"),
		Source:  "iron-proxy",
		Project: "p-shim-test",
	}, gotStore, "iron-proxy's output must go to the project's proxy store")
}

// TestSpawnIronProxy_OnUnexpectedExitWritesCacheMissing pins the
// crash-callback SpawnIronProxy builds for its supervisor.Spawn call:
// the ironProxySpawn seam is faked to capture the onUnexpectedExit
// closure instead of actually spawning anything, and invoking that
// closure directly must write ProxyMissing into the cache for this
// project — the mechanism that keeps the cache fresh the instant
// iron-proxy dies, without waiting for the next watchdog tick.
func TestSpawnIronProxy_OnUnexpectedExitWritesCacheMissing(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const projectID = "p-crash-test"
	t.Cleanup(func() { policyAuthority.StopServing(projectID) })

	var capturedHook func() bool
	origSpawn := ironProxySpawn
	t.Cleanup(func() { ironProxySpawn = origSpawn })
	ironProxySpawn = func(_ context.Context, _ *supervisor.Supervisor, _ supervisor.Key, _ *exec.Cmd, onUnexpectedExit func() bool, _ supervisor.ShimStore) error {
		capturedHook = onUnexpectedExit
		return nil
	}

	sup := supervisor.New()
	cache := NewStateCache()
	cache.AddProject(projectID)
	cache.SetIronProxyHealth(projectID, wire.ProxyHealth{Status: wire.ProxyOK})
	proxyCfg := IronProxyConfig{
		HTTPListen:  "127.0.0.1:0",
		HTTPSListen: "127.0.0.1:0",
		CACertPath:  "/tmp/ca.crt",
		CAKeyPath:   "/tmp/ca.key",
	}
	require.NoError(t, SpawnIronProxy(context.Background(), identity.Prod, sup, projectID, proxyCfg, nil, cache))
	require.NotNil(t, capturedHook, "SpawnIronProxy must pass an onUnexpectedExit hook to the spawn seam")

	capturedHook()

	row, ok := cache.ProjectRow(projectID)
	require.True(t, ok)
	assert.Equal(t, wire.ProxyMissing, row.IronProxyHealth.Status, "an unexpected exit must flip the cached health to missing")
}

// An iron-proxy exit hook that fires after a destroy removed the row
// leaves no row behind.
func TestSpawnIronProxy_OnUnexpectedExit_NoCacheRow_NotCreated(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const projectID = "p-crash-norow"
	t.Cleanup(func() { policyAuthority.StopServing(projectID) })

	var capturedHook func() bool
	origSpawn := ironProxySpawn
	t.Cleanup(func() { ironProxySpawn = origSpawn })
	ironProxySpawn = func(_ context.Context, _ *supervisor.Supervisor, _ supervisor.Key, _ *exec.Cmd, onUnexpectedExit func() bool, _ supervisor.ShimStore) error {
		capturedHook = onUnexpectedExit
		return nil
	}

	cache := NewStateCache()
	proxyCfg := IronProxyConfig{
		HTTPListen:  "127.0.0.1:0",
		HTTPSListen: "127.0.0.1:0",
		CACertPath:  "/tmp/ca.crt",
		CAKeyPath:   "/tmp/ca.key",
	}
	require.NoError(t, SpawnIronProxy(context.Background(), identity.Prod, supervisor.New(), projectID, proxyCfg, nil, cache))
	require.NotNil(t, capturedHook)

	capturedHook()

	_, ok := cache.ProjectRow(projectID)
	assert.False(t, ok)
}

// SpawnIronProxy must (a) serve the project's TransformService socket
// before the proxy process starts and (b) render the grpc transform's
// target pointing at exactly that socket — otherwise every guest
// request 502s until something else serves it.
func TestSpawnIronProxy_ServesPolicySocketAndSetsTarget(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const projectID = "p-policy-test"
	t.Cleanup(func() { policyAuthority.StopServing(projectID) })

	origSpawn := ironProxySpawn
	t.Cleanup(func() { ironProxySpawn = origSpawn })
	ironProxySpawn = func(_ context.Context, _ *supervisor.Supervisor, _ supervisor.Key, _ *exec.Cmd, _ func() bool, _ supervisor.ShimStore) error {
		return nil
	}

	sup := supervisor.New()
	proxyCfg := IronProxyConfig{
		HTTPListen:  "127.0.0.1:0",
		HTTPSListen: "127.0.0.1:0",
		CACertPath:  "/tmp/ca.crt",
		CAKeyPath:   "/tmp/ca.key",
		AllowList:   []string{"example.com"},
	}
	require.NoError(t, SpawnIronProxy(context.Background(), identity.Prod, sup, projectID, proxyCfg, nil, nil))

	sockPath, err := IronPolicySocketPath(identity.Prod, projectID)
	require.NoError(t, err)

	// The socket must be live: a TransformService client connecting to it
	// gets an allow verdict for the configured host and a devm 403 for
	// anything else.
	client := dialPolicy(t, sockPath)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := client.TransformRequest(ctx, policyReq("example.com", "GET", "/"))
	require.NoError(t, err)
	require.Equal(t, transformv1.TransformAction_TRANSFORM_ACTION_CONTINUE, resp.GetAction())
	resp, err = client.TransformRequest(ctx, policyReq("blocked.example", "GET", "/"))
	require.NoError(t, err)
	require.Equal(t, transformv1.TransformAction_TRANSFORM_ACTION_REJECT, resp.GetAction())

	// The rendered config's grpc transform must dial that same socket.
	cfgPath, err := IronProxyConfigPath(identity.Prod, projectID)
	require.NoError(t, err)
	blob, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, yaml.Unmarshal(blob, &got))
	transform := got["transforms"].([]any)[0].(map[string]any)
	require.Equal(t, "grpc", transform["name"])
	require.Equal(t, "unix://"+sockPath, transform["config"].(map[string]any)["target"])
}

func TestBuildIronProxyConfig_HasExpectedFields(t *testing.T) {
	cfg := IronProxyConfig{
		HTTPListen:   "192.168.64.1:8080",
		HTTPSListen:  "192.168.64.1:8443",
		DNSListen:    "192.168.64.1:8053",
		DNSProxyIP:   "192.168.64.1",
		CACertPath:   "/Users/x/Library/Application Support/devm/ca/guest/root.crt",
		CAKeyPath:    "/Users/x/Library/Application Support/devm/ca/guest/root.key",
		AllowList:    []string{"github.com", "*.npmjs.org"},
		PolicyTarget: "unix:///tmp/p.sock",
	}
	blob, err := cfg.YAML()
	require.NoError(t, err)

	var got map[string]any
	require.NoError(t, yaml.Unmarshal(blob, &got))

	// dns section: always enabled (Task 9b VM injection depends on it)
	dns := got["dns"].(map[string]any)
	assert.Equal(t, true, dns["enabled"])
	assert.Equal(t, "192.168.64.1:8053", dns["listen"])
	// proxy_ip is the answer iron-proxy returns for every allow-listed
	// host. Guest's DNAT rules rewrite traffic to it. Required by iron-proxy
	// 0.45+.
	assert.Equal(t, "192.168.64.1", dns["proxy_ip"])

	// proxy section
	proxy := got["proxy"].(map[string]any)
	assert.Equal(t, "192.168.64.1:8080", proxy["http_listen"])
	assert.Equal(t, "192.168.64.1:8443", proxy["https_listen"])
	assert.Equal(t, []any{}, proxy["upstream_deny_cidrs"])
	// No tunnel listener: softnet forwards only TCP 80/443 and DNS to
	// iron-proxy, so a tunnel port would be bound but unreachable.
	_, hasTunnel := proxy["tunnel_listen"]
	assert.False(t, hasTunnel, "iron-proxy must not be given a tunnel_listen")

	// tls section
	tls := got["tls"].(map[string]any)
	assert.Contains(t, tls["ca_cert"].(string), "root.crt")
	assert.Contains(t, tls["ca_key"].(string), "root.key")

	// Leaf lifetime must outlast any proxy's uptime by a wide margin —
	// iron-proxy ages its cert cache on the monotonic clock, which stops
	// while the Mac sleeps, so a cached leaf outlives the NotAfter it
	// stamped from the wall clock. Reaching that expiry at all is the
	// bug; a year of headroom means a live proxy never gets there.
	assert.Equal(t, leafCertExpiryHours, tls["leaf_cert_expiry_hours"],
		"tls.leaf_cert_expiry_hours must be emitted so the cert cache never reaches expiry in a live proxy")

	// transforms: the policy decision is delegated to the daemon via the
	// grpc transform; no allowlist transform is emitted.
	transforms := got["transforms"].([]any)
	require.Len(t, transforms, 1)
	transform := transforms[0].(map[string]any)
	assert.Equal(t, "grpc", transform["name"])
	transformCfg := transform["config"].(map[string]any)
	assert.Equal(t, "devm-policy", transformCfg["name"])
	assert.Equal(t, "unix:///tmp/p.sock", transformCfg["target"])
}

// YAML() must refuse to render without a PolicyTarget. iron-proxy runs
// no egress check at all when no policy transform is present — a config
// missing the grpc transform would be allow-all, so rendering one is
// never acceptable.
func TestBuildIronProxyConfig_NoPolicyTarget_Errors(t *testing.T) {
	c := IronProxyConfig{
		HTTPListen:  "127.0.0.1:8080",
		HTTPSListen: "127.0.0.1:8443",
		CACertPath:  "/tmp/root.crt",
		CAKeyPath:   "/tmp/root.key",
	}
	_, err := c.YAML()
	require.ErrorContains(t, err, "PolicyTarget is required")
}

func TestIronProxyListenAddr_UsesLoopback(t *testing.T) {
	// softnet dials iron-proxy host-side — there's no vmnet bridge under
	// --net-softnet, so iron-proxy always binds loopback.
	assert.Equal(t, "127.0.0.1:8080", ironProxyListenAddr(8080))
	assert.Equal(t, "127.0.0.1:8443", ironProxyListenAddr(8443))
}

func TestSecretEnvVarName(t *testing.T) {
	assert.Equal(t, "DEVM_SECRET_GITHUB_TOKEN", secretEnvVarName("github_token"))
	assert.Equal(t, "DEVM_SECRET_ANTHROPIC_API_KEY", secretEnvVarName("anthropic_api_key"))
}

// helper: pull the `secrets` transform's secret entries out of emitted YAML.
func secretEntries(t *testing.T, blob []byte) []map[string]any {
	t.Helper()
	var got map[string]any
	require.NoError(t, yaml.Unmarshal(blob, &got))
	transforms, _ := got["transforms"].([]any)
	for _, tr := range transforms {
		tm := tr.(map[string]any)
		if tm["name"] == "secrets" {
			conf := tm["config"].(map[string]any)
			raw := conf["secrets"].([]any)
			out := make([]map[string]any, 0, len(raw))
			for _, s := range raw {
				out = append(out, s.(map[string]any))
			}
			return out
		}
	}
	return nil
}

func TestIronProxy_SecretEmission_ReplaceNestingAndRules(t *testing.T) {
	cfg := IronProxyConfig{
		HTTPListen: "x:1", HTTPSListen: "x:2", CACertPath: "/c", CAKeyPath: "/k",
		AllowList:    []string{"*"},
		PolicyTarget: "unix:///tmp/p.sock",
		Secrets: []IronSecret{
			{Name: "github_token", Value: "real-gh", Hosts: []string{"api.github.com", "uploads.github.com"}},
		},
	}
	blob, err := cfg.YAML()
	require.NoError(t, err)

	entries := secretEntries(t, blob)
	require.Len(t, entries, 1)
	e := entries[0]

	// source
	src := e["source"].(map[string]any)
	assert.Equal(t, "env", src["type"])
	assert.Equal(t, "DEVM_SECRET_GITHUB_TOKEN", src["var"])

	// replace block (NOT top-level)
	rep := e["replace"].(map[string]any)
	assert.Equal(t, "__DEVM_SECRET_github_token__", rep["proxy_value"])
	assert.Equal(t, []any{}, rep["match_headers"]) // [] = all headers
	assert.Equal(t, true, rep["match_query"], "query params must be substituted too")
	assert.Equal(t, true, rep["match_path"],
		"path substitution enabled; the policy-authority gate rejects values containing '/'")
	assert.Nil(t, rep["match_body"], "body substitution forces request buffering — must stay off")
	assert.Nil(t, e["proxy_value"], "proxy_value must be under replace:, not top-level")

	// rules: one {host} per bound host, sibling of source/replace
	rules := e["rules"].([]any)
	require.Len(t, rules, 2)
	assert.Equal(t, "api.github.com", rules[0].(map[string]any)["host"])
	assert.Equal(t, "uploads.github.com", rules[1].(map[string]any)["host"])

	// real value never in YAML
	assert.NotContains(t, string(blob), "real-gh")
}

func TestIronProxy_SecretWithNoHosts_Omitted(t *testing.T) {
	cfg := IronProxyConfig{
		HTTPListen: "x:1", HTTPSListen: "x:2", CACertPath: "/c", CAKeyPath: "/k",
		AllowList:    []string{"*"},
		PolicyTarget: "unix:///tmp/p.sock",
		Secrets:      []IronSecret{{Name: "unbound", Value: "real", Hosts: nil}},
	}
	blob, err := cfg.YAML()
	require.NoError(t, err)
	assert.NotContains(t, string(blob), "name: secrets", "unbound secret must not produce a secrets transform")
	assert.NotContains(t, string(blob), "real")
}

func TestBuildIronProxyConfig_EnablesDNSWhenListenSet(t *testing.T) {
	cfg := IronProxyConfig{
		HTTPListen:   "192.168.64.1:8080",
		HTTPSListen:  "192.168.64.1:8443",
		DNSListen:    "192.168.64.1:8053",
		CACertPath:   "/c",
		CAKeyPath:    "/k",
		PolicyTarget: "unix:///tmp/p.sock",
	}
	blob, err := cfg.YAML()
	require.NoError(t, err)

	var got map[string]any
	require.NoError(t, yaml.Unmarshal(blob, &got))

	dns := got["dns"].(map[string]any)
	assert.Equal(t, true, dns["enabled"])
	assert.Equal(t, "192.168.64.1:8053", dns["listen"])
}

func TestIronProxy_EnvVars_OnlyBoundSecrets(t *testing.T) {
	cfg := IronProxyConfig{
		Secrets: []IronSecret{
			{Name: "foo", Value: "value-1", Hosts: []string{"api.foo.com"}},
			{Name: "unbound", Value: "value-2", Hosts: nil},
		},
	}
	got := cfg.EnvVars()
	assert.Equal(t, []string{"DEVM_SECRET_FOO=value-1"}, got)
}

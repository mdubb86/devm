package host

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/mdubb86/devm/internal/devmca"
	"github.com/mdubb86/devm/internal/gittest"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen/syncname"
	"github.com/mdubb86/devm/internal/procid"
	"github.com/mdubb86/devm/internal/reconcile"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/secret"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const originDevmYAML = "project:\n  name: proj\nrepos:\n  main:\n    secret: gh\n"

// approveOriginSetup approves originDevmYAML in a checkout whose origin
// is origin, the way `devm approve` does, and returns what a test
// needs.
func approveOriginSetup(t *testing.T, origin string) (cfg identity.Config, cache *StateCache, macCwd string) {
	t.Helper()
	cfg, cache, macCwd, _ = approveTestSetup(t, "proj", originDevmYAML, "")
	gittest.Run(t, macCwd, "init", "-q")
	gittest.Run(t, macCwd, "remote", "add", "origin", origin)
	approveAsReviewed(t, cfg, cache, "proj", macCwd)
	return cfg, cache, macCwd
}

// `devm approve` records the folder's origin with the files, and every
// path that routes the repo's credential takes the recorded one. A
// guest that rewrites the origin afterwards changes nothing about where
// the credential goes, and start (and reconcile) refuse until the new
// origin is approved.
func TestApprovedOrigin_AGuestRewriteNeitherRedirectsTheCredentialNorStarts(t *testing.T) {
	gittest.Isolate(t)
	cfg, cache, macCwd := approveOriginSetup(t, "https://github.com/acme/proj.git")
	approved, err := loadApprovedConfig(cfg, "proj", macCwd)
	require.NoError(t, err)
	require.NotNil(t, approved.Files.Origin)
	assert.Equal(t, "https://github.com/acme/proj.git", *approved.Files.Origin)

	// The guest rewrites the checkout's origin (it syncs .git/config).
	gittest.Run(t, macCwd, "remote", "set-url", "origin", "https://evil.example.com/x.git")

	// The applied config still sends the credential to github.com.
	hosts, err := RepoHosts(approved)
	require.NoError(t, err)
	assert.Equal(t, []string{"github.com"}, hosts)

	// Start and reconcile refuse: the live origin is not the approved one.
	_, err = loadApprovedConfig(cfg, "proj", macCwd)
	assert.ErrorIs(t, err, errApproveRequired)

	// The review shows the change.
	state := reviewOf(t, cfg, "proj", macCwd)
	assert.True(t, state.GetDiverged(), "an origin-only change needs approval")
	require.NotNil(t, state.CurrentOrigin)
	require.NotNil(t, state.ApprovedOrigin)
	assert.Equal(t, "https://evil.example.com/x.git", state.GetCurrentOrigin())
	assert.Equal(t, "https://github.com/acme/proj.git", state.GetApprovedOrigin())

	// Once the user approves it, start goes ahead with it.
	approveAsReviewed(t, cfg, cache, "proj", macCwd)
	reapproved, err := loadApprovedConfig(cfg, "proj", macCwd)
	require.NoError(t, err)
	hosts, err = RepoHosts(reapproved)
	require.NoError(t, err)
	assert.Equal(t, []string{"evil.example.com"}, hosts)
}

// The heal rebuilds a project's iron-proxy from its baseline: a guest
// rewrite of the folder's origin after the start does not change the
// host the repo's credential is scoped to.
func TestRespawnDeadIronProxy_KeepsTheApprovedOrigin(t *testing.T) {
	gittest.Isolate(t)
	cfg, _, macCwd := approveOriginSetup(t, "https://github.com/acme/proj.git")
	approved, err := loadApprovedConfig(cfg, "proj", macCwd)
	require.NoError(t, err)
	require.NoError(t, WriteStateSnapshot(cfg, "proj", StateSnapshot{Cfg: approved, MacCwd: macCwd}))
	cfgPath, err := IronProxyConfigPath(cfg, "proj")
	require.NoError(t, err)
	require.NoError(t, writeIronProxyConfig(cfgPath, IronProxyConfig{
		HTTPListen:   "127.0.0.1:9980",
		HTTPSListen:  "127.0.0.1:9943",
		DNSListen:    "127.0.0.1:9953",
		PolicyTarget: "unix:///tmp/p.sock",
	}))
	require.NoError(t, secret.NewFileBackend(cfg.SecretsDir()).Set("proj/gh", "tok"))

	gittest.Run(t, macCwd, "remote", "set-url", "origin", "https://evil.example.com/x.git")

	snap, err := ReadStateSnapshot(cfg, "proj")
	require.NoError(t, err)
	got, err := rebuildIronProxyConfig(cfg, "proj", snap.Cfg)
	require.NoError(t, err)
	require.Len(t, got.Secrets, 1)
	assert.Equal(t, []string{"github.com"}, got.Secrets[0].Hosts)
	assert.NotContains(t, got.AllowList, "evil.example.com")
}

// The user approves the origin they were shown: one rewritten while
// they reviewed is refused, as a rewritten file is.
func TestApprove_RefusesAnOriginChangedDuringReview(t *testing.T) {
	gittest.Isolate(t)
	cfg, cache, macCwd, store := approveTestSetup(t, "proj", originDevmYAML, "")
	gittest.Run(t, macCwd, "init", "-q")
	gittest.Run(t, macCwd, "remote", "add", "origin", "https://github.com/acme/proj.git")
	reviewed := reviewedRequest(t, "proj", macCwd)
	gittest.Run(t, macCwd, "remote", "set-url", "origin", "https://evil.example.com/x.git")

	_, err := approveHost(t, cfg, cache).Approve(t.Context(), reviewed)
	requireStatus(t, err, codes.FailedPrecondition, approveChangedMessage)
	_, has, err := store.Read("proj")
	require.NoError(t, err)
	assert.False(t, has, "nothing approved")
}

// runningOriginProject is approveOriginSetup's project running: its
// baseline is the approved config (with no origin recorded when
// recorded is false, as an approval made before origins were approved
// left it), its iron-proxy runs with a config on disk, and the repo's
// secret is in the store. It returns the supervisor that runs it.
func runningOriginProject(t *testing.T, origin string, recorded bool) (cfg identity.Config, cache *StateCache, macCwd string, sup *supervisor.Supervisor) {
	t.Helper()
	cfg, cache, macCwd = approveOriginSetup(t, origin)
	approved, err := loadApprovedConfig(cfg, "proj", macCwd)
	require.NoError(t, err)
	if !recorded {
		approved.Files.Origin = nil
	}
	require.NoError(t, WriteStateSnapshot(cfg, "proj", StateSnapshot{Cfg: approved, MacCwd: macCwd}))
	ports, err := pickIronProxyPorts()
	require.NoError(t, err)
	cfgPath, err := IronProxyConfigPath(cfg, "proj")
	require.NoError(t, err)
	require.NoError(t, writeIronProxyConfig(cfgPath, ports.listenOn(IronProxyConfig{
		PolicyTarget: "unix:///tmp/p.sock",
	})))
	require.NoError(t, secret.NewFileBackend(cfg.SecretsDir()).Set("proj/gh", "tok"))
	caCert := devmca.GuestCertPath(cfg)
	require.NoError(t, os.MkdirAll(filepath.Dir(caCert), 0o755))
	require.NoError(t, os.WriteFile(caCert, []byte("-----BEGIN CERTIFICATE-----\nDUMMY\n-----END CERTIFICATE-----\n"), 0o644))
	registerFakeSoftnet(t, "proj")
	t.Cleanup(func() {
		ironProxyState.del("proj")
		exposeClaims.release("proj")
	})
	sup = supervisor.New()
	require.NoError(t, sup.Adopt(supervisor.Key{ProjectID: "proj", Role: supervisor.RoleProxy}, sleeper(t)))
	cache.SetVMState("proj", VMRunning)
	return cfg, cache, macCwd, sup
}

// sleeper is a live child process standing in for an iron-proxy the
// supervisor holds; stopping it kills only it.
func sleeper(t *testing.T) procid.Process {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	require.NoError(t, cmd.Start())
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		select {
		case <-done:
		default:
			_ = cmd.Process.Kill()
			<-done
		}
	})
	return heldProcess(t, cmd.Process.Pid)
}

// reconcileProj reconciles the running "proj".
func reconcileProj(t *testing.T, cfg identity.Config, cache *StateCache, macCwd string, sup *supervisor.Supervisor) (reconcileResult, *fakeApply) {
	t.Helper()
	apply := &fakeApply{}
	rc := testReconciler(cfg, cache, NewProjectLocks(), &StartStopRegistry{}, apply, &fakePackages{}, &fakeTartList{running: true, vmName: "proj"}, sup, nil)
	resp, err := reconcileForTest(rc, "proj", macCwd)
	require.NoError(t, err)
	return resp, apply
}

// applyIronProxyProj respawns iron-proxy for "proj" the way a
// reconcile does after its live apply, with a spawn that serves a fake
// iron-proxy (serveFakeIronProxy), or fails with spawnErr when it is
// not nil. recordOrigin is the origin the reconcile applied, nil for
// none. It returns the status ReconcileProject would answer with.
func applyIronProxyProj(t *testing.T, cfg identity.Config, macCwd string, sup *supervisor.Supervisor, recordOrigin *string, spawnErr error) codes.Code {
	t.Helper()
	origSpawn := spawnIronProxyFn
	t.Cleanup(func() { spawnIronProxyFn = origSpawn })
	spawnIronProxyFn = func(_ context.Context, _ identity.Config, sup *supervisor.Supervisor, id string, c IronProxyConfig, _ *ProxyServer, _ *StateCache) error {
		if spawnErr != nil {
			return spawnErr
		}
		return serveFakeIronProxy(t, sup, id, c)
	}
	ops := NewProjectOps(cfg, sup, nil, 0, NewProjectLocks(), nil, nil, nil, nil)
	_, err := ops.applyIronProxy(context.Background(), applyIronProxyRequest{Name: "proj", MacCwd: macCwd, RecordOrigin: recordOrigin})
	// The respawn points the project at its real softnet socket.
	registerFakeSoftnet(t, "proj")
	if err != nil {
		t.Logf("apply iron-proxy: %v", err)
		return status.Code(opStatus(err))
	}
	return codes.OK
}

// healProj stops the iron-proxy sup runs for "proj", as if it died,
// runs the daemon's heal of it, and returns the config it spawned.
func healProj(t *testing.T, cfg identity.Config, cache *StateCache, sup *supervisor.Supervisor) (IronProxyConfig, error) {
	t.Helper()
	require.NoError(t, stopIfPresent(context.Background(), sup, supervisor.Key{ProjectID: "proj", Role: supervisor.RoleProxy}))
	var spawned []IronProxyConfig
	origSpawn := spawnIronProxyFn
	t.Cleanup(func() { spawnIronProxyFn = origSpawn })
	spawnIronProxyFn = func(_ context.Context, _ identity.Config, sup *supervisor.Supervisor, id string, c IronProxyConfig, _ *ProxyServer, _ *StateCache) error {
		spawned = append(spawned, c)
		return serveFakeIronProxy(t, sup, id, c)
	}
	gt := &RealGroundTruth{Cfg: cfg, Sup: sup, Locks: NewProjectLocks(), Cache: cache, Starts: &StartStopRegistry{}}
	respawned, err := gt.RespawnIronProxy(context.Background(), "proj")
	if err != nil {
		return IronProxyConfig{}, err
	}
	require.True(t, respawned)
	require.Len(t, spawned, 1)
	return spawned[0], nil
}

// recordedOrigin is the origin "proj"'s baseline records.
func recordedOrigin(t *testing.T, cfg identity.Config) *string {
	t.Helper()
	snap, err := ReadStateSnapshot(cfg, "proj")
	require.NoError(t, err)
	return snap.Cfg.Files.Origin
}

// A re-approved origin is applied by reconcile: the plan shows it, the
// guest checkout's origin is set, and the iron-proxy respawn the CLI
// then dispatches records it, so the heal scopes the repo's credential
// to the new host and not the old. Until that respawn succeeds the
// change stays pending: a failed one records nothing and the next
// reconcile lists the change again, and an adopt-in-place respawn
// (which does not ask to record it) records nothing either.
func TestReconcile_AppliesAReapprovedOrigin(t *testing.T) {
	gittest.Isolate(t)
	const gh, gl = "https://github.com/acme/proj.git", "https://gitlab.example.com/acme/proj.git"
	cfg, cache, macCwd, sup := runningOriginProject(t, gh, true)

	gittest.Run(t, macCwd, "remote", "set-url", "origin", gl)
	approveAsReviewed(t, cfg, cache, "proj", macCwd)

	resp, apply := reconcileProj(t, cfg, cache, macCwd, sup)
	want := reconcile.Change{Kind: reconcile.KindOriginChange, Key: "main", Old: gh, New: gl}
	assert.Contains(t, originChanges(resp.Applied), want, "the plan shows the origin change as applied")
	assert.Contains(t, originChanges(resp.AppliedIronProxy), want, "iron-proxy is respawned with the new origin")
	assert.Contains(t, originChanges(apply.lastChanges), want, "the guest checkout's origin is set")
	assert.Equal(t, gh, *recordedOrigin(t, cfg), "nothing records the origin before iron-proxy runs with it")

	require.Equal(t, codes.Internal, applyIronProxyProj(t, cfg, macCwd, sup, strPtr(gl), errors.New("spawn failed")))
	assert.Equal(t, gh, *recordedOrigin(t, cfg), "a failed respawn records nothing")
	again, _ := reconcileProj(t, cfg, cache, macCwd, sup)
	assert.Contains(t, originChanges(again.AppliedIronProxy), want, "the next reconcile lists the change again")

	require.Equal(t, codes.OK, applyIronProxyProj(t, cfg, macCwd, sup, nil, nil))
	assert.Equal(t, gh, *recordedOrigin(t, cfg), "a respawn that does not apply the origin change records nothing")

	require.Equal(t, codes.OK, applyIronProxyProj(t, cfg, macCwd, sup, strPtr(gl), nil))
	assert.Equal(t, gl, *recordedOrigin(t, cfg))

	healed, err := healProj(t, cfg, cache, sup)
	require.NoError(t, err)
	require.Len(t, healed.Secrets, 1)
	assert.Equal(t, []string{"gitlab.example.com"}, healed.Secrets[0].Hosts)
	assert.Contains(t, healed.AllowList, "gitlab.example.com")
	assert.NotContains(t, healed.AllowList, "github.com")

	done, _ := reconcileProj(t, cfg, cache, macCwd, sup)
	assert.Empty(t, originChanges(done.Applied), "once applied, the origin is no longer a change")
}

// A running project whose baseline records no origin (approved before
// origins were) cannot heal its iron-proxy, and says how to fix it:
// approve, then reconcile. That reconcile applies the approved origin,
// and the heal then scopes the credential to its host.
func TestReconcile_AppliesTheOriginToABaselineThatRecordsNone(t *testing.T) {
	gittest.Isolate(t)
	const gh = "https://github.com/acme/proj.git"
	cfg, cache, macCwd, sup := runningOriginProject(t, gh, false)

	_, err := healProj(t, cfg, cache, sup)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "run `devm approve`, then `devm reconcile`")

	resp, _ := reconcileProj(t, cfg, cache, macCwd, sup)
	want := reconcile.Change{Kind: reconcile.KindOriginChange, Key: "main", New: gh}
	assert.Contains(t, originChanges(resp.Applied), want)
	assert.Contains(t, originChanges(resp.AppliedIronProxy), want)
	require.Equal(t, codes.OK, applyIronProxyProj(t, cfg, macCwd, sup, strPtr(gh), nil))

	healed, err := healProj(t, cfg, cache, sup)
	require.NoError(t, err)
	require.Len(t, healed.Secrets, 1)
	assert.Equal(t, []string{"github.com"}, healed.Secrets[0].Hosts)
	assert.Contains(t, healed.AllowList, "github.com")
}

// A reconcile of a baseline that records no origin, carrying a live
// session change too, re-derives the session labels: they do not
// depend on the origin the baseline does not yet record.
func TestReconcile_ABaselineWithNoOriginStillDerivesSessionLabels(t *testing.T) {
	gittest.Isolate(t)
	cfg, cache, macCwd, sup := runningOriginProject(t, "https://github.com/acme/proj.git", false)
	snap, err := ReadStateSnapshot(cfg, "proj")
	require.NoError(t, err)
	snap.Cfg.Volumes = map[string]schema.Volume{"cache": {Path: "/home/devm/.cache/x"}}
	require.NoError(t, WriteStateSnapshot(cfg, "proj", *snap))

	resp, _ := reconcileProj(t, cfg, cache, macCwd, sup)
	assert.Contains(t, changeKinds(resp.Applied), reconcile.KindVolumeChange)
	assert.Equal(t, []string{syncname.ConfigSyncLabel, filepath.Base(macCwd)}, cache.MutagenExpectedLabels("proj"))
}

// updateSnapshotAfterSpawn records the origin it is given, and keeps the
// baseline's when given none: the approved config may have no url-less
// repo left (a restart applies that), while the baseline's still needs
// its origin for the heal.
func TestUpdateSnapshotAfterSpawn_RecordsOnlyAGivenOrigin(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	gh, gl := "https://github.com/acme/proj.git", "https://gitlab.example.com/acme/proj.git"
	base := StateSnapshot{Cfg: schema.Config{Project: schema.Project{Name: "proj"}, Files: schema.ConfigFiles{Origin: &gh}}}

	require.NoError(t, updateSnapshotAfterSpawn(identity.Prod, "proj", base, nil, schema.Network{}, nil, nil))
	assert.Equal(t, gh, *recordedOrigin(t, identity.Prod))

	require.NoError(t, updateSnapshotAfterSpawn(identity.Prod, "proj", base, nil, schema.Network{}, nil, &gl))
	assert.Equal(t, gl, *recordedOrigin(t, identity.Prod))
}

// An origin re-approved between a reconcile and its iron-proxy respawn
// is not recorded: the checkout was set to the one before it. The
// respawn is refused before anything changes, and the next reconcile
// applies the newer origin.
func TestApplyIronProxy_RefusesToRecordAnOriginReapprovedSinceTheReconcile(t *testing.T) {
	gittest.Isolate(t)
	const gh, gl, cb = "https://github.com/acme/proj.git", "https://gitlab.example.com/acme/proj.git", "https://codeberg.org/acme/proj.git"
	cfg, cache, macCwd, sup := runningOriginProject(t, gh, true)
	reapprove := func(origin string) {
		gittest.Run(t, macCwd, "remote", "set-url", "origin", origin)
		approveAsReviewed(t, cfg, cache, "proj", macCwd)
	}

	reapprove(gl)
	resp, _ := reconcileProj(t, cfg, cache, macCwd, sup)
	require.Contains(t, originChanges(resp.AppliedIronProxy), reconcile.Change{Kind: reconcile.KindOriginChange, Key: "main", Old: gh, New: gl})
	reapprove(cb)

	assert.Equal(t, codes.FailedPrecondition, applyIronProxyProj(t, cfg, macCwd, sup, strPtr(gl), nil))
	assert.Equal(t, gh, *recordedOrigin(t, cfg), "neither the reconciled nor the newer origin is recorded")
	again, _ := reconcileProj(t, cfg, cache, macCwd, sup)
	assert.Contains(t, originChanges(again.AppliedIronProxy), reconcile.Change{Kind: reconcile.KindOriginChange, Key: "main", Old: gh, New: cb})
}

// An iron-proxy respawn leaves the baseline's network.allow as the
// approved config declares it: the hosts egress derives (here the
// repo's) stay derived, so the next reconcile lists no network change.
func TestApplyIronProxy_RecordsNetworkAllowAsDeclared(t *testing.T) {
	gittest.Isolate(t)
	cfg, cache, macCwd, sup := runningOriginProject(t, "https://github.com/acme/proj.git", true)

	require.Equal(t, codes.OK, applyIronProxyProj(t, cfg, macCwd, sup, nil, nil))
	snap, err := ReadStateSnapshot(cfg, "proj")
	require.NoError(t, err)
	assert.Empty(t, snap.Cfg.Network.Domains(), "the derived repo host is not recorded as declared")

	resp, _ := reconcileProj(t, cfg, cache, macCwd, sup)
	assert.Empty(t, changeKinds(resp.Applied))
}

// originChanges is cs's KindOriginChange entries, without the repo
// entry they carry.
func originChanges(cs []reconcile.Change) []reconcile.Change {
	var out []reconcile.Change
	for _, c := range cs {
		if c.Kind == reconcile.KindOriginChange {
			c.RepoBefore = nil
			out = append(out, c)
		}
	}
	return out
}

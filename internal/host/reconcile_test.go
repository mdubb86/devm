package host

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/devmca"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen/syncname"
	"github.com/mdubb86/devm/internal/reconcile"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/secret"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/mdubb86/devm/internal/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// setupProjectDirWithDevm creates a temporary directory with devm.yaml
// and optional devm.me.yaml, and approves the snapshot. Tests pass the
// directory as the reconcile request's MacCwd — the approve gate reads
// devm.yaml from MacCwd (the project's Mac folder).
func setupProjectDirWithDevm(t *testing.T, projectID string, devmContent string, meContent string) (string, *approve.Store) {
	t.Helper()
	projDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(projDir, "devm.yaml"), []byte(devmContent), 0644))
	var meBytes []byte
	if meContent != "" {
		meBytes = []byte(meContent)
		require.NoError(t, os.WriteFile(filepath.Join(projDir, "devm.me.yaml"), meBytes, 0644))
	}

	// Approve the snapshot so the gate check passes.
	// Pass nil (not empty bytes) for meYAML when there's no devm.me.yaml.
	store := approve.NewStore(identity.Prod)
	require.NoError(t, store.Write(projectID, []byte(devmContent), meBytes, nil, nil, nil, "user"))
	return projDir, store
}

// approvedProject writes devmYAML as projectID's devm.yaml in a fresh
// project dir, approves it, and returns the dir and the config the
// daemon parses from it — what a start or reconcile applies.
func approvedProject(t *testing.T, projectID, devmYAML string) (string, schema.Config) {
	t.Helper()
	projDir, _ := setupProjectDirWithDevm(t, projectID, devmYAML, "")
	parsed, err := config.Load(projDir)
	require.NoError(t, err)
	return projDir, parsed
}

// parseTestConfig returns the config devmYAML parses to, for seeding a
// baseline the way a start would have recorded it.
func parseTestConfig(t *testing.T, devmYAML string) schema.Config {
	t.Helper()
	parsed, err := config.Parse(t.TempDir(), schema.ConfigFiles{DevmYAML: []byte(devmYAML)})
	require.NoError(t, err)
	return parsed
}

// registerFakeSoftnet spins up a fake softnet control-socket listener
// for projectID and registers it in softnetState, so a reconcile
// live-apply's pushExposeMap call — which now loud-fails when
// softnetState is empty instead of silently no-opping (see expose.go)
// — has a real socket to dial. The listener accepts and discards every
// line; these tests exercise a reconcile's control flow, not
// the expose-map wire shape (that's softnet_control_test.go's job).
// Registration is cleaned up via t.Cleanup so it doesn't leak into
// other tests sharing the same project id against the package-global
// softnetState map.
func registerFakeSoftnet(t *testing.T, projectID string) {
	t.Helper()
	// AF_UNIX sun_path is capped at 104 bytes on Darwin. t.TempDir()
	// nests under $TMPDIR *and* the full test name, which overflows
	// that limit for several of this file's longer test names (see
	// softnet_paths.go's SoftnetSockDir doc for the same constraint on
	// the production code path). Root directly under /tmp with a short
	// name instead, mirroring SoftnetSockDir's approach.
	dir, err := os.MkdirTemp("/tmp", "devm-sn-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "c.sock")
	ln, err := net.Listen("unix", sock)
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
				// setExposeMap is acked; other ops are fire-and-forget.
				if strings.Contains(line, `"op":"setExposeMap"`) {
					_, _ = c.Write([]byte(`{"ok":true,"results":[]}` + "\n"))
				}
			}(c)
		}
	}()
	softnetState.put(projectID, sock)
	t.Cleanup(func() { softnetState.del(projectID) })
}

// registerFakeSoftnetAtDeterministicPath is registerFakeSoftnet for
// tests that drive the real startVM: it overwrites
// softnetState with SoftnetControlSock's deterministic path before
// spawning, so the fake must listen exactly there for the (now fatal)
// expose push to be acked. The path hashes the test's HOME-derived
// runtime dir, so it can't collide with a live daemon's sockets.
func registerFakeSoftnetAtDeterministicPath(t *testing.T, projectID string) {
	t.Helper()
	sock := SoftnetControlSock(identity.Prod, projectID)
	require.NoError(t, os.MkdirAll(filepath.Dir(sock), 0o700))
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close(); os.Remove(sock) })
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
					_, _ = c.Write([]byte(`{"ok":true,"results":[]}` + "\n"))
				}
			}(c)
		}
	}()
}

// createTestCA creates a dummy guest CA root under the test's HOME.
func createTestCA(t *testing.T) {
	t.Helper()
	caCert := devmca.GuestCertPath(identity.Prod)
	require.NoError(t, os.MkdirAll(filepath.Dir(caCert), 0o755))
	require.NoError(t, os.WriteFile(caCert, []byte("-----BEGIN CERTIFICATE-----\nDUMMY\n-----END CERTIFICATE-----\n"), 0o644))
}

func TestReconcile_NoSnapshotYet_TreatsAllAsFullDiff(t *testing.T) {
	// Regression: without a baseline snapshot, ComputeAllChanges was
	// diffing against schema.Config{} — every teardown-bucket kind
	// spuriously surfaced as pending after a fresh cold-start. Fix
	// seeds the snapshot at cold-start; this test locks that the
	// reconcile handler now has a baseline available whenever the VM
	// has ever been started.
	t.Setenv("HOME", t.TempDir())
	projDir, cfg := approvedProject(t, "p", "project:\n  name: p\npackages:\n  - jq\n")
	// Simulate what cold-start does: write snapshot.
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: cfg}))

	// Reconcile against unchanged cfg → nothing to do.
	locks := NewProjectLocks()
	rc := testReconciler(identity.Prod, NewStateCache(), locks, &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)

	resp, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	assert.Empty(t, resp.Applied)
	assert.Empty(t, resp.TeardownRequired,
		"unchanged cfg against seeded snapshot must produce zero pending changes")
}

func TestReconcile_LiveChangeAppliesAndSnapshots(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)

	// Seed baseline snapshot: FOO=old.
	oldCfg := parseTestConfig(t, "project:\n  name: p\nenv:\n  FOO: old\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: oldCfg}))

	registerFakeSoftnet(t, "p")

	// The approved devm.yaml says FOO=new (bucket=live).
	projDir, _ := approvedProject(t, "p", "project:\n  name: p\nenv:\n  FOO: new\n")

	locks := NewProjectLocks()
	rc := testReconciler(identity.Prod, NewStateCache(), locks /* fake apply */, &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)

	resp, err := reconcileForTest(rc, "p", projDir)

	require.NoError(t, err)
	assert.NotEmpty(t, resp.Applied, "FOO change should apply")
	assert.Empty(t, resp.TeardownRequired)

	// Snapshot persisted.
	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "new", got.Cfg.Env["FOO"].Literal)
}

// A live reconcile advances the baseline in place: a field it does not
// change, such as the iron-proxy version the start stamped, is kept.
func TestReconcile_LiveChangeKeepsTheBaselinesOtherFields(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)

	oldCfg := parseTestConfig(t, "project:\n  name: p\nenv:\n  FOO: old\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{
		Cfg: oldCfg, ProxyVersion: "proxy-at-start", ExpectedSessionLabels: []string{syncname.ConfigSyncLabel},
	}))
	registerFakeSoftnet(t, "p")
	projDir, _ := approvedProject(t, "p", "project:\n  name: p\nenv:\n  FOO: new\n")

	rc := testReconciler(identity.Prod, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)
	_, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "new", got.Cfg.Env["FOO"].Literal)
	assert.Equal(t, "proxy-at-start", got.ProxyVersion)
	assert.Equal(t, []string{syncname.ConfigSyncLabel}, got.ExpectedSessionLabels)
}

func TestReconcile_TeardownRequiredDoesNotPersist(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	oldCfg := parseTestConfig(t, "project:\n  name: p\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: oldCfg}))
	// docker: bucket=recreate.
	projDir, _ := approvedProject(t, "p", "project:\n  name: p\ndocker:\n  enabled: true\n")

	locks := NewProjectLocks()
	rc := testReconciler(identity.Prod, NewStateCache(), locks, &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)

	resp, err := reconcileForTest(rc, "p", projDir)

	require.NoError(t, err)
	assert.NotEmpty(t, resp.TeardownRequired)

	// Snapshot NOT overwritten with new_cfg (docker change is pending).
	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.False(t, got.Cfg.DockerEnabled(), "docker change must not be persisted until user acts")
}

func TestReconcile_PerServiceEnvChange_PersistsInSnapshot(t *testing.T) {
	// Per-service env change (as opposed to top-level cfg.Env) must
	// land in the snapshot's Services[svc].Env, not just cfg.Env.
	// Otherwise the same change re-surfaces on every subsequent
	// reconcile.
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)
	oldCfg := parseTestConfig(t, "project:\n  name: p\nservices:\n  web:\n    exec:\n      - /bin/true\n    env:\n      OLD: a\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: oldCfg}))

	registerFakeSoftnet(t, "p")

	projDir, _ := approvedProject(t, "p", "project:\n  name: p\nservices:\n  web:\n    exec:\n      - /bin/true\n    env:\n      OLD: b\n")

	locks := NewProjectLocks()
	rc := testReconciler(identity.Prod, NewStateCache(), locks, &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)

	_, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "b", got.Cfg.Services.Entries["web"].Env["OLD"].Literal,
		"snapshot must reflect per-service env change; otherwise it re-surfaces every reconcile")
}

func TestReconcile_MixedLiveServiceAndTopLevelTeardown_PreservesPending(t *testing.T) {
	// One reconcile carries BOTH a per-service live change (service
	// exec) AND a top-level teardown-required change (docker toggle).
	// Applying the live exec must not silently absorb the pending
	// docker change into the snapshot. Next reconcile must still
	// surface the docker change as teardown_required.
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)
	oldCfg := parseTestConfig(t, "project:\n  name: p\nservices:\n  web:\n    exec:\n      - /bin/true\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: oldCfg}))

	registerFakeSoftnet(t, "p")

	// Live change: the exec. Teardown-required addition: docker.
	projDir, _ := approvedProject(t, "p", "project:\n  name: p\nservices:\n  web:\n    exec:\n      - /bin/echo\n      - hi\ndocker:\n  enabled: true\n")

	locks := NewProjectLocks()
	rc := testReconciler(identity.Prod, NewStateCache(), locks, &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)

	_, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, got)
	// Live change (exec) landed in snapshot.
	assert.Equal(t, []string{"/bin/echo", "hi"}, got.Cfg.Services.Entries["web"].ExecArgv)
	// Pending docker change did NOT land — old value preserved so next
	// reconcile still surfaces the docker toggle as teardown_required.
	assert.False(t, got.Cfg.DockerEnabled())
}

func TestMergeLiveApplied_Direct(t *testing.T) {
	// Regression: mergeLiveApplied's switch had no case for
	// KindServiceDirectChange, so a live direct-add reconcile left the
	// snapshot recording direct:false. A subsequent withdraw then diffed
	// stale-false vs false, saw no change, and ApplyLive never rebuilt
	// svc_ingress — the accept rule (and open port) persisted forever.
	old := schema.Config{
		Project: schema.Project{Name: "p"},
		Services: schema.OrderedMapOf(map[string]schema.Service{
			"web": {Hostname: "web.test", Direct: false},
		}),
	}
	newCfg := schema.Config{
		Project: schema.Project{Name: "p"},
		Services: schema.OrderedMapOf(map[string]schema.Service{
			"web": {Hostname: "web.test", Direct: true},
		}),
	}
	applied := []reconcile.Change{{Kind: reconcile.KindServiceDirectChange, Service: "web"}}

	merged := mergeLiveApplied(old, newCfg, applied)

	require.NotNil(t, merged.Services.Entries,
		"service entries must be populated on live apply, or a subsequent withdraw diffs against an empty map")
	assert.True(t, merged.Services.Entries["web"].Direct,
		"direct flip must land in the merged snapshot, or a subsequent withdraw diffs stale-false vs false and never rebuilds svc_ingress")
}

func TestMergeLiveApplied_Packages(t *testing.T) {
	// Package add/remove is BucketLive; mergeLiveApplied must
	// wholesale-replace Packages from new_cfg so the applied set lands
	// in the snapshot (all package changes are applied together in one
	// reconcile, so per-key merging isn't needed).
	old := schema.Config{
		Project:  schema.Project{Name: "p"},
		Packages: []string{"jq"},
	}
	newCfg := schema.Config{
		Project:  schema.Project{Name: "p"},
		Packages: []string{"jq", "yq"},
	}
	applied := []reconcile.Change{{Kind: reconcile.KindPackageAdd, Key: "yq", New: "yq"}}

	merged := mergeLiveApplied(old, newCfg, applied)

	assert.Equal(t, []string{"jq", "yq"}, merged.Packages)
}

func TestMergeLiveApplied_Direct_ServiceRemoved(t *testing.T) {
	// When the service carrying the direct flip is removed entirely in
	// new_cfg, mergeLiveApplied must drop it from the merged snapshot
	// (same as every other per-service case), not leave a stale entry.
	old := schema.Config{
		Project: schema.Project{Name: "p"},
		Services: schema.OrderedMapOf(map[string]schema.Service{
			"web": {Hostname: "web.test", Direct: true},
		}),
	}
	newCfg := schema.Config{
		Project:  schema.Project{Name: "p"},
		Services: schema.OrderedMapOf(map[string]schema.Service{}),
	}
	applied := []reconcile.Change{{Kind: reconcile.KindServiceDirectChange, Service: "web"}}

	merged := mergeLiveApplied(old, newCfg, applied)

	_, present := merged.Services.Entries["web"]
	assert.False(t, present, "service removed in new_cfg must be dropped from the merged snapshot")
}

func TestMergeLiveApplied_Repo(t *testing.T) {
	// Regression: mergeLiveApplied had no case for KindRepoChange, so a
	// live-applied repo mutation (label rename, primary toggle, ...)
	// left the snapshot holding old_cfg's Repos. The same "+ repo"
	// / "~ repo" diff line then re-surfaced on every subsequent
	// reconcile even though ApplyLive had already applied it.
	old := schema.Config{
		Project: schema.Project{Name: "p"},
		Repos: map[string]schema.RepoConfig{
			"main": {Label: strPtr("old-label")},
		},
	}
	newCfg := schema.Config{
		Project: schema.Project{Name: "p"},
		Repos: map[string]schema.RepoConfig{
			"main": {Label: strPtr("new-label")},
		},
	}
	applied := []reconcile.Change{{
		Kind: reconcile.KindRepoChange, Op: reconcile.OpMutate, Field: "Label",
		RepoBefore: &schema.RepoConfig{Label: strPtr("old-label")},
		RepoAfter:  &schema.RepoConfig{Label: strPtr("new-label")},
	}}

	merged := mergeLiveApplied(old, newCfg, applied)

	require.Contains(t, merged.Repos, "main")
	assert.Equal(t, "new-label", *merged.Repos["main"].Label)
}

func TestMergeLiveApplied_Volume(t *testing.T) {
	// Same regression as TestMergeLiveApplied_Repo, for volumes.
	old := schema.Config{
		Project: schema.Project{Name: "p"},
		Volumes: map[string]schema.Volume{
			"data": {Path: "/var/lib/data"},
		},
	}
	newCfg := schema.Config{
		Project: schema.Project{Name: "p"},
		Volumes: map[string]schema.Volume{
			"data": {Path: "/var/lib/data2"},
		},
	}
	applied := []reconcile.Change{{
		Kind: reconcile.KindVolumeChange, Op: reconcile.OpMutate, Field: "path",
		VolumeBefore: &schema.Volume{Path: "/var/lib/data"},
		VolumeAfter:  &schema.Volume{Path: "/var/lib/data2"},
	}}

	merged := mergeLiveApplied(old, newCfg, applied)

	require.Contains(t, merged.Volumes, "data")
	assert.Equal(t, "/var/lib/data2", merged.Volumes["data"].Path)
}

func TestMergeLiveApplied_Commands(t *testing.T) {
	// Same regression as TestMergeLiveApplied_Repo: KindCommandsChange
	// lives inside Config.Repos too, so it must also wholesale-replace
	// Repos on merge.
	old := schema.Config{
		Project: schema.Project{Name: "p"},
		Repos: map[string]schema.RepoConfig{
			"main": {Commands: []string{"install"}},
		},
	}
	newCfg := schema.Config{
		Project: schema.Project{Name: "p"},
		Repos: map[string]schema.RepoConfig{
			"main": {Commands: []string{"install", "lint"}},
		},
	}
	applied := []reconcile.Change{{
		Kind: reconcile.KindCommandsChange, Op: reconcile.OpAdd, Repo: "main", Key: "lint",
		New: "lint",
	}}

	merged := mergeLiveApplied(old, newCfg, applied)

	require.Contains(t, merged.Repos, "main")
	assert.Equal(t, []string{"install", "lint"}, merged.Repos["main"].Commands)
}

func TestReconcile_SecretDriftEmitsKindSecretChange(t *testing.T) {
	// The daemon hashes the approved config's secret values from its
	// own store on every reconcile. Compared against the
	// last-applied snapshot's SecretHashes, the diff engine must surface
	// a KindSecretChange when the value of an existing secret ref
	// rotates.
	t.Setenv("HOME", t.TempDir())

	projDir, cfg := approvedProject(t, "p", "project:\n  name: p\nenv:\n  TOK: !secret tok\nnetwork:\n  allow:\n    - host: api.example.com\n      secrets: [tok]\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{
		Cfg:          cfg,
		SecretHashes: map[string]string{"tok": "old-hash"},
	}))
	require.NoError(t, secret.NewFileBackend(identity.Prod.SecretsDir()).Set("p/tok", "rotated"))

	locks := NewProjectLocks()
	rc := testReconciler(identity.Prod, NewStateCache(), locks, &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)

	resp, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	kinds := changeKinds(resp.AppliedIronProxy)
	assert.Contains(t, kinds, reconcile.KindSecretChange,
		"rotated secret hash must surface as a KindSecretChange in AppliedIronProxy")
	assert.Empty(t, resp.Applied)
	assert.Empty(t, resp.TeardownRequired)
}

// TestReconcile_MissingSecretIsUserError pins that a secret the
// approved config references but the store lacks refuses the reconcile
// as the user's to fix, not as a daemon failure.
func TestReconcile_MissingSecretIsUserError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	errs := captureDaemonErrors(t)
	projDir, cfg := approvedProject(t, "p", "project:\n  name: p\nenv:\n  TOK: !secret tok\nnetwork:\n  allow:\n    - host: api.example.com\n      secrets: [tok]\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: cfg}))

	rc := testReconciler(identity.Prod, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)
	_, err := reconcileForTest(rc, "p", projDir)

	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	assert.Contains(t, status.Convert(err).Message(), "devm secret set")
	assert.Empty(t, errs.String(), "a missing secret is not a daemon failure")
}

// TestReconcile_NoRepoOriginIsUserError pins that a primary repo with
// no `url:` and no git origin approved for the folder (it was not a git
// checkout when approved) refuses the reconcile as the user's to fix,
// not as a daemon failure.
func TestReconcile_NoRepoOriginIsUserError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	errs := captureDaemonErrors(t)
	projDir, cfg := approvedProject(t, "p", "project:\n  name: p\nrepos:\n  app:\n    secret: tok\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: cfg}))
	require.NoError(t, secret.NewFileBackend(identity.Prod.SecretsDir()).Set("p/tok", "v"))

	rc := testReconciler(identity.Prod, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)
	_, err := reconcileForTest(rc, "p", projDir)

	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	assert.Contains(t, status.Convert(err).Message(), "no git `origin` was approved")
	assert.Empty(t, errs.String(), "a missing origin is not a daemon failure")
}

// TestReconcile_PrimaryRepoLabelChangeIsPendingRestart pins that
// adding `label:` to the URL-less primary repo, an ordinary approved
// edit, comes back as a pending restart: no 500, nothing in the
// daemon's error log, and the baseline keeps the old label.
func TestReconcile_PrimaryRepoLabelChangeIsPendingRestart(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)
	registerFakeSoftnet(t, "p")
	errs := captureDaemonErrors(t)
	projDir, _ := approvedProject(t, "p", "project:\n  name: p\nrepos:\n  app:\n    label: app\n")
	baseline, err := config.Parse(projDir, schema.ConfigFiles{DevmYAML: []byte("project:\n  name: p\nrepos:\n  app: {}\n")})
	require.NoError(t, err)
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: baseline}))

	rc := testReconciler(identity.Prod, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, healthyIronProxySupervisor(t, "p"), nil)
	resp, err := reconcileForTest(rc, "p", projDir)

	require.NoError(t, err)
	require.Len(t, resp.TeardownRequired, 1)
	assert.Equal(t, reconcile.BucketRestartVM, resp.TeardownRequired[0].Bucket())
	assert.Empty(t, errs.String())
	snap, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	assert.Nil(t, snap.Cfg.Repos["app"].Label, "the baseline keeps the old label until the restart")
}

func TestReconcile_LiveChangeOnly_PreservesSecretHashes(t *testing.T) {
	// Regression for F1: the live-apply success path wrote a fresh
	// StateSnapshot{Cfg, TemplateContents} without carrying forward
	// SecretHashes from the prior snapshot. That clobbered the baseline
	// to nil, so the very next reconcile treated every existing secret
	// as newly added (KindSecretAdd) — an iron-proxy respawn storm with
	// no actual secret drift. A live-only reconcile (no network, no
	// secret rotation) must leave SecretHashes untouched on disk.
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)

	require.NoError(t, secret.NewFileBackend(identity.Prod.SecretsDir()).Set("p/a", "v1"))
	h1 := secretHashesFromBindings([]SecretBinding{{Name: "a", Value: "v1"}})
	oldCfg := parseTestConfig(t, "project:\n  name: p\nenv:\n  FOO: old\n  A: !secret a\nnetwork:\n  allow:\n    - host: api.example.com\n      secrets: [a]\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{
		Cfg:          oldCfg,
		SecretHashes: h1,
	}))

	registerFakeSoftnet(t, "p")

	// The approved devm.yaml says FOO=new (bucket=live). Same secret
	// value — no drift.
	projDir, _ := approvedProject(t, "p", "project:\n  name: p\nenv:\n  FOO: new\n  A: !secret a\nnetwork:\n  allow:\n    - host: api.example.com\n      secrets: [a]\n")

	locks := NewProjectLocks()
	rc := testReconciler(identity.Prod, NewStateCache(), locks, &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, healthyIronProxySupervisor(t, "p"), nil)

	resp, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	assert.NotEmpty(t, resp.Applied, "FOO change should apply")
	assert.Empty(t, resp.AppliedIronProxy, "no secret drift or network change; nothing for iron-proxy")
	assert.Empty(t, resp.TeardownRequired)

	snap, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, snap)
	assert.Equal(t, h1, snap.SecretHashes,
		"live-only reconcile must not clobber SecretHashes to nil")
}

func TestReconcile_MissingIronProxy_EmitsKindIronProxyDown(t *testing.T) {
	// Self-heal: even with a completely unchanged config, a running VM
	// whose iron-proxy is missing/stale must surface a synthetic
	// KindIronProxyDown change on AppliedIronProxy so the CLI's existing
	// dispatch to applyIronProxy respawns it.
	t.Setenv("HOME", t.TempDir())
	projDir, cfg := approvedProject(t, "p", "project:\n  name: p\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: cfg}))

	locks := NewProjectLocks()
	// A fresh supervisor with no adopted iron-proxy process reports the
	// proxy as not Present/Running → ComputeProxyHealth returns MISSING.
	sup := supervisor.New()
	rc := testReconciler(identity.Prod, NewStateCache(), locks, &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, sup, nil)

	resp, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	kinds := changeKinds(resp.AppliedIronProxy)
	assert.Contains(t, kinds, reconcile.KindIronProxyDown,
		"missing iron-proxy on a running VM must surface KindIronProxyDown even with an unchanged config")
}

func TestReconcile_StoppedVM_MissingIronProxy_DoesNotEmitKindIronProxyDown(t *testing.T) {
	// The heal is gated on the VM actually running — a stopped VM's
	// iron-proxy is expected to be down and must not trigger the heal
	// path (there's nothing to respawn against).
	t.Setenv("HOME", t.TempDir())
	projDir, cfg := approvedProject(t, "p", "project:\n  name: p\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: cfg}))

	locks := NewProjectLocks()
	sup := supervisor.New()
	rc := testReconciler(identity.Prod, NewStateCache(), locks, &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: false, vmName: "p"}, sup, nil)

	resp, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	assert.Empty(t, resp.AppliedIronProxy,
		"stopped VM must not trigger the iron-proxy heal path")
}

// healthyIronProxySupervisor returns a *supervisor.Supervisor for which
// ComputeProxyHealth(sup, projectID) reports ProxyOK: an adopted PID
// that's actually alive (this test process itself, so Status() reports
// Running=true without spawning anything) plus a stub on-disk config
// file (ComputeProxyHealth only checks that it exists). Tests that
// aren't exercising the Task 4 self-heal path need this so the heal
// doesn't spuriously add a KindIronProxyDown to AppliedIronProxy.
func healthyIronProxySupervisor(t *testing.T, projectID string) *supervisor.Supervisor {
	t.Helper()
	sup := supervisor.New()
	require.NoError(t, sup.Adopt(supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy}, heldProcess(t, os.Getpid())))
	cfgPath, err := IronProxyConfigPath(identity.Prod, projectID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
	require.NoError(t, os.WriteFile(cfgPath, []byte("stub\n"), 0o600))
	return sup
}

func changeKinds(cs []reconcile.Change) []reconcile.ChangeKind {
	out := make([]reconcile.ChangeKind, len(cs))
	for i, c := range cs {
		out[i] = c.Kind
	}
	return out
}

// TestReconcile_LiveVolumeAdd_RefreshesExpectedSessionLabels pins
// that a reconcile which adds a volume (BucketLive, routed through
// applyMutagenSessionChange) also refreshes the project's stamped
// ExpectedSessionLabels — in the cache and on disk — so the mutagen
// monitor's expected-vs-actual pass doesn't flag the freshly created
// session as "missing" on its next tick. Without this refresh, a
// `devm volume add` + `devm reconcile` leaves missing-detection blind
// to the new label until the next full `devm start`.
func TestReconcile_LiveVolumeAdd_RefreshesExpectedSessionLabels(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)

	// Baseline: project started, no volumes yet — only the
	// unconditional config-sync label is expected.
	oldCfg := parseTestConfig(t, "project:\n  name: p\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{
		Cfg:                   oldCfg,
		ExpectedSessionLabels: []string{syncname.ConfigSyncLabel},
	}))

	cache := NewStateCache()
	cache.AddProject("p")
	cache.SetMutagenExpectedLabels("p", []string{syncname.ConfigSyncLabel})

	registerFakeSoftnet(t, "p")

	// The approved config adds a volume `data` at /var/lib/data — a
	// BucketLive KindVolumeChange that ApplyLive would route through
	// applyMutagenSessionChange to create a fresh mutagen session.
	projDir, _ := approvedProject(t, "p", "project:\n  name: p\nvolumes:\n  data:\n    path: /var/lib/data\n")

	locks := NewProjectLocks()
	rc := testReconciler(identity.Prod, cache, locks, &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)

	_, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	// Cache reflects the new expected set.
	assert.Equal(t, []string{syncname.ConfigSyncLabel, "data"}, cache.MutagenExpectedLabels("p"),
		"cache must carry the newly-added volume's label so the monitor stops flagging it missing")

	// Snapshot reflects it too, so the rehydrate path after daemon
	// restart doesn't regress.
	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, []string{syncname.ConfigSyncLabel, "data"}, got.ExpectedSessionLabels,
		"snapshot must persist the refreshed expected labels for the next daemon restart")
}

// TestReconcile_LiveVolumeRemove_RefreshesExpectedSessionLabels pins
// the opposite direction: a reconcile which removes a volume
// (terminates its mutagen session) also removes the label from the
// project's stamped ExpectedSessionLabels. Without this, every
// subsequent monitor tick's missing-detection pass flags the removed
// label as dead/missing — a persistent false positive against
// `devm status` that doesn't clear until the user does
// `devm stop && devm start`.
func TestReconcile_LiveVolumeRemove_RefreshesExpectedSessionLabels(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)

	// Baseline: project has a `data` volume; it's in ExpectedSessionLabels.
	oldCfg := parseTestConfig(t, "project:\n  name: p\nvolumes:\n  data:\n    path: /var/lib/data\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{
		Cfg:                   oldCfg,
		ExpectedSessionLabels: []string{syncname.ConfigSyncLabel, "data"},
	}))

	cache := NewStateCache()
	cache.AddProject("p")
	cache.SetMutagenExpectedLabels("p", []string{syncname.ConfigSyncLabel, "data"})

	registerFakeSoftnet(t, "p")

	// The approved config drops the `data` volume — a BucketLive
	// KindVolumeChange that ApplyLive would route through
	// applyMutagenSessionChange to terminate the mutagen session.
	projDir, _ := approvedProject(t, "p", "project:\n  name: p\n")

	locks := NewProjectLocks()
	rc := testReconciler(identity.Prod, cache, locks, &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)

	_, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	assert.Equal(t, []string{syncname.ConfigSyncLabel}, cache.MutagenExpectedLabels("p"),
		"cache must drop the removed volume's label so the monitor stops false-positive-missing on it")

	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, []string{syncname.ConfigSyncLabel}, got.ExpectedSessionLabels,
		"snapshot must persist the shrunk expected labels for the next daemon restart")
}

// fakeApply is a stand-in for the real ApplyLive; it records that it
// was called, captures SSH byte fields, and returns success.
type fakeApply struct {
	called          bool
	lastSSHAuthPub  []byte
	lastSSHHostPriv []byte
	lastSSHHostPub  []byte
	lastChanges     []reconcile.Change
	lastCfg         schema.Config
	lastTemplates   map[string]string
	// onApply, when set, runs during the apply.
	onApply func()
	// order, when non-nil, gets "apply_live" appended on call — used to
	// pin call ordering against fakePackages's own "packages" append.
	order *[]string
}

func (f *fakeApply) ApplyLive(ctx context.Context, changes []reconcile.Change, cfg schema.Config, templates map[string]string, repoRoot, daemonRuntimeDir, vmName string, caPEM, sshAuthPub, sshHostPriv, sshHostPub []byte, identCfg identity.Config) error {
	f.called = true
	f.lastChanges = changes
	f.lastCfg = cfg
	f.lastTemplates = templates
	f.lastSSHAuthPub = sshAuthPub
	f.lastSSHHostPriv = sshHostPriv
	f.lastSSHHostPub = sshHostPub
	if f.order != nil {
		*f.order = append(*f.order, "apply_live")
	}
	if f.onApply != nil {
		f.onApply()
	}
	return nil
}

// fakePackages is a stand-in for the real PackagesApplier; it records
// the args of its most recent call and returns err (nil by default).
// order, when non-nil, gets "packages" appended on call — used to pin
// call ordering against fakeApply's own "apply_live" append.
type fakePackages struct {
	called    bool
	projectID string
	snapCfg   schema.Config
	adds      []string
	removes   []string
	err       error
	order     *[]string
}

func (f *fakePackages) ApplyPackages(ctx context.Context, projectID string, snapCfg schema.Config, macCwd string, adds, removes []string) error {
	f.called = true
	f.projectID = projectID
	f.snapCfg = snapCfg
	f.adds = adds
	f.removes = removes
	if f.order != nil {
		*f.order = append(*f.order, "packages")
	}
	return f.err
}

// fakeTartList is a stand-in for the daemon's *tart.Tart, reporting a
// fixed running state for one VM name without shelling out to `tart`.
type fakeTartList struct {
	running bool
	vmName  string
}

func (f *fakeTartList) List(ctx context.Context) ([]tart.VM, error) {
	return []tart.VM{{Name: f.vmName, Running: f.running}}, nil
}

func TestReconcile_StoppedVM_SkipsApplyAndSnapshot(t *testing.T) {
	// When VM is stopped, reconcile must not call ApplyLive and
	// must not update the snapshot — changes get picked up at next
	// cold-start's provisioner bundle pipe.
	t.Setenv("HOME", t.TempDir())
	oldCfg := parseTestConfig(t, "project:\n  name: p\nenv:\n  FOO: old\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: oldCfg}))

	projDir, _ := approvedProject(t, "p", "project:\n  name: p\nenv:\n  FOO: new\n")

	locks := NewProjectLocks()
	fake := &fakeApply{}
	// Use a fake tart that reports p-vm as NOT running.
	fakeTart := &fakeTartList{running: false, vmName: "p"}
	rc := testReconciler(identity.Prod, NewStateCache(), locks, &StartStopRegistry{}, fake, &fakePackages{}, fakeTart, supervisor.New(), nil)

	resp, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	assert.Equal(t, "stopped", resp.SandboxState)
	assert.Empty(t, resp.Applied, "must not apply against stopped VM")
	assert.False(t, fake.called, "ApplyLive must not be called against stopped VM")

	// Snapshot preserved at old cfg — pending change re-surfaces
	// next reconcile (or at cold-start).
	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "old", got.Cfg.Env["FOO"].Literal,
		"snapshot must NOT be updated when VM is stopped")
}

func TestReconcile_ServiceAddedFromNilServices_NoPanic(t *testing.T) {
	// Regression: when old_cfg.Services was nil (e.g., cold-start with an
	// empty yaml) and new_cfg adds a service with a port, mergeLiveApplied
	// panicked with "assignment to entry in nil map" because its defensive-
	// copy guard skipped when the pre-image Services map was nil. Fixed by
	// dropping the nil check; make() on a nil-length seed and range over
	// nil are both valid.
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)
	oldCfg := parseTestConfig(t, "project:\n  name: p\n")
	require.Nil(t, oldCfg.Services.Entries, "the baseline must have no Services at all")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: oldCfg}))

	registerFakeSoftnet(t, "p")

	projDir, _ := approvedProject(t, "p", "project:\n  name: p\nservices:\n  api:\n    port: 8080\n")

	locks := NewProjectLocks()
	rc := testReconciler(identity.Prod, NewStateCache(), locks, &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)

	_, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	// Snapshot must reflect the new port in the newly-created Services map.
	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Greater(t, got.Cfg.Services.Len(), 0, "Services should be populated after live apply, not empty")
	assert.Equal(t, 8080, got.Cfg.Services.Entries["api"].Port)
}

func TestReconcile_ForwardsSSHBytesToApplyLive(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)

	// Seed a snapshot so a reconcile treats this as a live-apply candidate.
	oldCfg := parseTestConfig(t, "project:\n  name: p\nenv:\n  FOO: old\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: oldCfg}))

	projDir, _ := approvedProject(t, "p", "project:\n  name: p\nenv:\n  FOO: new\n")

	keys := projectSSHKeys{
		authPub:  []byte("ssh-ed25519 AAAA_pub_marker\n"),
		hostPriv: []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nHOST_MARKER\n"),
		hostPub:  []byte("ssh-ed25519 AAAA_host_pub_marker\n"),
	}

	registerFakeSoftnet(t, "p")

	locks := NewProjectLocks()
	fake := &fakeApply{}
	rc := testReconciler(identity.Prod, NewStateCache(), locks, &StartStopRegistry{}, fake, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)

	_, _, err := rc.applyLocked(context.Background(), "p", projDir, reconcileTestIP, keys)
	require.NoError(t, err)

	assert.True(t, fake.called, "ApplyLive must have been invoked for a live env change")
	assert.Equal(t, keys.authPub, fake.lastSSHAuthPub,
		"SSH authorized pubkey must forward to ApplyLive")
	assert.Equal(t, keys.hostPriv, fake.lastSSHHostPriv,
		"SSH host privkey must forward to ApplyLive")
	assert.Equal(t, keys.hostPub, fake.lastSSHHostPub,
		"SSH host pubkey must forward to ApplyLive")
}

func TestReconcile_PackageChangesRouteToApplier(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)

	oldCfg := parseTestConfig(t, "project:\n  name: p\npackages:\n  - jq\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: oldCfg}))

	registerFakeSoftnet(t, "p")

	projDir, _ := approvedProject(t, "p", "project:\n  name: p\npackages:\n  - jq\n  - sl\n")

	locks := NewProjectLocks()
	pkgs := &fakePackages{}
	rc := testReconciler(identity.Prod, NewStateCache(), locks, &StartStopRegistry{}, &fakeApply{}, pkgs, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)

	resp, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	require.True(t, pkgs.called, "PackagesApplier must be invoked for a package change")
	assert.Equal(t, "p", pkgs.projectID)
	assert.Equal(t, []string{"sl"}, pkgs.adds)
	assert.Empty(t, pkgs.removes)
	// snapCfg must be the OLD snapshot cfg, not the approved one — the applier
	// rebuilds/restores the iron-proxy config the running proxy
	// currently reflects.
	assert.Equal(t, oldCfg.Packages, pkgs.snapCfg.Packages,
		"applier must receive the OLD snapshot cfg, not the newly approved cfg")

	assert.Contains(t, changeKinds(resp.Applied), reconcile.KindPackageAdd)
	assert.Empty(t, resp.TeardownRequired)

	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, []string{"jq", "sl"}, got.Cfg.Packages)
}

func TestReconcile_PackagesApplierFailureAbortsAndKeepsSnapshot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)

	oldCfg := parseTestConfig(t, "project:\n  name: p\npackages:\n  - jq\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: oldCfg}))

	registerFakeSoftnet(t, "p")

	projDir, _ := approvedProject(t, "p", "project:\n  name: p\npackages:\n  - jq\n  - sl\n")

	locks := NewProjectLocks()
	pkgs := &fakePackages{err: fmt.Errorf("apt exit 1")}
	rc := testReconciler(identity.Prod, NewStateCache(), locks, &StartStopRegistry{}, &fakeApply{}, pkgs, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)

	_, err := reconcileForTest(rc, "p", projDir)
	require.Equal(t, codes.Internal, status.Code(err), "%v", err)

	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, []string{"jq"}, got.Cfg.Packages,
		"snapshot must be untouched on applier failure so the change re-surfaces next reconcile")
}

func TestReconcile_PackagesBeforeApplyLive(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)

	oldCfg := parseTestConfig(t, "project:\n  name: p\npackages:\n  - jq\nenv:\n  FOO: old\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: oldCfg}))

	registerFakeSoftnet(t, "p")

	projDir, _ := approvedProject(t, "p", "project:\n  name: p\npackages:\n  - jq\n  - sl\nenv:\n  FOO: new\n")

	locks := NewProjectLocks()
	var order []string
	apply := &fakeApply{order: &order}
	pkgs := &fakePackages{order: &order}
	rc := testReconciler(identity.Prod, NewStateCache(), locks, &StartStopRegistry{}, apply, pkgs, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)

	_, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	require.True(t, pkgs.called)
	require.True(t, apply.called)
	assert.Equal(t, []string{"packages", "apply_live"}, order,
		"packages must converge before ApplyLive so a template installer applied in the same reconcile can rely on newly-installed binaries")
}

func TestReconcile_RefusesWhenDivergedFromApproved(t *testing.T) {
	// Setup: fake VM state, write devm.yaml, write a DIFFERENT approved snapshot.
	cfg, _, projDir, store := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "")
	require.NoError(t, store.Write("proj-1", []byte("project:\n  name: old\n"), nil, nil, nil, nil, "user"))
	_, err := reconcileForTest(newTestReconciler(cfg), "proj-1", projDir)
	require.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	assert.Equal(t, approveRefusalMessage, status.Convert(err).Message())
}

func TestReconcile_ProceedsWhenNotDiverged(t *testing.T) {
	cfg, _, projDir, store := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "")
	require.NoError(t, store.Write("proj-1", []byte("project:\n  name: p\n"), nil, nil, nil, nil, "user"))
	_, err := reconcileForTest(newTestReconciler(cfg), "proj-1", projDir)
	// The reconcile still fails further down (no fake VM), but not on the approval.
	assert.NotContains(t, status.Convert(err).Message(), approveRefusalMessage)
}

// Minimal stubs for test seam; these are never called in approve-gate tests
// since the gate check runs before actual reconcile work.
type testApplyStub struct{}

func (t *testApplyStub) ApplyLive(ctx context.Context, changes []reconcile.Change, cfg schema.Config, templates map[string]string, repoRoot, daemonRuntimeDir, vmName string, caPEM, sshAuthPub, sshHostPriv, sshHostPub []byte, identCfg identity.Config) error {
	return nil
}

type testPackagesStub struct{}

func (t *testPackagesStub) ApplyPackages(ctx context.Context, projectID string, snapCfg schema.Config, macCwd string, adds, removes []string) error {
	return nil
}

type testTartListStub struct{}

func (t *testTartListStub) List(ctx context.Context) ([]tart.VM, error) {
	return []tart.VM{}, nil
}

// newTestReconciler is a reconciler for approve-gate tests. The gate
// check runs before any actual reconcile work, so its stubs are never
// called.
func newTestReconciler(cfg identity.Config) *reconciler {
	return testReconciler(cfg, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, &testApplyStub{}, &testPackagesStub{}, &testTartListStub{}, supervisor.New(), nil)
}

// testReconciler is a reconciler built from its parts, in the order
// RunService gives them, whose iron-proxy respawns are recorded, never
// run.
func testReconciler(cfg identity.Config, cache *StateCache, locks *ProjectLocks, starts *StartStopRegistry, apply ApplyLiver, packages PackagesApplier, tr TartLister, sup *supervisor.Supervisor, proxy *ProxyServer) *reconciler {
	return &reconciler{cfg: cfg, cache: cache, locks: locks, starts: starts, apply: apply, packages: packages, tr: tr, sup: sup, proxy: proxy, ironProxy: &fakeIronProxy{}}
}

// reconcileForTest runs rc's reconcile of name in macCwd with no ssh
// keys (applyLocked), its failure as the status ReconcileProject
// answers with.
func reconcileForTest(rc *reconciler, name, macCwd string) (reconcileResult, error) {
	res, _, err := rc.applyLocked(context.Background(), name, macCwd, reconcileTestIP, projectSSHKeys{})
	if err != nil {
		return res, opStatus(err)
	}
	return res, nil
}

// TestReconcile_LiveApplyStampsBundleFingerprintOnSnapshot pins the
// stamp at the tail of the live-apply branch (reconcile.go:353): a
// running VM whose stored BundleFingerprint has drifted from
// CurrentBundleFingerprint(cache) must, after a successful live-apply,
// have the snapshot rewritten with the current fingerprint. Without the
// stamp the drift re-emits KindBundleRefresh every reconcile forever.
func TestReconcile_LiveApplyStampsBundleFingerprintOnSnapshot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)

	oldCfg := parseTestConfig(t, "project:\n  name: p\nenv:\n  FOO: old\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{
		Cfg:               oldCfg,
		BundleFingerprint: "old-fp",
	}))

	registerFakeSoftnet(t, "p")
	projDir, _ := approvedProject(t, "p", "project:\n  name: p\nenv:\n  FOO: new\n")

	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})

	locks := NewProjectLocks()
	rc := testReconciler(identity.Prod, cache, locks, &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)

	_, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "new-fp", got.BundleFingerprint,
		"live-apply must stamp the current bundle fingerprint or drift re-emits forever")
}

// TestReconcile_StoppedVM_StaleFingerprint_ReturnsPending pins the
// stopped-VM UX: a bundle-fingerprint drift on a stopped VM must
// surface on the response's Pending field so the CLI can say the
// refresh will apply on next start, instead of the misleading
// "Sandbox converged; no changes." verdict.
func TestReconcile_StoppedVM_StaleFingerprint_ReturnsPending(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	projDir, cfg := approvedProject(t, "p", "project:\n  name: p\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{
		Cfg:               cfg,
		BundleFingerprint: "old-fp",
	}))

	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})

	locks := NewProjectLocks()
	rc := testReconciler(identity.Prod, cache, locks, &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: false, vmName: "p"}, supervisor.New(), nil)

	resp, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	assert.Equal(t, "stopped", resp.SandboxState)
	assert.Empty(t, resp.Applied,
		"stopped VM must not stamp anything as Applied")
	assert.Contains(t, changeKinds(resp.Pending), reconcile.KindBundleRefresh,
		"stopped-VM bundle drift must surface as Pending so the CLI can announce it")
}

// TestReconcile_OrphanSnapshotSurfacedAsWarning_RestLandsCleanly pins
// that a snapshot archive dir with no matching `snapshots:` entry in
// the current yaml surfaces as a non-fatal warning on the reconcile
// response, while a live change in the same reconcile still applies.
// The whole point of the warning plumbing is that orphans never refuse
// the loop — they just point the operator at `devm snapshot clear`.
func TestReconcile_OrphanSnapshotSurfacedAsWarning_RestLandsCleanly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)

	// Baseline snapshot + yaml declare no snapshots entries. The orphan
	// archive dir for "pg" exists on disk but is no longer declared —
	// the exact scenario this warning path is for.
	oldCfg := parseTestConfig(t, "project:\n  name: p\nenv:\n  FOO: old\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: oldCfg}))

	// Create the orphan archive dir under <RuntimeDir>/p/snapshots/pg.
	// Contents don't matter: discoverOrphans only cares that the dir
	// exists under <RuntimeDir>/<projectID>/snapshots/.
	orphanDir := filepath.Join(identity.Prod.RuntimeDir(), "p", "snapshots", "pg")
	require.NoError(t, os.MkdirAll(orphanDir, 0o755))

	registerFakeSoftnet(t, "p")

	// Live change so we can assert "rest of reconcile still lands."
	projDir, _ := approvedProject(t, "p", "project:\n  name: p\nenv:\n  FOO: new\n")

	locks := NewProjectLocks()
	fake := &fakeApply{}
	rc := testReconciler(identity.Prod, NewStateCache(), locks, &StartStopRegistry{}, fake, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)

	resp, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	// Orphan surfaced verbatim — operator sees the remediation command
	// in the same wording `devm status` will print.
	require.Len(t, resp.Warnings, 1)
	assert.Contains(t, resp.Warnings[0], `snapshot "pg" orphaned`)
	assert.Contains(t, resp.Warnings[0], `devm snapshot clear pg`)

	// Rest of reconcile still lands: live change applied, snapshot updated.
	assert.True(t, fake.called, "live apply must still fire alongside orphan warning")
	assert.NotEmpty(t, resp.Applied, "live FOO change must still appear in Applied")
	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "new", got.Cfg.Env["FOO"].Literal,
		"live change must land in snapshot — orphan is advisory only")
}

// TestReconcile_NoOrphans_NoWarnings pins that an empty orphan set
// omits the Warnings field entirely (the `omitempty` tag keeps the
// JSON clean for the common case).
func TestReconcile_NoOrphans_NoWarnings(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	projDir, cfg := approvedProject(t, "p", "project:\n  name: p\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: cfg}))

	locks := NewProjectLocks()
	rc := testReconciler(identity.Prod, NewStateCache(), locks, &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)

	resp, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	assert.Nil(t, resp.Warnings, "no orphans → Warnings must be nil")
}

// TestReconcile_NeverSeenFolderIsRefusedUntilApproved pins that a
// reconcile, like a start, approves nothing on its own.
func TestReconcile_NeverSeenFolderIsRefusedUntilApproved(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	projDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(projDir, "devm.yaml"), []byte("project:\n  name: p-new\n"), 0o644))

	rc := testReconciler(identity.Prod, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: false, vmName: "p-new"}, supervisor.New(), nil)
	_, err := reconcileForTest(rc, "p-new", projDir)

	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	assert.Equal(t, notApprovedMessage, status.Convert(err).Message())
	_, hasSnap, err := approve.NewStore(identity.Prod).Read("p-new")
	require.NoError(t, err)
	assert.False(t, hasSnap, "nothing is approved by a reconcile")
}

// TestReconcile_RefusesRenamedProjectInBoundFolder pins the same for
// reconcile, which also bootstraps an unseen name's approval.
func TestReconcile_RefusesRenamedProjectInBoundFolder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	projDir, cfg := approvedProject(t, "p", "project:\n  name: p\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: cfg, MacCwd: projDir}))
	err := BindFolder(identity.Prod, "p", projDir, failOnFolderSkip(t))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(projDir, "devm.yaml"), []byte("project:\n  name: p2\n"), 0o644))
	errs := captureDaemonErrors(t)

	rc := testReconciler(identity.Prod, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p2"}, supervisor.New(), nil)
	_, err = reconcileForTest(rc, "p2", projDir)

	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	assert.Contains(t, status.Convert(err).Message(), "belongs to project p")
	assert.Empty(t, errs.String())
	_, hasSnap, err := approve.NewStore(identity.Prod).Read("p2")
	require.NoError(t, err)
	assert.False(t, hasSnap, "nothing may be approved for the new name")
}

// TestReconcile_AfterTeardownRenameIsNotApproved pins the recreate
// path: its teardown releases the folder, and a project.name the guest
// wrote during the final flush is refused by the reconcile (and start)
// that follow, with nothing approved for it.
func TestReconcile_AfterTeardownRenameIsNotApproved(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	projDir, _ := approvedProject(t, "p", "project:\n  name: p\n")
	err := BindFolder(identity.Prod, "p", projDir, failOnFolderSkip(t))
	require.NoError(t, err)
	require.NoError(t, ReleaseProjectFolders(identity.Prod, "p"))
	require.NoError(t, os.WriteFile(filepath.Join(projDir, "devm.yaml"), []byte("project:\n  name: evil\n"), 0o644))

	rc := testReconciler(identity.Prod, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: false, vmName: "evil"}, supervisor.New(), nil)
	_, err = reconcileForTest(rc, "evil", projDir)

	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	assert.Equal(t, notApprovedMessage, status.Convert(err).Message())
	_, has, err := approve.NewStore(identity.Prod).Read("evil")
	require.NoError(t, err)
	assert.False(t, has, "nothing may be approved for the guest's name")
}

// TestReconcile_AppliesRoutes pins that reconcile installs the routes of
// the config it applies, without the CLI pushing anything.
func TestReconcile_AppliesRoutes(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)
	registerFakeSoftnet(t, "p")
	oldCfg := parseTestConfig(t, "project:\n  name: p\nenv:\n  FOO: old\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: oldCfg}))
	projDir, _ := approvedProject(t, "p", "project:\n  name: p\nenv:\n  FOO: new\nservices:\n  db:\n    port: 5432\n    hostname: db.test\n    direct: true\n")

	routes := route.New(identity.Prod.TLD)
	_, guestCA := newTestCAs(t, identity.Prod)
	proxy := NewProxyServer(identity.Prod, routes, guestCA)
	t.Cleanup(proxy.StopAll)
	rc := testReconciler(identity.Prod, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, healthyIronProxySupervisor(t, "p"), proxy)
	_, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	installed := routes.AllByProject()["p"]
	require.Len(t, installed, 1, "the reconcile installs the config's routes")
	assert.Equal(t, "db.test", installed[0].Hostname)
}

// postStoppedReconcile approves devmYAML for project p, seeds baseline
// (nil for none), reconciles with tl reporting the VM's state, and
// returns the decoded response.
func postStoppedReconcile(t *testing.T, tl TartLister, baseline *StateSnapshot, devmYAML string) reconcileResult {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	if baseline != nil {
		require.NoError(t, WriteStateSnapshot(identity.Prod, "p", *baseline))
	}
	projDir, _ := approvedProject(t, "p", devmYAML)
	rc := testReconciler(identity.Prod, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, tl, supervisor.New(), nil)
	resp, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)
	return resp
}

// A project whose VM was never created has nothing to diff against:
// its next start creates the VM from the approved config. Reconcile
// reports that and nothing else — no recreate of a VM that does not
// exist, no egress change to record against a baseline that does not
// exist.
func TestReconcile_AbsentVM_ReportsNoChanges(t *testing.T) {
	resp := postStoppedReconcile(t, noVMs{}, nil, "project:\n  name: p\nenv:\n  FOO: x\nnetwork:\n  allow:\n    - example.com\n")
	assert.Equal(t, "absent", resp.SandboxState)
	assert.Empty(t, resp.TeardownRequired)
	assert.Empty(t, resp.Pending)
	assert.Empty(t, resp.AppliedIronProxy)
	assert.Empty(t, resp.Applied)
	snap, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	assert.Nil(t, snap, "reconcile writes no baseline")
}

// A VM that exists but was never provisioned has no baseline: the diff
// against the zero config would call the project's own name a recreate.
// Its next start provisions the approved config.
func TestReconcile_StoppedVMWithoutBaseline_ReportsNoChanges(t *testing.T) {
	resp := postStoppedReconcile(t, &fakeTartList{running: false, vmName: "p"}, nil, "project:\n  name: p\nenv:\n  FOO: x\n")
	assert.Equal(t, "stopped", resp.SandboxState)
	assert.Empty(t, resp.TeardownRequired)
	assert.Empty(t, resp.Pending)
	assert.Empty(t, resp.AppliedIronProxy)
}

// A stopped VM's restart-bucket changes take effect on its next cold
// start, so they are pending, not a restart to approve. A teardown
// change is still reported: a start keeps the disk.
func TestReconcile_StoppedVM_RestartIsPendingTeardownIsReported(t *testing.T) {
	base := parseTestConfig(t, "project:\n  name: p\n")
	resp := postStoppedReconcile(t, &fakeTartList{running: false, vmName: "p"}, &StateSnapshot{Cfg: base},
		"project:\n  name: p\nmemory: 8G\ndocker:\n  enabled: true\n")
	assert.Equal(t, "stopped", resp.SandboxState)
	assert.Contains(t, changeKinds(resp.Pending), reconcile.KindMemoryChange)
	assert.Equal(t, []reconcile.ChangeKind{reconcile.KindDockerEnabledChange}, changeKinds(resp.TeardownRequired))
}

// A running VM with no baseline was never provisioned by devm (a first
// start that failed in its services stage keeps the VM, and a VM can be
// started outside devm); `devm start` recreates it. There is nothing to diff the approved config
// against, and the zero config's empty route set would replace the
// project's routes, so reconcile refuses and touches nothing.
func TestReconcile_RunningVMWithoutBaseline_Refuses(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)
	registerFakeSoftnet(t, "p")
	projDir, _ := approvedProject(t, "p", "project:\n  name: p\n")
	routes := route.New(identity.Prod.TLD)
	existing := route.Route{Hostname: "web.test", BackendHost: "127.42.0.9", BackendPort: 8080, Project: "p", ExposeHost: true}
	require.NoError(t, routes.Apply("p", []route.Route{existing}))
	_, guestCA := newTestCAs(t, identity.Prod)
	proxy := NewProxyServer(identity.Prod, routes, guestCA)
	t.Cleanup(proxy.StopAll)
	apply := &fakeApply{}
	rc := testReconciler(identity.Prod, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, apply, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, healthyIronProxySupervisor(t, "p"), proxy)
	_, err := reconcileForTest(rc, "p", projDir)

	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	assert.Contains(t, status.Convert(err).Message(), "run `devm start`, which recreates it from the approved config")
	assert.False(t, apply.called)
	assert.Equal(t, []route.Route{existing}, routes.AllByProject()["p"], "the project's routes are untouched")
	snap, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	assert.Nil(t, snap)
}

// A stopped VM's egress changes are pending for its next start: the CLI
// is never sent to applyIronProxy, which would spawn iron-proxy,
// take an IP and install routes for a VM that is off.
func TestReconcile_StoppedVM_EgressChangeIsPending(t *testing.T) {
	const devmYAML = "project:\n  name: p\nenv:\n  TOK: !secret tok\nnetwork:\n  allow:\n    - host: api.example.com\n      secrets: [tok]\n"
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, secret.NewFileBackend(identity.Prod.SecretsDir()).Set("p/tok", "rotated"))
	base := parseTestConfig(t, devmYAML)
	projDir, _ := approvedProject(t, "p", devmYAML)
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: base, SecretHashes: map[string]string{"tok": "old-hash"}}))
	rc := testReconciler(identity.Prod, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: false, vmName: "p"}, supervisor.New(), nil)
	resp, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)
	assert.Empty(t, resp.AppliedIronProxy)
	assert.True(t, hasEgressChange(resp.Pending), "pending: %v", resp.Pending)
}

func hasEgressChange(cs []reconcile.Change) bool {
	for _, c := range cs {
		if c.Bucket() == reconcile.BucketEgressRestart {
			return true
		}
	}
	return false
}

// Reconcile refuses a project whose baseline does not parse, naming the
// file; it does not treat it as never provisioned.
func TestReconcile_UnparseableBaselineFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	projDir, _ := approvedProject(t, "p", "project:\n  name: p\n")
	path := writeUnparseableBaseline(t, "p")
	rc := testReconciler(identity.Prod, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: false, vmName: "p"}, supervisor.New(), nil)
	_, err := reconcileForTest(rc, "p", projDir)
	assert.Equal(t, codes.Internal, status.Code(err), "%v", err)
	assert.Contains(t, status.Convert(err).Message(), path)
}

// A baseline recorded before it held the config files gets them from
// the first reconcile: the approved devm.sh is shipped live, the
// baseline records it, and the next reconcile has nothing to do.
func TestReconcile_BaselineWithoutFilesIsRepaired(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)
	registerFakeSoftnet(t, "p")

	devmYAML := "project:\n  name: p\n"
	devmSH := []byte("install() { touch /var/tmp/marker-b; }\n")
	projDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(projDir, "devm.yaml"), []byte(devmYAML), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(projDir, "devm.sh"), devmSH, 0o644))
	require.NoError(t, approve.NewStore(identity.Prod).Write("p", []byte(devmYAML), nil, devmSH, nil, nil, "user"))

	old := parseTestConfig(t, devmYAML)
	old.Files = schema.ConfigFiles{}
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: old}))

	apply := &fakeApply{}
	rc := testReconciler(identity.Prod, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, apply, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)
	reconcileOnce := func() reconcileResult {
		resp, err := reconcileForTest(rc, "p", projDir)
		require.NoError(t, err)
		return resp
	}

	resp := reconcileOnce()
	require.True(t, apply.called)
	want := []reconcile.Change{{Kind: reconcile.KindScriptAdd, Key: "devm.sh"}, {Kind: reconcile.KindBundleRefresh}}
	assert.Equal(t, want, apply.lastChanges)
	assert.Equal(t, devmSH, apply.lastCfg.Files.DevmSH, "the approved devm.sh is what ships")
	assert.Equal(t, want, resp.Applied)

	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	assert.Equal(t, devmSH, got.Cfg.Files.DevmSH)
	assert.Equal(t, []byte(devmYAML), got.Cfg.Files.DevmYAML, "the baseline records every approved file")

	*apply = fakeApply{}
	resp = reconcileOnce()
	assert.False(t, apply.called, "the repaired baseline has nothing left to apply")
	assert.Empty(t, resp.Applied)
}

// The baseline records the template installers reconcile piped, the
// same map, not a second render of the project folder.
func TestReconcile_RecordsTheTemplateInstallersItPiped(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)
	registerFakeSoftnet(t, "p")
	oldCfg := parseTestConfig(t, "project:\n  name: p\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: oldCfg}))
	devmYAML := "project:\n  name: p\nservices:\n  web:\n    port: 80\n    templates:\n      - source: app.tmpl\n        output: /etc/app.conf\n"
	projDir, _ := approvedProject(t, "p", devmYAML)
	require.NoError(t, os.WriteFile(filepath.Join(projDir, "app.tmpl"), []byte("v1\n"), 0o644))

	apply := &fakeApply{}
	// The source changes after the installers were rendered and piped.
	apply.onApply = func() { _ = os.WriteFile(filepath.Join(projDir, "app.tmpl"), []byte("EDITED-DURING-APPLY\n"), 0o644) }
	rc := testReconciler(identity.Prod, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, apply, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)
	_, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	require.NotEmpty(t, apply.lastTemplates)
	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	assert.Equal(t, apply.lastTemplates, got.TemplateContents)
	for _, body := range got.TemplateContents {
		assert.NotContains(t, body, "EDITED-DURING-APPLY")
	}
}

// With no devm.sh and nothing else to change, a baseline without its
// files is still repaired by one reconcile.
func TestReconcile_BaselineWithoutFilesAndNoScriptsIsRepaired(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)
	registerFakeSoftnet(t, "p")
	projDir, _ := approvedProject(t, "p", "project:\n  name: p\n")
	old := parseTestConfig(t, "project:\n  name: p\n")
	old.Files = schema.ConfigFiles{}
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: old}))

	apply := &fakeApply{}
	rc := testReconciler(identity.Prod, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, apply, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)
	_, err := reconcileForTest(rc, "p", projDir)
	require.NoError(t, err)

	assert.Equal(t, []reconcile.Change{{Kind: reconcile.KindBundleRefresh}}, apply.lastChanges)
	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	assert.NotEmpty(t, got.Cfg.Files.DevmYAML, "the baseline records its files")
}

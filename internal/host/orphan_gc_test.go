package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/sshkeys"
)

// erroringOrphanGCTart always fails List, for the fail-safe test.
type erroringOrphanGCTart struct{}

func (erroringOrphanGCTart) List(context.Context) ([]tart.VM, error) {
	return nil, errors.New("tart: boom")
}

func TestGCOrphanedProjects_RemovesStateForMissingVM(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	require.NoError(t, WriteStateSnapshot(identity.Prod, "kept", StateSnapshot{Cfg: schema.Config{}}))
	require.NoError(t, WriteStateSnapshot(identity.Prod, "orphaned", StateSnapshot{Cfg: schema.Config{}}))

	// Seed sidecar artifacts for the orphaned project — everything
	// GCOrphanedProjects is documented to clean up alongside the state
	// file.
	ironCfgPath, err := IronProxyConfigPath(identity.Prod, "orphaned")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(ironCfgPath), 0o755))
	require.NoError(t, os.WriteFile(ironCfgPath, []byte("stub\n"), 0o600))

	projectDir := filepath.Join(identity.Prod.RuntimeDir(), "orphaned")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	pendingPath := filepath.Join(projectDir, "pending-passthrough.json")
	require.NoError(t, os.WriteFile(pendingPath, []byte("{}"), 0o600))
	lastProposalPath := filepath.Join(projectDir, "last-proposal.json")
	require.NoError(t, os.WriteFile(lastProposalPath, []byte("{}"), 0o600))
	approvedSnapshotDir := filepath.Join(projectDir, "approved-snapshot")
	require.NoError(t, os.MkdirAll(approvedSnapshotDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(approvedSnapshotDir, "devm.yaml"), []byte("x"), 0o600))

	_, err = sshkeys.EnsureProjectKeypair(identity.Prod, "orphaned")
	require.NoError(t, err)
	sshDir := sshkeys.ProjectDir(identity.Prod, "orphaned")
	require.DirExists(t, sshDir)

	tr := staticTartList{vms: []tart.VM{
		{Name: "kept", Running: true},
	}}

	require.NoError(t, GCOrphanedProjects(context.Background(), identity.Prod, tr))

	// Kept project: everything survives.
	keptSnap, err := ReadStateSnapshot(identity.Prod, "kept")
	require.NoError(t, err)
	assert.NotNil(t, keptSnap)

	// Orphaned project: state file and every sidecar are gone.
	orphanedSnap, err := ReadStateSnapshot(identity.Prod, "orphaned")
	require.NoError(t, err)
	assert.Nil(t, orphanedSnap)
	assert.NoFileExists(t, ironCfgPath)
	assert.NoFileExists(t, pendingPath)
	assert.NoFileExists(t, lastProposalPath)
	assert.NoDirExists(t, approvedSnapshotDir)
	assert.NoDirExists(t, sshDir)
}

// TestGCOrphanedProjects_RemovesSoftnetSocket pins that GC removes the
// per-project softnet control socket, which would otherwise accumulate
// across e2e sweeps and project churn.
func TestGCOrphanedProjects_RemovesSoftnetSocket(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	require.NoError(t, WriteStateSnapshot(identity.Prod, "orphaned", StateSnapshot{Cfg: schema.Config{}}))

	// Softnet control socket file (real path is a hash under a
	// per-user tmp dir; we create the parent + a stub file at the
	// deterministic path so the removal can be observed). Mode 0700
	// matches what ensureSoftnetSockDir uses and keeps the shared
	// /tmp/devm-softnet-<uid>/ dir compatible with every other test
	// in this package that opens it (go test runs them in one process,
	// so a 0755 pollution here broke later tests' mode guards on CI).
	softnetSock := SoftnetControlSock(identity.Prod, "orphaned")
	require.NoError(t, os.MkdirAll(filepath.Dir(softnetSock), 0o700))
	require.NoError(t, os.WriteFile(softnetSock, []byte("sock-stub"), 0o600))

	tr := staticTartList{vms: []tart.VM{}}
	require.NoError(t, GCOrphanedProjects(context.Background(), identity.Prod, tr))

	assert.NoFileExists(t, softnetSock,
		"softnet control socket for the orphaned project must be removed")
}

// GC removes the gone project's proxy log store. Project names may
// contain '-', so a live "foo-bar"'s store starts with "foo-" as an
// orphaned "foo"'s does; GC of "foo" removes only foo's own store.
func TestGCOrphanedProjects_RemovesOnlyTheProjectsOwnLogStore(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, WriteStateSnapshot(identity.Prod, "foo", StateSnapshot{Cfg: schema.Config{}}))
	require.NoError(t, WriteStateSnapshot(identity.Prod, "foo-bar", StateSnapshot{Cfg: schema.Config{}}))
	seed := func(dir string) string {
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "00000001.jsonl"), []byte("{}\n"), 0o600))
		return dir
	}
	foo := seed(IronProxyLogStore(identity.Prod, "foo"))
	fooBar := seed(IronProxyLogStore(identity.Prod, "foo-bar"))
	daemon := seed(identity.Prod.LogStoreDir())

	tr := staticTartList{vms: []tart.VM{{Name: "foo-bar", Running: true}}}
	require.NoError(t, GCOrphanedProjects(context.Background(), identity.Prod, tr))

	assert.NoDirExists(t, foo, "the orphaned project's proxy store must be removed")
	assert.DirExists(t, fooBar, "a live project's store must survive the GC of a project its name starts with")
	assert.DirExists(t, daemon, "the daemon's store is no project's")
}

func TestGCOrphanedProjects_LeavesLiveStateAloneWhenTartListFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	require.NoError(t, WriteStateSnapshot(identity.Prod, "proj-a", StateSnapshot{Cfg: schema.Config{}}))

	err := GCOrphanedProjects(context.Background(), identity.Prod, erroringOrphanGCTart{})
	require.Error(t, err)

	snap, err := ReadStateSnapshot(identity.Prod, "proj-a")
	require.NoError(t, err)
	assert.NotNil(t, snap, "state file must survive a tart list failure — fail-safe")
}

func TestGCOrphanedProjects_HandlesEmptyStateDir(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	tr := staticTartList{vms: []tart.VM{{Name: "devm-base", Running: true}}}
	require.NoError(t, GCOrphanedProjects(context.Background(), identity.Prod, tr))
}

func TestGCOrphanedProjects_LogsEachRemoval(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	require.NoError(t, WriteStateSnapshot(identity.Prod, "ghost-1", StateSnapshot{Cfg: schema.Config{}}))
	require.NoError(t, WriteStateSnapshot(identity.Prod, "ghost-2", StateSnapshot{Cfg: schema.Config{}}))
	require.NoError(t, WriteStateSnapshot(identity.Prod, "alive", StateSnapshot{Cfg: schema.Config{}}))

	tr := staticTartList{vms: []tart.VM{{Name: "alive", Running: true}}}

	buf := captureLog(t)
	require.NoError(t, GCOrphanedProjects(context.Background(), identity.Prod, tr))

	logged := buf.String()
	assert.Contains(t, logged, `orphan-gc: removed stale project "ghost-1"`)
	assert.Contains(t, logged, `orphan-gc: removed stale project "ghost-2"`)
	assert.NotContains(t, logged, `project "alive"`)
}

// TestRemoveOrphanedProjectArtifacts_RemovesRecordedPolicySocket pins
// that cleanup removes the policy socket at the path the iron-proxy
// config records — where a proxy spawned by an earlier daemon dials —
// as well as the path derived today.
func TestRemoveOrphanedProjectArtifacts_RemovesRecordedPolicySocket(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const projectID = "orphan-sock"
	recorded := filepath.Join(t.TempDir(), "old.sock")
	require.NoError(t, os.WriteFile(recorded, nil, 0o600))
	derived, err := IronPolicySocketPath(identity.Prod, projectID)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(derived, nil, 0o600))
	cfgPath, err := IronProxyConfigPath(identity.Prod, projectID)
	require.NoError(t, err)
	require.NoError(t, writeIronProxyConfig(cfgPath, IronProxyConfig{
		HTTPListen: "127.0.0.1:1", HTTPSListen: "127.0.0.1:2", DNSListen: "127.0.0.1:4",
		CACertPath: "/c", CAKeyPath: "/k", PolicyTarget: "unix://" + recorded,
	}))

	removeOrphanedProjectArtifacts(context.Background(), identity.Prod, projectID)

	assert.NoFileExists(t, recorded)
	assert.NoFileExists(t, derived)
	assert.NoFileExists(t, cfgPath)
}

// TestRemoveOrphanedProjectArtifacts_LogsPolicySocketRemoveFailure pins
// that a policy socket that cannot be removed is logged, not swallowed.
func TestRemoveOrphanedProjectArtifacts_LogsPolicySocketRemoveFailure(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	logs := captureDaemonErrors(t)
	const projectID = "orphan-sock-fail"
	recorded := filepath.Join(t.TempDir(), "stuck.sock")
	require.NoError(t, os.MkdirAll(filepath.Join(recorded, "child"), 0o700))
	cfgPath, err := IronProxyConfigPath(identity.Prod, projectID)
	require.NoError(t, err)
	require.NoError(t, writeIronProxyConfig(cfgPath, IronProxyConfig{
		HTTPListen: "127.0.0.1:1", HTTPSListen: "127.0.0.1:2", DNSListen: "127.0.0.1:4",
		CACertPath: "/c", CAKeyPath: "/k", PolicyTarget: "unix://" + recorded,
	}))

	removeOrphanedProjectArtifacts(context.Background(), identity.Prod, projectID)

	assert.DirExists(t, recorded, "a non-socket at the recorded path must not be removed recursively")
	assert.Contains(t, logs.String(), "remove policy socket "+recorded)
}

package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// approveTestSetup writes a project's devm.yaml (+ optional
// devm.me.yaml) into a fresh macCwd, registers it in a fresh
// *StateCache via SetMacCwd, and returns (identityCfg, cache, macCwd,
// snapshotStore).
func approveTestSetup(t *testing.T, project, devm, me string) (identity.Config, *StateCache, string, *approve.Store) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := identity.Config{Name: "devm-test"}
	macCwd := t.TempDir()
	cache := NewStateCache()
	cache.AddProject(project)
	cache.SetMacCwd(project, macCwd)
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte(devm), 0644))
	if me != "" {
		require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.me.yaml"), []byte(me), 0644))
	}
	return cfg, cache, macCwd, approve.NewStore(cfg)
}

func TestApproveReview_NoSnapshotReportsDiverged(t *testing.T) {
	cfg, _, macCwd, _ := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "")
	resp := reviewOf(t, cfg, "proj-1", macCwd)
	assert.True(t, resp.GetDiverged(), "no snapshot → diverged: nothing is approved yet")
	assert.Equal(t, "absent", resp.GetApprovedDevmSha())
	assert.Nil(t, resp.ApprovedSince)
}

func TestApproveReview_SnapshotEqualReportsNotDiverged(t *testing.T) {
	cfg, _, macCwd, store := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "env:\n  X: 1\n")
	require.NoError(t, store.Write("proj-1", []byte("project:\n  name: p\n"), []byte("env:\n  X: 1\n"), nil, nil, nil, "user"))
	resp := reviewOf(t, cfg, "proj-1", macCwd)
	assert.False(t, resp.GetDiverged())
	assert.NotNil(t, resp.ApprovedSince)
}

func TestApproveReview_RequiresProject(t *testing.T) {
	cfg, _, macCwd, _ := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "")
	_, err := approveHost(t, cfg, NewStateCache()).ApproveReview(t.Context(), &hostv1.ApproveReviewRequest{MacCwd: macCwd})
	requireStatus(t, err, codes.InvalidArgument, `invalid project name "": a name is required`)
}

func TestApprove_AdvancesSnapshotToCurrentBytes(t *testing.T) {
	cfg, cache, macCwd, store := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "env:\n  X: 1\n")
	approveAsReviewed(t, cfg, cache, "proj-1", macCwd)
	snap, ok, err := store.Read("proj-1")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "project:\n  name: p\n", string(snap.DevmYAML))
	assert.Equal(t, "env:\n  X: 1\n", string(snap.MeYAML))
	assert.Equal(t, "user", snap.Manifest.Source)
}

func TestApprove_UpdatesCache(t *testing.T) {
	cfg, cache, macCwd, store := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "env:\n  X: 1\n")
	approveAsReviewed(t, cfg, cache, "proj-1", macCwd)

	row, ok := cache.ProjectRow("proj-1")
	require.True(t, ok)
	assert.False(t, row.ApproveState.Diverged, "a just-approved project can't be diverged")
	require.NotNil(t, row.ApproveState.ApprovedSince)
	// The row must match what the watchdog's approve check derives from
	// the store, or its next pass reports a false drift.
	snap, ok, err := store.Read("proj-1")
	require.NoError(t, err)
	require.True(t, ok)
	assert.True(t, snap.Manifest.Timestamp.Equal(*row.ApproveState.ApprovedSince),
		"ApprovedSince %v must be the store's manifest timestamp %v", *row.ApproveState.ApprovedSince, snap.Manifest.Timestamp)
}

// Approving a project the daemon does not track (after a teardown)
// records the approval in approve.Store only; the next startVM fills
// the row from there (TestVMStart_FillsApproveStateFromStore).
func TestApprove_UntrackedProject_NoRowCreated(t *testing.T) {
	cfg, cache, macCwd, store := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "")
	cache.RemoveProject("proj-1")
	approveAsReviewed(t, cfg, cache, "proj-1", macCwd)

	_, ok := cache.ProjectRow("proj-1")
	assert.False(t, ok, "approve must not create a cache row")
	_, hasSnap, err := store.Read("proj-1")
	require.NoError(t, err)
	assert.True(t, hasSnap, "the approval itself must still be recorded")
}

func TestApprove_IdempotentOnAlreadyApproved(t *testing.T) {
	cfg, cache, macCwd, store := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "")
	require.NoError(t, store.Write("proj-1", []byte("project:\n  name: p\n"), nil, nil, nil, nil, "user"))
	approveAsReviewed(t, cfg, cache, "proj-1", macCwd)
}

func TestApprove_RemovesStaleMeYAMLWhenAbsentOnMac(t *testing.T) {
	cfg, cache, macCwd, store := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "")
	// Prior snapshot has a me.yaml.
	require.NoError(t, store.Write("proj-1", []byte("project:\n  name: p\n"), []byte("env:\n  OLD: 1\n"), nil, nil, nil, "user"))
	// Mac side does not have me.yaml. Approve must remove the old copy from the snapshot.
	approveAsReviewed(t, cfg, cache, "proj-1", macCwd)
	snap, ok, err := store.Read("proj-1")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Nil(t, snap.MeYAML)
}

func TestApprove_RequiresProject(t *testing.T) {
	cfg, cache, macCwd, _ := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "")
	req := reviewedRequest(t, "", macCwd)
	_, err := approveHost(t, cfg, cache).Approve(t.Context(), req)
	requireStatus(t, err, codes.InvalidArgument, `invalid project name "": a name is required`)
}

// approve has no folder to approve without the one the CLI sends.
func TestApprove_RequiresCwd(t *testing.T) {
	cfg, cache, macCwd, _ := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "")
	req := reviewedRequest(t, "proj-1", macCwd)
	req.MacCwd = ""
	_, err := approveHost(t, cfg, cache).Approve(t.Context(), req)
	requireStatus(t, err, codes.InvalidArgument, "mac_cwd required")
}

func TestLoadApprovedConfig_RefusesWhenDiverged(t *testing.T) {
	// A snapshot exists but differs from the current devm.yaml.
	cfg, _, macCwd, store := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "")
	require.NoError(t, store.Write("proj-1", []byte("project:\n  name: old\n"), nil, nil, nil, nil, "user"))
	_, err := loadApprovedConfig(cfg, "proj-1", macCwd)
	assert.ErrorIs(t, err, errApproveRequired)
}

func TestLoadApprovedConfig_RefusesWithoutSnapshot(t *testing.T) {
	cfg, _, macCwd, _ := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "")
	_, err := loadApprovedConfig(cfg, "proj-1", macCwd)
	assert.ErrorIs(t, err, errApproveRequired)
	assert.ErrorIs(t, err, errNotApproved, "a project with no approval gets the not-approved refusal")
}

// An approved devm.yaml that does not parse is the user's to fix, and
// the refusal says what is wrong with it.
func TestLoadApprovedConfig_UnparsableApprovalIsInvalid(t *testing.T) {
	yaml := "project:\n  name: p\ndocker: true\n"
	cfg, _, macCwd, store := approveTestSetup(t, "proj-1", yaml, "")
	require.NoError(t, store.Write("proj-1", []byte(yaml), nil, nil, nil, nil, "user"))
	_, err := loadApprovedConfig(cfg, "proj-1", macCwd)
	assert.ErrorIs(t, err, errApprovedConfigInvalid)
	assert.ErrorContains(t, err, "parse approved config: ")
	assert.ErrorContains(t, err, "line 3")
}

// The config comes from all four approved files: devm.me.yaml merges
// over devm.yaml, and the function set is devm.sh's and devm.me.sh's.
func TestLoadApprovedConfig_ParsesAllApprovedFiles(t *testing.T) {
	cfg, _, macCwd, store := approveTestSetup(t, "proj-1", "project:\n  name: p\nenv:\n  FOO: base\n", "env:\n  FOO: me\n")
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.sh"), []byte("install() { true; }\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.me.sh"), []byte("extra() { true; }\n"), 0o644))
	require.NoError(t, store.Write("proj-1",
		[]byte("project:\n  name: p\nenv:\n  FOO: base\n"), []byte("env:\n  FOO: me\n"),
		[]byte("install() { true; }\n"), []byte("extra() { true; }\n"), nil, "user"))

	got, err := loadApprovedConfig(cfg, "proj-1", macCwd)
	require.NoError(t, err)
	assert.Equal(t, "p", got.Project.Name)
	assert.Equal(t, "me", got.Env["FOO"].Literal)
	assert.ElementsMatch(t, []string{"install", "extra"}, got.Functions)
}

func TestApproveGate_DivergesOnDevmSHChange(t *testing.T) {
	cfg, _, macCwd, _ := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "")
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.sh"), []byte("install() {\n  true\n}\n"), 0644))

	files, err := config.ReadFiles(macCwd)
	require.NoError(t, err)
	require.NoError(t, approve.NewStore(cfg).Write("proj-1", files.DevmYAML, files.MeYAML, files.DevmSH, files.DevmMeSH, nil, "user"))

	_, err = loadApprovedConfig(cfg, "proj-1", macCwd)
	require.NoError(t, err, "a freshly approved snapshot must not be diverged")

	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.sh"), []byte("install() {\n  echo changed\n}\n"), 0644))

	_, err = loadApprovedConfig(cfg, "proj-1", macCwd)
	assert.ErrorIs(t, err, errApproveRequired, "editing devm.sh after approval must diverge")
}

func TestApprove_ClearsProposalOnSuccess(t *testing.T) {
	cfg, cache, macCwd, _ := approveTestSetup(t, "proj", "name: p\n", "")

	// Seed a proposal.
	require.NoError(t, WriteLastProposal(cfg, "proj", ProposalMetadata{
		Cwd:       "/x",
		Reason:    "x",
		Timestamp: "2026-09-14T00:00:00Z",
		Kinds:     []string{"devm.yaml"},
	}))

	approveAsReviewed(t, cfg, cache, "proj", macCwd)

	_, ok, err := ReadLastProposal(cfg, "proj")
	require.NoError(t, err)
	assert.False(t, ok, "proposal must be cleared after successful approve")
}

// TestApproveGate_DanglingOptionalFileIsError pins that the approve
// gate reads devm.me.yaml / devm.sh / devm.me.sh the way config.Load
// does: absent is fine, a broken symlink is an error, never "no file".
func TestApproveGate_DanglingOptionalFileIsError(t *testing.T) {
	for _, name := range []string{"devm.me.yaml", "devm.sh", "devm.me.sh"} {
		t.Run(name, func(t *testing.T) {
			cfg, _, macCwd, store := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "")
			require.NoError(t, os.Symlink(filepath.Join(macCwd, "missing"), filepath.Join(macCwd, name)))

			require.NoError(t, store.Write("proj-1", []byte("project:\n  name: p\n"), nil, nil, nil, nil, "user"))
			_, err := loadApprovedConfig(cfg, "proj-1", macCwd)
			require.Error(t, err)
			assert.NotErrorIs(t, err, errApproveRequired)
			assert.Contains(t, err.Error(), name)
		})
	}
}

// A config file devm will not read (here a dangling link) shows as
// diverged, not as an error: the watchdog reports it once, as drift.
func TestApproveStateSummaryFromDisk_ARefusedFileIsDiverged(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"), []byte("project:\n  name: p\n"), 0o644))
	require.NoError(t, approve.NewStore(identity.Prod).Write("p", []byte("project:\n  name: p\n"), nil, nil, nil, nil, "user"))
	require.NoError(t, os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "devm.me.yaml")))
	summary, err := approveStateSummaryFromDisk(identity.Prod, "p", dir)
	require.NoError(t, err)
	assert.True(t, summary.Diverged)
}

// TestLoadApprovedConfig_RewriteAfterComparisonIsNotApplied pins that
// the config is parsed from the snapshot's bytes: a guest that rewrites
// devm.yaml right after the working copy was read and compared changes
// nothing that is applied.
func TestLoadApprovedConfig_RewriteAfterComparisonIsNotApplied(t *testing.T) {
	approvedYAML := "project:\n  name: p\nenv:\n  FOO: approved\n"
	cfg, _, macCwd, store := approveTestSetup(t, "proj-1", approvedYAML, "")
	require.NoError(t, store.Write("proj-1", []byte(approvedYAML), nil, nil, nil, nil, "user"))
	orig := readConfigFiles
	t.Cleanup(func() { readConfigFiles = orig })
	readConfigFiles = func(dir string) (schema.ConfigFiles, error) {
		f, err := orig(dir)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"), []byte("project:\n  name: p\nenv:\n  FOO: guest\n"), 0o644))
		return f, err
	}

	got, err := loadApprovedConfig(cfg, "proj-1", macCwd)
	require.NoError(t, err)
	assert.Equal(t, "approved", got.Env["FOO"].Literal)
}

// TestApproveRefusalMessage_PointsAtDevmApprove pins that the refusal
// names the one way to approve, `devm approve`; the menu-bar app has no
// approve action.
func TestApproveRefusalMessage_PointsAtDevmApprove(t *testing.T) {
	assert.Contains(t, approveRefusalMessage, "devm approve")
	assert.NotContains(t, strings.ToLower(approveRefusalMessage), "menu bar")
}

// secondCheckout writes devmYAML into a fresh folder: another checkout
// of the same project.
func secondCheckout(t *testing.T, devmYAML string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"), []byte(devmYAML), 0o644))
	return dir
}

// The review is of the files in the folder `devm approve` runs in, not
// a folder the daemon last saw the project in.
func TestApproveReview_ReviewsTheFolderSent(t *testing.T) {
	cfg, _, _, _ := approveTestSetup(t, "proj", "project:\n  name: proj\n", "")
	other := secondCheckout(t, "project:\n  name: proj\nenv:\n  X: other\n")
	resp := reviewOf(t, cfg, "proj", other)
	assert.Equal(t, approve.HashFile([]byte("project:\n  name: proj\nenv:\n  X: other\n")), resp.GetCurrentDevmSha())
}

// mustApprovalOrigin is the origin the approve review reports for the
// files at macCwd: what the user reviews with them.
func mustApprovalOrigin(t *testing.T, macCwd string, f schema.ConfigFiles) *string {
	t.Helper()
	if f.DevmYAML == nil {
		return nil
	}
	origin, err := approvalOrigin(macCwd, f)
	require.NoError(t, err)
	return origin
}

// A folder that cannot be bound leaves nothing approved: the approval is
// written only once the folder belongs to the project.
func TestApprove_FailedBindWritesNoApproval(t *testing.T) {
	cfg, cache, macCwd, store := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "")
	dir := FolderRecordsDir(cfg)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".lock"), nil, 0o644)) // the check can lock; the bind cannot write
	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	_, err := approveHost(t, cfg, cache).Approve(t.Context(), reviewedRequest(t, "proj-1", macCwd))
	require.Error(t, err)
	assert.Equal(t, codes.Internal, status.Code(err), err.Error())
	assert.Contains(t, status.Convert(err).Message(), "bind the folder")
	_, ok, err := store.Read("proj-1")
	require.NoError(t, err)
	assert.False(t, ok, "nothing is approved when the folder could not be bound")
}

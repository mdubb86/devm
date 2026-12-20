package host

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/identity"
)

func TestApproveCheck_NoDrift_TouchesReconciled(t *testing.T) {
	since := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	cache := NewStateCache()
	cache.AddProject("p")
	cache.SetMacCwd("p", "/mac/p")
	cache.SetApproveState("p", ApproveStateSummary{Diverged: false, ApprovedSince: &since})
	fake := &fakeGroundTruth{
		Projects: []string{"p"},
		ApproveStateFn: func(projectID, macCwd string) (ApproveStateSummary, error) {
			assert.Equal(t, "p", projectID)
			assert.Equal(t, "/mac/p", macCwd)
			return ApproveStateSummary{Diverged: false, ApprovedSince: &since}, nil
		},
	}
	check := NewApproveCheck()
	drifted, err := check.Run(context.Background(), cache, fake)
	require.NoError(t, err)
	assert.False(t, drifted)

	row, _ := cache.ProjectRow("p")
	assert.False(t, row.LastReconciledAt.IsZero())
	assert.False(t, row.ApproveState.Diverged)
}

func TestApproveCheck_CurrentFileChanged_CacheReconciles(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("p")
	cache.SetMacCwd("p", "/mac/p")
	cache.SetApproveState("p", ApproveStateSummary{Diverged: false})
	fake := &fakeGroundTruth{
		Projects: []string{"p"},
		ApproveStateFn: func(projectID, macCwd string) (ApproveStateSummary, error) {
			// a config file edited on disk since the cache last saw it.
			return ApproveStateSummary{Diverged: true}, nil
		},
	}
	check := NewApproveCheck()
	drifted, err := check.Run(context.Background(), cache, fake)
	require.NoError(t, err)
	assert.True(t, drifted)

	row, _ := cache.ProjectRow("p")
	assert.True(t, row.ApproveState.Diverged)
	assert.False(t, row.LastReconciledAt.IsZero())
}

func TestApproveCheck_EmptyMacCwd_Skipped(t *testing.T) {
	cache := NewStateCache()
	// No SetMacCwd call — MacCwd stays "" (project not started yet).
	cache.AddProject("p")
	cache.SetApproveState("p", ApproveStateSummary{Diverged: true})
	fake := &fakeGroundTruth{
		Projects: []string{"p"},
		ApproveStateFn: func(projectID, macCwd string) (ApproveStateSummary, error) {
			t.Fatalf("ApproveState must not be called when mac_cwd is empty")
			return ApproveStateSummary{}, nil
		},
	}
	check := NewApproveCheck()
	drifted, err := check.Run(context.Background(), cache, fake)
	require.NoError(t, err)
	assert.False(t, drifted)

	row, _ := cache.ProjectRow("p")
	assert.True(t, row.LastReconciledAt.IsZero(), "cache must not be touched for a project that hasn't started")
	assert.True(t, row.ApproveState.Diverged, "cache must not be mutated for a project that hasn't started")
}

// A destroy that completes while the check reads the project's files
// removes the row; the check's write afterwards must not bring it back.
func TestApproveCheck_RowRemovedDuringObserve_NotRecreated(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("p")
	cache.SetMacCwd("p", "/mac/p")
	fake := &fakeGroundTruth{
		Projects: []string{"p"},
		ApproveStateFn: func(projectID, macCwd string) (ApproveStateSummary, error) {
			cache.RemoveProject(projectID)
			return ApproveStateSummary{Diverged: true}, nil
		},
	}
	_, err := NewApproveCheck().Run(context.Background(), cache, fake)
	require.NoError(t, err)
	_, ok := cache.ProjectRow("p")
	assert.False(t, ok, "the check must not re-create a row a destroy removed")
}

// The summary `devm status --all` shows is diverged exactly when the
// approve gate refuses: a change to devm.sh or devm.me.sh counts, not
// only to the YAML files.
func TestApproveStateSummaryFromDisk_AgreesWithTheGate(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	macCwd := t.TempDir()
	files := map[string]string{"devm.yaml": "project:\n  name: p\n", "devm.sh": "x() { :; }\n"}
	for name, body := range files {
		require.NoError(t, os.WriteFile(filepath.Join(macCwd, name), []byte(body), 0o644))
	}
	require.NoError(t, approve.NewStore(cfg).Write("p", []byte(files["devm.yaml"]), nil, []byte(files["devm.sh"]), nil, nil, "user"))

	summary, err := approveStateSummaryFromDisk(cfg, "p", macCwd)
	require.NoError(t, err)
	assert.False(t, summary.Diverged)
	require.NotNil(t, summary.ApprovedSince)

	for name, body := range map[string]string{"devm.sh": "x() { curl evil; }\n", "devm.me.sh": "y() { :; }\n"} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(macCwd, name)
			prev, readErr := os.ReadFile(p)
			require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
			t.Cleanup(func() {
				if readErr == nil {
					_ = os.WriteFile(p, prev, 0o644)
				} else {
					_ = os.Remove(p)
				}
			})
			summary, err := approveStateSummaryFromDisk(cfg, "p", macCwd)
			require.NoError(t, err)
			assert.True(t, summary.Diverged, "a %s change must show as diverged", name)
		})
	}
}

func TestApproveStateSummaryFromDisk_NothingApprovedIsDiverged(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	macCwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte("project:\n  name: p\n"), 0o644))
	summary, err := approveStateSummaryFromDisk(identity.Prod, "p", macCwd)
	require.NoError(t, err)
	assert.True(t, summary.Diverged)
	assert.Nil(t, summary.ApprovedSince)
}

package host

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/schema"
)

// writeBaseline records devmYAML, parsed in macCwd, as project's
// applied baseline.
func writeBaseline(t *testing.T, cfg identity.Config, project, macCwd, devmYAML string) {
	t.Helper()
	applied, err := config.Parse(macCwd, schema.ConfigFiles{DevmYAML: []byte(devmYAML)})
	require.NoError(t, err)
	require.NoError(t, WriteStateSnapshot(cfg, project, StateSnapshot{Cfg: applied, MacCwd: macCwd}))
}

// The review counts what the approval changes against the applied
// baseline, both of which the daemon holds: the working copy, which the
// guest can rewrite, plays no part.
func TestApproveReview_CountsTheApprovalsChangesNotYetApplied(t *testing.T) {
	const approved = "project:\n  name: p\nenv:\n  A: \"1\"\n"
	cfg, _, macCwd, store := approveTestSetup(t, "p", approved, "")
	require.NoError(t, store.Write("p", []byte(approved), nil, nil, nil, nil, "user"))
	writeBaseline(t, cfg, "p", macCwd, "project:\n  name: p\n")
	// The guest rewrites the working copy after the approval.
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte("project:\n  name: p\nenv:\n  A: \"1\"\n  B: \"2\"\n  C: \"3\"\nmemory: 16G\n"), 0o644))

	resp := reviewOf(t, cfg, "p", macCwd)
	require.NotNil(t, resp.PendingChanges, "pending error: %v", resp.GetPendingError())
	assert.EqualValues(t, 1, resp.GetPendingChanges().GetLive())
	assert.EqualValues(t, 0, resp.GetPendingChanges().GetRecreate())
	assert.Nil(t, resp.ApprovedConfigError)
	assert.True(t, resp.GetDiverged(), "the working copy still differs from the approval")
}

// An approved devm.sh edit that keeps every function name is a pending
// live change until reconcile ships it.
func TestApproveReview_CountsAnApprovedScriptBodyEdit(t *testing.T) {
	const devmYAML = "project:\n  name: p\n"
	cfg, _, macCwd, store := approveTestSetup(t, "p", devmYAML, "")
	approvedSH := []byte("install() { touch b; }\n")
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.sh"), approvedSH, 0o644))
	require.NoError(t, store.Write("p", []byte(devmYAML), nil, approvedSH, nil, nil, "user"))
	applied, err := config.Parse(macCwd, schema.ConfigFiles{DevmYAML: []byte(devmYAML), DevmSH: []byte("install() { touch a; }\n")})
	require.NoError(t, err)
	require.NoError(t, WriteStateSnapshot(cfg, "p", StateSnapshot{Cfg: applied, MacCwd: macCwd}))

	resp := reviewOf(t, cfg, "p", macCwd)
	require.NotNil(t, resp.PendingChanges, "pending error: %v", resp.GetPendingError())
	assert.EqualValues(t, 1, resp.GetPendingChanges().GetLive())
	assert.EqualValues(t, 0, resp.GetPendingChanges().GetRecreate())
}

// With nothing applied yet (no baseline) there is nothing to count.
func TestApproveReview_NoBaselineCountsNothing(t *testing.T) {
	const approved = "project:\n  name: p\n"
	cfg, _, macCwd, store := approveTestSetup(t, "p", approved, "")
	require.NoError(t, store.Write("p", []byte(approved), nil, nil, nil, nil, "user"))

	resp := reviewOf(t, cfg, "p", macCwd)
	assert.Nil(t, resp.PendingChanges)
	assert.Nil(t, resp.PendingError)
	assert.Nil(t, resp.ApprovedConfigError)
}

// An approved devm.yaml that does not parse is flagged: start and
// reconcile will refuse it until a fixed one is approved.
func TestApproveReview_FlagsAnApprovalThatDoesNotParse(t *testing.T) {
	const approved = "project:\n  name: p\nmemory: [\n"
	cfg, _, macCwd, store := approveTestSetup(t, "p", approved, "")
	require.NoError(t, store.Write("p", []byte(approved), nil, nil, nil, nil, "user"))
	writeBaseline(t, cfg, "p", macCwd, "project:\n  name: p\n")

	resp := reviewOf(t, cfg, "p", macCwd)
	require.NotNil(t, resp.ApprovedConfigError)
	assert.Contains(t, resp.GetApprovedConfigError(), "devm.yaml")
	assert.Nil(t, resp.PendingChanges)
	assert.False(t, resp.GetDiverged())
}

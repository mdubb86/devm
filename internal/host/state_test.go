package host

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteRead_RoundTrip(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := schema.Config{
		Project: schema.Project{Name: "myproj"},
	}
	require.NoError(t, WriteStateSnapshot(identity.Prod, "myproj", StateSnapshot{Cfg: cfg}))
	got, err := ReadStateSnapshot(identity.Prod, "myproj")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, cfg.Project.Name, got.Cfg.Project.Name)
	assert.Equal(t, cfg.Project.Name, got.Cfg.Project.Name)
}

func TestReadStateSnapshot_Missing_ReturnsNilNil(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	got, err := ReadStateSnapshot(identity.Prod, "absent")
	require.NoError(t, err)
	assert.Nil(t, got)
}

// writeUnparseableBaseline writes a baseline for projectID that does
// not parse, and returns its path.
func writeUnparseableBaseline(t *testing.T, projectID string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(StateDir(identity.Prod), 0o700))
	path := filepath.Join(StateDir(identity.Prod), projectID+".json")
	require.NoError(t, os.WriteFile(path, []byte("{oh no"), 0o600))
	return path
}

// A baseline that exists but does not parse is an error naming the
// file and the parse error, never "no baseline": a missing baseline
// makes the next start recreate the VM. The file stays where it is.
func TestReadStateSnapshot_Unparseable_IsAnError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := writeUnparseableBaseline(t, "junk")

	got, err := ReadStateSnapshot(identity.Prod, "junk")
	require.Error(t, err)
	assert.Nil(t, got)
	assert.Contains(t, err.Error(), path)
	assert.Contains(t, err.Error(), "invalid character")

	body, err := os.ReadFile(path)
	require.NoError(t, err, "the file is not moved")
	assert.Equal(t, "{oh no", string(body))
	entries, err := os.ReadDir(StateDir(identity.Prod))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "no copy is made")
}

func TestRemoveStateCfg_Idempotent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// Remove of missing is not an error.
	require.NoError(t, RemoveStateCfg(identity.Prod, "nope"))
	require.NoError(t, WriteStateSnapshot(identity.Prod, "x", StateSnapshot{
		Cfg: schema.Config{Project: schema.Project{Name: "x"}},
	}))
	require.NoError(t, RemoveStateCfg(identity.Prod, "x"))
	got, err := ReadStateSnapshot(identity.Prod, "x")
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestWriteStateSnapshot_Atomic(t *testing.T) {
	// A concurrent reader must never see a partial write. We assert
	// on the mechanism (temp file + rename) rather than the race
	// itself: after WriteStateSnapshot returns, no os.CreateTemp-style
	// temp file matching "<project-id>.json.*" lingers alongside
	// the final "<project-id>.json".
	t.Setenv("HOME", t.TempDir())
	cfg := schema.Config{Project: schema.Project{Name: "p"}}
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: cfg}))

	entries, err := os.ReadDir(StateDir(identity.Prod))
	require.NoError(t, err)
	require.Len(t, entries, 1, "expected exactly one file in state dir, got: %v", names(entries))
	assert.Equal(t, "p.json", entries[0].Name(),
		"only the final file should remain; os.CreateTemp temp files must have been renamed away")
}

func TestState_RejectsPathTraversal(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, id := range []string{"../evil", "foo/bar", "..", "foo\\bar"} {
		t.Run(id, func(t *testing.T) {
			require.Error(t, WriteStateSnapshot(identity.Prod, id, StateSnapshot{}))
			_, err := ReadStateSnapshot(identity.Prod, id)
			require.Error(t, err)
			require.Error(t, RemoveStateCfg(identity.Prod, id))
		})
	}
}

func TestStateSnapshot_SecretHashesRoundtrip(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	snap := StateSnapshot{
		Cfg:          schema.Config{Project: schema.Project{Name: "p"}},
		SecretHashes: map[string]string{"TOK": "abc123"},
	}
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", snap))

	read, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, read)
	assert.Equal(t, "abc123", read.SecretHashes["TOK"])
}

func TestStateSnapshotProxyVersionRoundTrips(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	want := StateSnapshot{Cfg: schema.Config{Project: schema.Project{Name: "p"}}, ProxyVersion: "abc123"}
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", want))
	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, "abc123", got.ProxyVersion)
}

func TestStateSnapshotMacCwdRoundTrips(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	want := StateSnapshot{
		Cfg:    schema.Config{Project: schema.Project{Name: "p"}},
		MacCwd: "/Users/dev/projects/p",
	}
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", want))
	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "/Users/dev/projects/p", got.MacCwd)
}

func TestStateSnapshotExpectedSessionLabelsRoundTrips(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	want := StateSnapshot{
		Cfg:                   schema.Config{Project: schema.Project{Name: "p"}},
		ExpectedSessionLabels: []string{"config-sync", "app", "pg-data"},
	}
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", want))
	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, []string{"config-sync", "app", "pg-data"}, got.ExpectedSessionLabels)
}

func names(entries []os.DirEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// The baseline keeps the config files its config was parsed from: a
// bundle refresh ships its devm.sh, and a template sourced from one of
// them re-renders from it.
func TestStateSnapshot_ConfigFilesRoundTrip(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	files := schema.ConfigFiles{DevmYAML: []byte("project:\n  name: p\n"), DevmSH: []byte("install() { true; }\n")}
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: schema.Config{Project: schema.Project{Name: "p"}, Files: files}}))
	got, err := ReadStateSnapshot(identity.Prod, "p")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, files, got.Cfg.Files)
}

package snapshot

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEntryDir_SiblingToVolumesMirror(t *testing.T) {
	ident := identity.Config{Name: "devm-test"}
	got, err := EntryDir(ident, "proj-xyz", "pg-data")
	require.NoError(t, err)
	want := filepath.Join(ident.RuntimeDir(), "proj-xyz", "snapshots", "pg-data")
	assert.Equal(t, want, got)
}

// TestEntryDir_RefusesAnythingButOneSafeSegment pins the data-layer
// guard: no entry or project name may build a path outside
// <RuntimeDir>/<project>/snapshots/.
func TestEntryDir_RefusesAnythingButOneSafeSegment(t *testing.T) {
	ident := identity.Config{Name: "devm-test"}
	for _, entry := range []string{"", "../../../../../Documents", "../approved-snapshot", "a/b", ".", "..", "/abs", "a\\b"} {
		_, err := EntryDir(ident, "proj", entry)
		assert.Error(t, err, "entry %q", entry)
	}
	for _, project := range []string{"", "..", ".", "a/b", "../x", "/abs"} {
		_, err := EntryDir(ident, project, "pg")
		assert.Error(t, err, "project %q", project)
	}
}

// TestReadMeta_RefusesTSThatIsNotATimestamp pins that ts is parsed
// before it becomes part of a path.
func TestReadMeta_RefusesTSThatIsNotATimestamp(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(filepath.Dir(dir), "secret")
	require.NoError(t, os.WriteFile(outside+".meta.json", []byte(`{"ts":"leaked"}`), 0o600))
	for _, ts := range []string{"../secret", "../../../../etc/passwd", "a/b", "", "2026-01-02T0304-05/../x"} {
		_, err := ReadMeta(dir, ts)
		assert.Error(t, err, "ts %q", ts)
	}
	_, err := ReadMeta(dir, "2026-01-02T0304-05")
	assert.NoError(t, err)
}

// mustEntryDir is EntryDir for names the test knows are valid.
func mustEntryDir(t testing.TB, ident identity.Config, projectID, entryName string) string {
	t.Helper()
	dir, err := EntryDir(ident, projectID, entryName)
	require.NoError(t, err)
	return dir
}

// TestCheckTS_OnlyTheCanonicalSpelling pins that a timestamp has one
// spelling: Go's parser also accepts a fractional-seconds tail, which
// would let one instant name several archives.
func TestCheckTS_OnlyTheCanonicalSpelling(t *testing.T) {
	assert.NoError(t, CheckTS("2026-01-02T0304-05"))
	for _, ts := range []string{"2026-01-02T0304-05.123", "2026-01-02T0304-05,9"} {
		assert.Error(t, CheckTS(ts), ts)
	}
	dir := t.TempDir()
	for _, n := range []string{"2026-01-02T0304-05.zst", "2026-01-02T0304-05,9.zst", "2026-01-02T0304-06.1.zst"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, n), nil, 0o600))
	}
	stamps, err := ListTimestamps(dir)
	require.NoError(t, err)
	assert.Equal(t, []string{"2026-01-02T0304-05"}, stamps)
	removed, err := Prune(dir, 1)
	require.NoError(t, err)
	assert.Empty(t, removed, "a non-canonical stamp is not an archive and is never counted or pruned")
}

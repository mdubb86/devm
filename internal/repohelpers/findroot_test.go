package repohelpers

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/mdubb86/devm/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFindDevmYAML_CwdIsProjectRoot(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"), []byte("project:\n  name: t\n"), 0o644))
	got, err := FindDevmYAML(dir)
	require.NoError(t, err)
	assert.Equal(t, dir, got)
}

func TestFindDevmYAML_CwdIsSubdir(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "devm.yaml"), []byte("project:\n  name: t\n"), 0o644))
	sub := filepath.Join(root, "src", "deep", "nested")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	got, err := FindDevmYAML(sub)
	require.NoError(t, err)
	assert.Equal(t, root, got)
}

func TestFindDevmYAML_NoYAMLAnywhere(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	_, err := FindDevmYAML(sub)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no devm.yaml found")
	assert.Contains(t, err.Error(), sub)
}

func TestFindDevmYAML_StopsAtFilesystemRoot(t *testing.T) {
	// Starting at "/" with no devm.yaml there must not loop forever.
	_, err := FindDevmYAML("/")
	require.Error(t, err)
}

func TestFindDevmYAML_HonorsFirstYAMLFound(t *testing.T) {
	// Nested projects: the innermost devm.yaml wins.
	outer := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outer, "devm.yaml"), []byte("project:\n  name: outer\n"), 0o644))
	inner := filepath.Join(outer, "sub")
	require.NoError(t, os.MkdirAll(inner, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(inner, "devm.yaml"), []byte("project:\n  name: inner\n"), 0o644))
	sub := filepath.Join(inner, "deeper")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	got, err := FindDevmYAML(sub)
	require.NoError(t, err)
	assert.Equal(t, inner, got, "innermost devm.yaml must win")
}

func TestFindDevmYAML_NoYAMLIsErrNoConfig(t *testing.T) {
	_, err := FindDevmYAML(t.TempDir())
	require.ErrorIs(t, err, config.ErrNoConfig)
}

// TestFindDevmYAML_DanglingSymlinkIsFound: a devm.yaml entry that
// exists but points nowhere is a broken project, not an absent one.
func TestFindDevmYAML_DanglingSymlinkIsFound(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "devm.yaml")))
	got, err := FindDevmYAML(dir)
	require.NoError(t, err)
	assert.Equal(t, dir, got)
}

// TestFindDevmYAML_UnsearchableParentIsNotErrNoConfig: when a parent
// cannot be searched, devm cannot tell whether it holds a devm.yaml,
// so the walk fails with that error instead of reporting "absent".
func TestFindDevmYAML_UnsearchableParentIsNotErrNoConfig(t *testing.T) {
	parent := t.TempDir()
	sub := filepath.Join(parent, "sub")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(parent, "devm.yaml"), []byte("project:\n  name: p\n"), 0o644))
	require.NoError(t, os.Chmod(parent, 0o600))
	t.Cleanup(func() { os.Chmod(parent, 0o755) })

	_, err := FindDevmYAML(sub)
	require.Error(t, err)
	assert.NotErrorIs(t, err, config.ErrNoConfig)
	assert.ErrorIs(t, err, fs.ErrPermission)
}

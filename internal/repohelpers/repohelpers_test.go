package repohelpers

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mdubb86/devm/internal/gittest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeRepoWithOrigin(t *testing.T, origin string) string {
	t.Helper()
	gittest.Isolate(t)
	dir := t.TempDir()
	gittest.Run(t, dir, "init", "-q")
	gittest.Run(t, dir, "remote", "add", "origin", origin)
	return dir
}

func TestDeriveRepoURL_OK(t *testing.T) {
	dir := makeRepoWithOrigin(t, "https://github.com/me/foo.git")
	got, err := DeriveRepoURL(dir)
	require.NoError(t, err)
	assert.Equal(t, "https://github.com/me/foo.git", got)
}

func TestDeriveRepoURL_NotAGitRepo(t *testing.T) {
	gittest.Isolate(t)
	dir := t.TempDir()
	_, err := DeriveRepoURL(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "run inside a git repo")
}

func TestDeriveRepoURL_NoOriginRemote(t *testing.T) {
	gittest.Isolate(t)
	dir := t.TempDir()
	gittest.Run(t, dir, "init", "-q")
	_, err := DeriveRepoURL(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no `origin` remote")
}

func TestDeriveRepoURL_TrimTrailing(t *testing.T) {
	dir := makeRepoWithOrigin(t, "git@github.com:me/foo.git")
	got, err := DeriveRepoURL(dir)
	require.NoError(t, err)
	assert.False(t, strings.HasSuffix(got, "\n"))
	assert.Equal(t, "git@github.com:me/foo.git", got)
}

func TestPrimaryVolumeName(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"/Users/me/projects/sewtrue", "sewtrue"},
		{"/Users/me/projects/sewtrue/", "sewtrue"},
		{"/tmp/foo", "foo"},
	}
	for _, tc := range cases {
		got := PrimaryVolumeName(tc.in)
		assert.Equal(t, tc.want, got, "input %q", tc.in)
	}
}

func TestPrimaryVolumeName_UsesFilepathBase(t *testing.T) {
	// Sanity: our helper is just filepath.Base semantics.
	got := PrimaryVolumeName(filepath.Join("/x", "y", "z"))
	assert.Equal(t, "z", got)
}

// A .git that exists but cannot be checked (here: permission denied) is
// an I/O failure, not the user's missing checkout, so it is not a
// NoOriginError.
func TestDeriveRepoURL_UnreadableCheckoutIsNotNoOrigin(t *testing.T) {
	gittest.Isolate(t)
	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	require.NoError(t, os.Mkdir(repo, 0o755))
	require.NoError(t, os.Chmod(parent, 0o000))
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })

	_, err := DeriveRepoURL(repo)
	require.Error(t, err)
	var noOrigin *NoOriginError
	assert.False(t, errors.As(err, &noOrigin), "got %v", err)
}

func TestDeriveRepoURL_MissingCheckoutIsNoOrigin(t *testing.T) {
	gittest.Isolate(t)
	_, err := DeriveRepoURL(t.TempDir())
	var noOrigin *NoOriginError
	assert.True(t, errors.As(err, &noOrigin), "got %v", err)
}

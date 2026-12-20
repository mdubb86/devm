package release

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SelfPath names the running binary's file, through any symlink.
func TestSelfPath(t *testing.T) {
	got := SelfPath()
	require.NotEmpty(t, got)
	assert.True(t, filepath.IsAbs(got), got)
	info, err := os.Lstat(got)
	require.NoError(t, err)
	assert.Zero(t, info.Mode()&os.ModeSymlink, "%s is a symlink", got)
	exe, err := os.Executable()
	require.NoError(t, err)
	same, err := os.Stat(exe)
	require.NoError(t, err)
	assert.True(t, os.SameFile(info, same), "%s is not %s", got, exe)
}

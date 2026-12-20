package host

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/mdubb86/devm/internal/identity"
)

func TestSocketPath_ContainsAppSupport(t *testing.T) {
	got := identity.Prod.SocketPath()
	assert.Contains(t, got, "Library/Application Support/devm/")
	assert.True(t, strings.HasSuffix(got, "devm.sock"),
		"socket path should end with devm.sock; got %q", got)
}

func TestMutagenSSHDir_UnderRuntimeDir(t *testing.T) {
	got := MutagenSSHDir(identity.Prod)
	assert.Equal(t, filepath.Join(identity.Prod.RuntimeDir(), MutagenSSHDirName), got)
	assert.True(t, strings.HasSuffix(got, "mutagen-ssh-dir"))
}

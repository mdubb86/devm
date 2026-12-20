package mutagen

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLinuxArm64Agent_ReturnsBinaryBytes(t *testing.T) {
	body, err := LinuxArm64Agent()
	require.NoError(t, err)
	require.Greater(t, len(body), 1_000_000,
		"agent binary should be several MB, not a stub or error message")
	// ELF magic: linux/arm64 binaries start with 0x7F 'E' 'L' 'F'.
	assert.Equal(t, byte(0x7F), body[0])
	assert.Equal(t, byte('E'), body[1])
	assert.Equal(t, byte('L'), body[2])
	assert.Equal(t, byte('F'), body[3])
}

// The guest's agent is a build-time copy of the agents tarball's
// linux_arm64 entry; both embeds come from the same mutagen release.
func TestLinuxArm64Agent_IsTheTarballsLinuxArm64Entry(t *testing.T) {
	got, err := LinuxArm64Agent()
	require.NoError(t, err)

	gz, err := gzip.NewReader(bytes.NewReader(mutagenAgentsTarGz))
	require.NoError(t, err)
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		require.NotEqual(t, io.EOF, err, "the agents tarball has no linux_arm64 entry")
		require.NoError(t, err)
		if hdr.Name != "linux_arm64" {
			continue
		}
		want, err := io.ReadAll(tr)
		require.NoError(t, err)
		assert.True(t, bytes.Equal(want, got), "embedded linux_arm64 agent differs from the tarball's")
		return
	}
}

package setsidshim

import (
	"bytes"
	"compress/gzip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The extraction sidecar is the sha256 of the gzip blob, so the blob
// must be a pure function of the shim source. gzip records the input
// file's name and mtime unless run with -n, and the build gzips a
// mktemp file, so both would differ on every build.
func TestEmbeddedBlob_GzipHeaderHasNoNameOrMtime(t *testing.T) {
	zr, err := gzip.NewReader(bytes.NewReader(setsidShimGz))
	require.NoError(t, err)
	assert.Empty(t, zr.Header.Name, "gzip header stores the input file name; build with gzip -n")
	assert.True(t, zr.Header.ModTime.IsZero(), "gzip header stores mtime %v; build with gzip -n", zr.Header.ModTime)
}

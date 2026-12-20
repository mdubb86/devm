package helper

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The sidecar written next to the extracted helper is the sha256 of the
// gzip blob, so the blob must be a pure function of the helper source:
// a rebuild from the same source must reproduce the hash the installed
// devm embeds. gzip records the input file's name and mtime unless run
// with -n, and the build gzips a mktemp file, so both would differ on
// every build.
func TestEmbeddedBlob_GzipHeaderHasNoNameOrMtime(t *testing.T) {
	zr, err := gzip.NewReader(bytes.NewReader(devmHelperGz))
	require.NoError(t, err)
	assert.Empty(t, zr.Header.Name, "gzip header stores the input file name; build with gzip -n")
	assert.True(t, zr.Header.ModTime.IsZero(), "gzip header stores mtime %v; build with gzip -n", zr.Header.ModTime)
}

// The build recipes that produce embedded gzip blobs live in the
// justfile and, mirrored, in .goreleaser.yaml. Every one of them must
// pass -n so the blobs are reproducible.
func TestBuildRecipes_GzipWithoutNameOrMtime(t *testing.T) {
	gzipCall := regexp.MustCompile(`gzip(\s+-[a-zA-Z]+)+`)
	for _, name := range []string{"justfile", ".goreleaser.yaml"} {
		b, err := os.ReadFile(filepath.Join("..", "..", name))
		require.NoError(t, err)
		calls := gzipCall.FindAllString(string(b), -1)
		require.NotEmpty(t, calls, "%s has no gzip calls; this test is looking in the wrong place", name)
		for _, call := range calls {
			assert.Regexp(t, `\s-n\b`, call, "%s: %q must pass -n", name, call)
		}
	}
}

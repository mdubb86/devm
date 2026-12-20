package mutagen

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnsure_ExtractsBinaryAndSidecar(t *testing.T) {
	dir := t.TempDir()
	got, err := ensure(dir)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "bin", "mutagen"), got)

	info, err := os.Stat(got)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0755), info.Mode().Perm())

	sidecar, err := os.ReadFile(filepath.Join(dir, "bin", "mutagen.sha256"))
	require.NoError(t, err)
	assert.Equal(t, EmbeddedSha256(), string(sidecar))
}

func TestEnsure_IsIdempotentOnShaMatch(t *testing.T) {
	dir := t.TempDir()
	_, err := ensure(dir)
	require.NoError(t, err)
	first, err := os.Stat(filepath.Join(dir, "bin", "mutagen"))
	require.NoError(t, err)

	_, err = ensure(dir)
	require.NoError(t, err)
	second, err := os.Stat(filepath.Join(dir, "bin", "mutagen"))
	require.NoError(t, err)

	// idempotent: no re-extract => same mtime (nanoseconds should match)
	assert.Equal(t, first.ModTime().UnixNano(), second.ModTime().UnixNano())
}

func TestEnsure_ReExtractsOnShaMismatch(t *testing.T) {
	dir := t.TempDir()
	_, err := ensure(dir)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bin", "mutagen.sha256"), []byte("garbage"), 0644))

	_, err = ensure(dir)
	require.NoError(t, err)
	sidecar, err := os.ReadFile(filepath.Join(dir, "bin", "mutagen.sha256"))
	require.NoError(t, err)
	assert.Equal(t, EmbeddedSha256(), string(sidecar))
}

// observeRefusals replaces refuseRealBinary, which would end this test
// binary, with one that records each refusal.
func observeRefusals(t *testing.T) *[]error {
	t.Helper()
	var refused []error
	prev := refuseRealBinary
	refuseRealBinary = func(err error) { refused = append(refused, err) }
	t.Cleanup(func() { refuseRealBinary = prev })
	return &refused
}

// A test never gets the real mutagen binary from Ensure: running it
// starts a real mutagen daemon that outlives the test. Ensure refuses to
// extract it, and refuses a runtime dir that already holds it, through
// refuseRealBinary, which a caller cannot swallow.
func TestEnsure_RefusesTheRealBinaryInATest(t *testing.T) {
	refused := observeRefusals(t)
	t.Run("extract", func(t *testing.T) {
		dir := t.TempDir()
		_, err := Ensure(dir)
		require.ErrorIs(t, err, ErrRealBinaryInTest)
		assert.NoFileExists(t, filepath.Join(dir, "bin", "mutagen"))
	})
	t.Run("already extracted", func(t *testing.T) {
		dir := t.TempDir()
		_, err := ensure(dir)
		require.NoError(t, err)
		_, err = Ensure(dir)
		require.ErrorIs(t, err, ErrRealBinaryInTest)
	})
	require.Len(t, *refused, 2)
	for _, err := range *refused {
		assert.ErrorIs(t, err, ErrRealBinaryInTest)
	}
}

// A fake placed where Ensure looks, with the sidecar Ensure checks, is
// what Ensure returns.
func TestEnsure_ReturnsAFakeInATest(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	require.NoError(t, os.MkdirAll(bin, 0o755))
	fake := filepath.Join(bin, "mutagen")
	require.NoError(t, os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	require.NoError(t, os.WriteFile(fake+".sha256", []byte(EmbeddedSha256()), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "mutagen-agents.tar.gz"), nil, 0o644))

	refused := observeRefusals(t)
	got, err := Ensure(dir)
	require.NoError(t, err)
	assert.Equal(t, fake, got)
	assert.Empty(t, *refused)
}

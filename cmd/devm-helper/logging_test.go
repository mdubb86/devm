package main

import (
	"bytes"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// restoreLogging puts back the slog default and the log package's
// output, flags and prefix, which logToStore replaces process-wide.
func restoreLogging(t *testing.T) {
	t.Helper()
	prev, out, flags, prefix := slog.Default(), log.Writer(), log.Flags(), log.Prefix()
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(out)
		log.SetFlags(flags)
		log.SetPrefix(prefix)
	})
}

func TestParseArgs(t *testing.T) {
	store, err := parseArgs(nil)
	require.NoError(t, err)
	assert.Nil(t, store, "no flag: log to stderr")

	store, err = parseArgs([]string{"--log-store", "/Users/alice/Library/Logs/devm/store/helper"})
	require.NoError(t, err)
	require.NotNil(t, store)
	assert.Equal(t, "/Users/alice/Library/Logs/devm/store/helper", *store)

	for _, bad := range [][]string{
		{"--log-store", ""},
		{"--log-store"},
		{"--nope", "x"},
		{"stray"},
	} {
		_, err := parseArgs(bad)
		assert.Error(t, err, "args %q", bad)
	}
}

// A store that cannot be opened leaves the helper logging to stderr.
func TestLogToStore_FailureKeepsStderr(t *testing.T) {
	restoreLogging(t)
	var stderr bytes.Buffer
	log.SetOutput(&stderr)
	notADir := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(notADir, nil, 0o600))

	_, err := logToStore(filepath.Join(notADir, "helper"))
	require.Error(t, err)

	log.Printf("still here")
	assert.Contains(t, stderr.String(), "still here", "logging stays on stderr")
}

package installer

import (
	"bytes"
	"context"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/daemonlog"
)

// A line logged after the store closes, as the rest of shutdown does,
// goes to stderr rather than failing against the closed store.
func TestOpenDaemonLog_LogsAfterCloseReachStderr(t *testing.T) {
	prev, out, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(out)
		log.SetFlags(flags)
	})
	dir := t.TempDir()

	closeLog, err := openDaemonLog(dir)
	require.NoError(t, err)
	daemonlog.Infof(context.Background(), "serve: running")

	stderr := captureStderr(t, func() {
		require.NoError(t, closeLog())
		daemonlog.Infof(context.Background(), "serve: stopped")
	})

	assert.NotContains(t, stderr, "log store write failed")
	assert.Contains(t, stderr, `"msg":"serve: stopped"`)
	stored, err := os.ReadFile(filepath.Join(dir, "00000001.jsonl"))
	require.NoError(t, err)
	assert.Contains(t, string(stored), `"msg":"serve: running"`)
	assert.NotContains(t, string(stored), "serve: stopped")
}

// captureStderr runs fn with os.Stderr swapped for a pipe and returns
// what fn wrote to it. The pipe is drained while fn runs, so a large
// write cannot block on a full pipe.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stderr = w
	t.Cleanup(func() { os.Stderr = orig })
	var buf bytes.Buffer
	copied := make(chan error, 1)
	go func() {
		_, err := io.Copy(&buf, r)
		copied <- err
	}()

	fn()

	os.Stderr = orig
	require.NoError(t, w.Close())
	require.NoError(t, <-copied)
	require.NoError(t, r.Close())
	return buf.String()
}

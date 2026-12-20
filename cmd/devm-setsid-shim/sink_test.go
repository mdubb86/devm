package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/logstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A store that stops taking writes is reported once, not once per
// line, and again once it takes them again. Each line rotates to a new
// segment, which a directory already holding the next segment's name
// refuses.
func TestStoreSink_ReportsTheFirstOfARunOfFailures(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	w, err := logstore.OpenWriterWith(dir, logstore.Options{
		Limits:  logstore.Limits{SegmentBytes: 1, TotalBytes: 1 << 20, MaxAge: time.Hour},
		DirMode: 0o700, FileMode: 0o600,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	s := &storeSink{w: w}

	stderr := captureStderr(t)
	write := func(msg string) {
		line := `{"time":"2026-12-16T00:00:00Z","level":"INFO","msg":"` + msg + `","source":"s"}` + "\n"
		n, err := s.Write([]byte(line))
		require.NoError(t, err)
		require.Equal(t, len(line), n)
	}
	write("one")
	blocker := filepath.Join(dir, "00000002.jsonl")
	require.NoError(t, os.Mkdir(blocker, 0o700))
	write("two")
	write("three")
	require.NoError(t, os.Remove(blocker))
	write("four")

	got := stderr()
	assert.Regexp(t, `\Adevm-setsid-shim: logstore: .*; reporting no further failures until a write succeeds\n`+
		`devm-setsid-shim: log store writes are succeeding again\n\z`, got)

	records, _, err := logstore.Since(dir, time.Time{}, nil)
	require.NoError(t, err)
	var msgs []string
	for _, r := range records {
		msgs = append(msgs, r.Msg)
	}
	assert.Equal(t, []string{"one", "four"}, msgs)
}

// captureStderr points os.Stderr at a pipe until the returned function
// is called, which returns what was written.
func captureStderr(t *testing.T) func() string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	orig := os.Stderr
	os.Stderr = w
	t.Cleanup(func() { os.Stderr = orig })
	out := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		out <- string(b)
	}()
	return func() string {
		os.Stderr = orig
		_ = w.Close()
		return <-out
	}
}

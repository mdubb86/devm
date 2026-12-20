package daemonlog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/logstore"
)

// restoreLogging puts back the slog default and the log package's
// output and flags, which Install replaces process-wide.
func restoreLogging(t *testing.T) {
	t.Helper()
	prev, out, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(out)
		log.SetFlags(flags)
	})
}

func TestHandler_RecordShape(t *testing.T) {
	restoreLogging(t)
	var buf bytes.Buffer
	Install(&buf, "daemon")

	ctx := context.Background()
	Infof(ctx, "x: %s", "one")
	Warnf(ctx, "x: %s", "two")
	Errorf(ctx, "x: %s", "three")
	slog.InfoContext(WithProject(context.Background(), "web"), "x: four")

	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	require.Len(t, lines, 4, "got %q", buf.String())
	wantLevel := []string{"INFO", "WARN", "ERROR", "INFO"}
	wantMsg := []string{"x: one", "x: two", "x: three", "x: four"}
	for i, line := range lines {
		rec, err := logstore.ParseRecord([]byte(line))
		require.NoError(t, err, "line %d: %s", i, line)
		assert.Equal(t, "daemon", rec.Source, "line %d", i)
		assert.Equal(t, wantLevel[i], rec.Level, "line %d", i)
		assert.Equal(t, wantMsg[i], rec.Msg, "line %d", i)
		if i == 2 {
			assert.Contains(t, rec.Stack, "goroutine", "line %d", i)
		} else {
			assert.Empty(t, rec.Stack, "line %d", i)
		}
		if i == 3 {
			assert.Equal(t, "web", rec.Project, "line %d", i)
		} else {
			assert.Empty(t, rec.Project, "line %d", i)
		}
		assert.Empty(t, rec.Attrs, "line %d", i)
	}
}

// Each level carries the project its context is bound to, and a record
// whose context has none carries no project key at all.
func TestLevels_ProjectFromContext(t *testing.T) {
	restoreLogging(t)
	var buf bytes.Buffer
	Install(&buf, "daemon")

	bound := WithProject(context.Background(), "web")
	unbound := context.Background()
	Infof(bound, "x: one")
	Warnf(bound, "x: two")
	Errorf(bound, "x: three")
	Infof(unbound, "x: four")
	Warnf(unbound, "x: five")
	Errorf(unbound, "x: six")

	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	require.Len(t, lines, 6, "got %q", buf.String())
	wantLevel := []string{"INFO", "WARN", "ERROR", "INFO", "WARN", "ERROR"}
	for i, line := range lines {
		rec, err := logstore.ParseRecord([]byte(line))
		require.NoError(t, err, "line %d: %s", i, line)
		assert.Equal(t, wantLevel[i], rec.Level, "line %d", i)
		if i < 3 {
			assert.Equal(t, "web", rec.Project, "line %d", i)
			assert.Equal(t, 1, strings.Count(line, `"project":`), "line %d: %s", i, line)
		} else {
			assert.NotContains(t, line, `"project"`, "line %d", i)
		}
		if wantLevel[i] == "ERROR" {
			assert.Contains(t, rec.Stack, "goroutine", "line %d", i)
		} else {
			assert.Empty(t, rec.Stack, "line %d", i)
		}
	}
}

func TestHandler_OneLineRoundTrip(t *testing.T) {
	restoreLogging(t)
	var buf bytes.Buffer
	Install(&buf, "daemon")

	msg := "a\nb \"q\" é"
	slog.Info(msg)

	out := buf.String()
	require.True(t, strings.HasSuffix(out, "\n"), "got %q", out)
	assert.Equal(t, 1, strings.Count(out, "\n"), "got %q", out)
	rec, err := logstore.ParseRecord([]byte(strings.TrimSuffix(out, "\n")))
	require.NoError(t, err)
	assert.Equal(t, msg, rec.Msg)
}

// storeWriter fails every write with err after taking n bytes (n < 0:
// the whole line, as a store whose line landed but whose sweep failed).
type storeWriter struct {
	n   int
	err error
}

func (s storeWriter) Write(p []byte) (int, error) {
	if s.n < 0 {
		return len(p), s.err
	}
	return s.n, s.err
}

// stderrOf runs fn with os.Stderr swapped for a pipe and returns what
// fn wrote to it. The pipe is drained while fn runs, so a write larger
// than the pipe's buffer cannot block fn.
func stderrOf(t *testing.T, fn func()) string {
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

func TestStderrOf_LargerThanPipeBuffer(t *testing.T) {
	big := strings.Repeat("x", 256<<10)
	out := stderrOf(t, func() { fmt.Fprint(os.Stderr, big) })
	assert.Len(t, out, len(big))
}

func TestHandler_WriteFailureReachesStderr(t *testing.T) {
	restoreLogging(t)
	Install(storeWriter{n: 0, err: errors.New("disk full")}, "daemon")

	out := stderrOf(t, func() { Infof(context.Background(), "x: the store is gone") })

	assert.Contains(t, out, "daemonlog: log store write failed: disk full")
	assert.Contains(t, out, "x: the store is gone")
}

func TestHandler_SweepFailureReachesStderrWithoutLine(t *testing.T) {
	restoreLogging(t)
	Install(storeWriter{n: -1, err: errors.New("sweep: permission denied")}, "daemon")

	out := stderrOf(t, func() { Infof(context.Background(), "x: landed in the store") })

	assert.Equal(t, "daemonlog: log store sweep failed: sweep: permission denied\n", out)
}

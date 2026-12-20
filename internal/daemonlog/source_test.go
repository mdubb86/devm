package daemonlog

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/logstore"
)

// records parses every JSON line in buf and checks each carries the
// source key exactly once.
func records(t *testing.T, buf *bytes.Buffer) []logstore.Record {
	t.Helper()
	out := strings.TrimSuffix(buf.String(), "\n")
	if out == "" {
		return nil
	}
	var recs []logstore.Record
	for i, line := range strings.Split(out, "\n") {
		assert.Equal(t, 1, strings.Count(line, `"source":`), "line %d: %.200s", i, line)
		rec, err := logstore.ParseRecord([]byte(line))
		require.NoError(t, err, "line %d: %.200s", i, line)
		recs = append(recs, rec)
	}
	return recs
}

func TestSource_RecordShape(t *testing.T) {
	restoreLogging(t)
	var buf bytes.Buffer
	Install(&buf, "daemon")

	Source("vm", "web").Info("booted")
	Source("mutagen", "").Info("synced")
	Infof(context.Background(), "x: still the daemon")

	recs := records(t, &buf)
	require.Len(t, recs, 3)
	assert.Equal(t, "vm", recs[0].Source)
	assert.Equal(t, "web", recs[0].Project)
	assert.Equal(t, "INFO", recs[0].Level)
	assert.Equal(t, "booted", recs[0].Msg)
	assert.Empty(t, recs[0].Attrs)
	assert.Equal(t, "mutagen", recs[1].Source)
	assert.Empty(t, recs[1].Project)
	assert.NotContains(t, string(recs[1].Raw), `"project"`)
	assert.Equal(t, "daemon", recs[2].Source)
}

func TestSource_BoundProjectWinsOverContext(t *testing.T) {
	restoreLogging(t)
	var buf bytes.Buffer
	Install(&buf, "daemon")

	ctx := WithProject(context.Background(), "api")
	Source("vm", "web").InfoContext(ctx, "bound wins")
	Source("mutagen", "").InfoContext(ctx, "context fills in")

	recs := records(t, &buf)
	require.Len(t, recs, 2)
	assert.Equal(t, 1, strings.Count(string(recs[0].Raw), `"project":`), "%s", recs[0].Raw)
	assert.Equal(t, "web", recs[0].Project)
	assert.Equal(t, 1, strings.Count(string(recs[1].Raw), `"project":`), "%s", recs[1].Raw)
	assert.Equal(t, "api", recs[1].Project)
}

// A project attr added inside a group is the group's: the record still
// carries the context's project at the top level, once.
func TestSource_ProjectInsideGroupIsNotBound(t *testing.T) {
	restoreLogging(t)
	var buf bytes.Buffer
	Install(&buf, "daemon")

	ctx := WithProject(context.Background(), "api")
	Source("mutagen", "").WithGroup("g").With("project", "x").InfoContext(ctx, "grouped", "k", "v")

	recs := records(t, &buf)
	require.Len(t, recs, 1)
	assert.Equal(t, "api", recs[0].Project)
	assert.Equal(t, map[string]any{"project": "x", "k": "v"}, recs[0].Attrs["g"], "%s", recs[0].Raw)
	assert.Equal(t, 2, strings.Count(string(recs[0].Raw), `"project":`), "%s", recs[0].Raw)
}

func TestSource_UnderTestCapture(t *testing.T) {
	restoreLogging(t)
	var buf bytes.Buffer
	SetOutput(&buf)

	Source("vm", "web").Info("booted")

	assert.Equal(t, "booted\n", buf.String())
}

func TestLineWriter_AssemblesLinesAcrossWrites(t *testing.T) {
	restoreLogging(t)
	var buf bytes.Buffer
	Install(&buf, "daemon")
	w := LineWriter("vm", "web")

	for _, p := range []string{"first ha", "lf", "\n", "second\nthi", "rd\n"} {
		n, err := io.WriteString(w, p)
		require.NoError(t, err)
		require.Equal(t, len(p), n)
	}

	recs := records(t, &buf)
	require.Len(t, recs, 3)
	for i, want := range []string{"first half", "second", "third"} {
		assert.Equal(t, want, recs[i].Msg)
		assert.Equal(t, "vm", recs[i].Source)
		assert.Equal(t, "web", recs[i].Project)
		assert.Equal(t, "INFO", recs[i].Level)
	}
	require.NoError(t, w.Close())
	assert.Len(t, records(t, &buf), 3, "Close with no partial line writes nothing")
}

func TestLineWriter_ClassifiesSoftnet(t *testing.T) {
	restoreLogging(t)
	var buf bytes.Buffer
	Install(&buf, "daemon")
	w := LineWriter("vm", "web")

	_, err := io.WriteString(w, "[soft")
	require.NoError(t, err)
	_, err = io.WriteString(w, "net] dhcp lease\n[softnet]no space\nkernel: up\n")
	require.NoError(t, err)

	recs := records(t, &buf)
	require.Len(t, recs, 3)
	assert.Equal(t, "softnet", recs[0].Source)
	assert.Equal(t, "dhcp lease", recs[0].Msg)
	assert.Equal(t, "web", recs[0].Project)
	assert.Equal(t, "vm", recs[1].Source)
	assert.Equal(t, "[softnet]no space", recs[1].Msg)
	assert.Equal(t, "vm", recs[2].Source)
	assert.Equal(t, "kernel: up", recs[2].Msg)
}

func TestLineWriter_SoftnetPrefixOnlyForVM(t *testing.T) {
	restoreLogging(t)
	var buf bytes.Buffer
	Install(&buf, "daemon")
	w := LineWriter("iron-proxy", "web")

	_, err := io.WriteString(w, "[softnet] not mine\n")
	require.NoError(t, err)

	recs := records(t, &buf)
	require.Len(t, recs, 1)
	assert.Equal(t, "iron-proxy", recs[0].Source)
	assert.Equal(t, "[softnet] not mine", recs[0].Msg)
}

func TestLineWriter_SplitsLongLine(t *testing.T) {
	restoreLogging(t)
	var buf bytes.Buffer
	Install(&buf, "daemon")
	w := LineWriter("vm", "web")

	chunks := []string{
		"[softnet] " + strings.Repeat("a", logstore.MaxLinePiece-len("[softnet] ")),
		strings.Repeat("b", logstore.MaxLinePiece),
		strings.Repeat("c", logstore.MaxLinePiece),
	}
	// pexec writes the line and its newline separately.
	_, err := io.WriteString(w, strings.Join(chunks, ""))
	require.NoError(t, err)
	_, err = io.WriteString(w, "\n")
	require.NoError(t, err)
	_, err = io.WriteString(w, "after\n")
	require.NoError(t, err)

	recs := records(t, &buf)
	require.Len(t, recs, 4)
	assert.Equal(t, strings.TrimPrefix(chunks[0], "[softnet] "), recs[0].Msg)
	assert.Empty(t, recs[0].Attrs)
	for i := 1; i < 3; i++ {
		assert.Equal(t, chunks[i], recs[i].Msg, "record %d", i)
		assert.Equal(t, map[string]any{"continued": true}, recs[i].Attrs, "record %d", i)
	}
	for i := 0; i < 3; i++ {
		assert.Equal(t, "softnet", recs[i].Source, "record %d keeps its line's source", i)
	}
	assert.Equal(t, "after", recs[3].Msg)
	assert.Equal(t, "vm", recs[3].Source)
	assert.Empty(t, recs[3].Attrs)
}

// LineWriterLevel logs every line, each piece of a split one included,
// at its level.
func TestLineWriterLevel_LogsAtItsLevel(t *testing.T) {
	restoreLogging(t)
	var buf bytes.Buffer
	Install(&buf, "daemon")
	w := LineWriterLevel(slog.LevelError, "iron-proxy", "web")

	_, err := io.WriteString(w, "store failed\n"+strings.Repeat("x", logstore.MaxLinePiece+1)+"\n")
	require.NoError(t, err)

	recs := records(t, &buf)
	require.Len(t, recs, 3)
	for i, r := range recs {
		assert.Equal(t, "ERROR", r.Level, "record %d", i)
		assert.Equal(t, "iron-proxy", r.Source, "record %d", i)
		assert.Equal(t, "web", r.Project, "record %d", i)
	}
	assert.Equal(t, "store failed", recs[0].Msg)
	assert.Equal(t, map[string]any{"continued": true}, recs[2].Attrs)
}

func TestLineWriter_SplitKeepsCharactersWhole(t *testing.T) {
	restoreLogging(t)
	var buf bytes.Buffer
	Install(&buf, "daemon")
	w := LineWriter("mutagen", "")

	// "é" is two bytes; the 1 MiB boundary falls between them.
	line := strings.Repeat("a", logstore.MaxLinePiece-1) + "é" + "tail"
	_, err := io.WriteString(w, line+"\n")
	require.NoError(t, err)

	recs := records(t, &buf)
	require.Len(t, recs, 2)
	assert.Equal(t, strings.Repeat("a", logstore.MaxLinePiece-1), recs[0].Msg)
	assert.Equal(t, "étail", recs[1].Msg)
}

func TestLineWriter_CloseFlushesPartialLine(t *testing.T) {
	restoreLogging(t)
	var buf bytes.Buffer
	Install(&buf, "daemon")
	w := LineWriter("vm", "web")

	_, err := io.WriteString(w, "done\n[softnet] no newline")
	require.NoError(t, err)
	require.Len(t, records(t, &buf), 1)
	require.NoError(t, w.Close())

	recs := records(t, &buf)
	require.Len(t, recs, 2)
	assert.Equal(t, "softnet", recs[1].Source)
	assert.Equal(t, "no newline", recs[1].Msg)

	_, err = io.WriteString(w, "late\n")
	require.ErrorIs(t, err, errLineWriterClosed)
	assert.Len(t, records(t, &buf), 2)
}

// pexec writes a child's stdout and stderr from two goroutines.
func TestLineWriter_ConcurrentWriters(t *testing.T) {
	restoreLogging(t)
	var buf bytes.Buffer
	Install(&buf, "daemon")
	w := LineWriter("vm", "web")

	var wg sync.WaitGroup
	for _, name := range []string{"out", "err"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				_, _ = io.WriteString(w, name+"\n")
			}
		}()
	}
	wg.Wait()
	require.NoError(t, w.Close())

	recs := records(t, &buf)
	require.Len(t, recs, 400)
	counts := map[string]int{}
	for _, r := range recs {
		counts[r.Msg]++
	}
	assert.Equal(t, map[string]int{"out": 200, "err": 200}, counts)
}

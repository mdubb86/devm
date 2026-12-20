package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/logstore"
)

func TestParseSince(t *testing.T) {
	now := time.Date(2026, 12, 15, 18, 0, 0, 0, time.Local)
	at := func(day, hour, min int) time.Time { return time.Date(2026, 12, day, hour, min, 0, 0, time.Local) }
	const usage = "use 30m, 2h, 1d, HH:MM or YYYY-MM-DD HH:MM"
	cases := []struct {
		in      string
		want    time.Time
		wantErr string
	}{
		{in: "30m", want: at(15, 17, 30)},
		{in: "2h", want: at(15, 16, 0)},
		{in: "1d", want: at(14, 18, 0)},
		{in: "09:15", want: at(15, 9, 15)},
		{in: "2026-12-14 09:15", want: at(14, 9, 15)},
		{in: "18:30", wantErr: "in the future"},
		{in: "2026-12-16 00:00", wantErr: "in the future"},
		{in: "30s", wantErr: usage},
		{in: "abc", wantErr: usage},
		{in: "9:15", wantErr: usage},
		{in: "2026-12-14", wantErr: usage},
		{in: "25:00", wantErr: usage},
		{in: "99999999999999d", wantErr: usage},
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			got, err := parseSince(c.in, now)
			if c.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), c.wantErr)
				return
			}
			require.NoError(t, err)
			assert.True(t, got.Equal(c.want), "got %s, want %s", got, c.want)
		})
	}
}

func TestFormatRecord(t *testing.T) {
	ts := time.Date(2026, 12, 15, 18, 22, 37, 123_000_000, time.Local)
	cases := []struct {
		name string
		r    logstore.Record
		want string
	}{
		{
			name: "project",
			r:    logstore.Record{Time: ts, Level: "INFO", Source: "daemon", Project: "web", Msg: "msg"},
			want: "2026-12-15 18:22:37.123 INFO  daemon web: msg",
		},
		{
			name: "no project",
			r:    logstore.Record{Time: ts, Level: "INFO", Source: "daemon", Msg: "msg"},
			want: "2026-12-15 18:22:37.123 INFO  daemon: msg",
		},
		{
			name: "stack",
			r:    logstore.Record{Time: ts, Level: "ERROR", Source: "daemon", Msg: "boom", Stack: "goroutine 1:\n\tmain.go:1\n"},
			want: "2026-12-15 18:22:37.123 ERROR daemon: boom\n    goroutine 1:\n    \tmain.go:1",
		},
		{
			name: "attributes sorted by key",
			r: logstore.Record{Time: ts, Level: "WARN", Source: "daemon", Msg: "msg",
				Attrs: map[string]any{"zeta": "z", "alpha": "1.50", "mid": true}},
			want: "2026-12-15 18:22:37.123 WARN  daemon: msg alpha=1.50 mid=true zeta=z",
		},
		{
			name: "non-string attributes as compact JSON",
			r: logstore.Record{Time: ts, Level: "INFO", Source: "daemon", Msg: "msg",
				Attrs: map[string]any{"obj": map[string]any{"a": json.Number("1"), "b": "<x>"}, "none": nil}},
			want: `2026-12-15 18:22:37.123 INFO  daemon: msg none=null obj={"a":1,"b":"<x>"}`,
		},
		{
			name: "escapes control characters",
			r:    logstore.Record{Time: ts, Level: "INFO", Source: "daemon", Msg: "a\x1b[2Jb"},
			want: "2026-12-15 18:22:37.123 INFO  daemon: a\\x1b[2Jb",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, formatRecord(c.r))
		})
	}
}

// writeStore writes lines to a new store named daemon under a new
// root, and returns the root.
func writeStore(t *testing.T, lines ...string) string {
	t.Helper()
	root := t.TempDir()
	appendStore(t, filepath.Join(root, "daemon"), lines...)
	return root
}

// appendStore writes lines to the store at dir, creating it if needed.
func appendStore(t *testing.T, dir string, lines ...string) {
	t.Helper()
	w, err := logstore.OpenWriter(dir, logstore.DefaultLimits)
	require.NoError(t, err)
	defer func() { require.NoError(t, w.Close()) }()
	for _, l := range lines {
		_, err := w.Write([]byte(l + "\n"))
		require.NoError(t, err)
	}
}

func recordLine(i int, source, project string) string {
	ts := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Second)
	p := ""
	if project != "" {
		p = fmt.Sprintf(`,"project":%q`, project)
	}
	return fmt.Sprintf(`{"time":%q,"level":"INFO","msg":"record %d","source":%q%s}`, ts.Format(time.RFC3339Nano), i, source, p)
}

func runLogs(t *testing.T, root string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := runLogsTo(only(root), &out, context.Background(), args...)
	return out.String(), err
}

// only is the places for stores under root alone: no helper root
// exists.
func only(root string) logPlaces {
	return logPlaces{StoreRoot: root, HelperRoot: root + ".no-helper", Group: "_devm"}
}

func runLogsTo(places logPlaces, out io.Writer, ctx context.Context, args ...string) error {
	cmd := newLogsCmd(func() logPlaces { return places })
	cmd.SetOut(out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(args)
	return cmd.ExecuteContext(ctx)
}

func outputLines(out string) []string {
	return strings.Split(strings.TrimSuffix(out, "\n"), "\n")
}

func TestLogs_LinesAndSinceExclusive(t *testing.T) {
	dir := writeStore(t, recordLine(1, "daemon", ""))
	_, err := runLogs(t, dir, "--lines", "5", "--since", "1h")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--lines and --since can't be used together")
}

func TestLogs_DefaultLast100(t *testing.T) {
	var lines []string
	for i := 1; i <= 150; i++ {
		lines = append(lines, recordLine(i, "daemon", ""))
	}
	dir := writeStore(t, lines...)
	out, err := runLogs(t, dir)
	require.NoError(t, err)
	got := outputLines(out)
	require.Len(t, got, 100)
	assert.True(t, strings.HasSuffix(got[0], ": record 51"), got[0])
	assert.True(t, strings.HasSuffix(got[99], ": record 150"), got[99])
}

func TestLogs_Filters(t *testing.T) {
	dir := writeStore(t,
		recordLine(1, "daemon", "a"),
		recordLine(2, "daemon", "b"),
		recordLine(3, "daemon", "c"),
		recordLine(4, "daemon", ""),
		recordLine(5, "helper", "a"),
		recordLine(6, "daemon", "a"),
	)
	out, err := runLogs(t, dir, "--project", "a", "--project", "b", "--source", "daemon")
	require.NoError(t, err)
	got := outputLines(out)
	require.Len(t, got, 3, out)
	assert.True(t, strings.HasSuffix(got[0], "daemon a: record 1"), got[0])
	assert.True(t, strings.HasSuffix(got[1], "daemon b: record 2"), got[1])
	assert.True(t, strings.HasSuffix(got[2], "daemon a: record 6"), got[2])
}

func TestLogs_Since(t *testing.T) {
	old := `{"time":"2000-01-01T00:00:00Z","level":"INFO","msg":"old","source":"daemon"}`
	recent := fmt.Sprintf(`{"time":%q,"level":"INFO","msg":"recent","source":"daemon"}`, time.Now().Add(-time.Minute).Format(time.RFC3339Nano))
	dir := writeStore(t, old, recent)
	out, err := runLogs(t, dir, "--since", "1h")
	require.NoError(t, err)
	got := outputLines(out)
	require.Len(t, got, 1, out)
	assert.True(t, strings.HasSuffix(got[0], ": recent"), got[0])
}

func TestLogs_JSON(t *testing.T) {
	a := `{"time":"2026-12-15T12:00:01Z","level":"INFO","msg":"one","source":"daemon","n":1.50}`
	b := `{"time":"2026-12-15T12:00:02Z","level":"ERROR","msg":"two","source":"daemon","stack":"x\n"}`
	dir := writeStore(t, a, b)
	out, err := runLogs(t, dir, "--json")
	require.NoError(t, err)
	assert.Equal(t, a+"\n"+b+"\n", out)
}

func TestLogs_NoStore(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	empty := t.TempDir()
	var out bytes.Buffer
	err := runLogsTo(logPlaces{StoreRoot: missing, HelperRoot: empty}, &out, context.Background())
	require.Error(t, err)
	assert.Equal(t, fmt.Sprintf("no logs yet in %s or %s: devm has not written any", missing, empty), err.Error())
}

// Every store under every root, merged by time: the daemon's and a
// project's proxy store under the user's root, the helper's under its
// own.
func TestLogs_MergesEveryStore(t *testing.T) {
	user, helper := t.TempDir(), t.TempDir()
	appendStore(t, filepath.Join(user, "daemon"), recordLine(1, "daemon", ""), recordLine(4, "vm", "web"))
	appendStore(t, filepath.Join(user, "web-proxy"), recordLine(2, "iron-proxy", "web"), recordLine(5, "iron-proxy", "web"))
	appendStore(t, filepath.Join(helper, "helper"), recordLine(3, "helper", ""))

	var out bytes.Buffer
	require.NoError(t, runLogsTo(logPlaces{StoreRoot: user, HelperRoot: helper}, &out, context.Background()))
	got := outputLines(out.String())
	require.Len(t, got, 5, out.String())
	for i, want := range []string{"daemon: record 1", "iron-proxy web: record 2", "helper: record 3", "vm web: record 4", "iron-proxy web: record 5"} {
		assert.True(t, strings.HasSuffix(got[i], want), "line %d: %s", i, got[i])
	}

	out.Reset()
	require.NoError(t, runLogsTo(logPlaces{StoreRoot: user, HelperRoot: helper}, &out, context.Background(), "--source", "iron-proxy", "--project", "web"))
	got = outputLines(out.String())
	require.Len(t, got, 2, out.String())
	assert.True(t, strings.HasSuffix(got[0], "iron-proxy web: record 2"), got[0])
	assert.True(t, strings.HasSuffix(got[1], "iron-proxy web: record 5"), got[1])
}

// signalBuffer is a buffer that reports each write on wrote.
type signalBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	wrote chan struct{}
}

func (b *signalBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.buf.Write(p)
	select {
	case b.wrote <- struct{}{}:
	default:
	}
	return n, err
}

func (b *signalBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// -f carries on from where the history ended: the line written after
// the history was read prints once, after it.
func TestLogs_FollowContinuesFromHistory(t *testing.T) {
	root := writeStore(t, recordLine(1, "daemon", ""), recordLine(2, "daemon", ""))
	cmd := newLogsCmd(func() logPlaces { return only(root) })
	out := &signalBuffer{wrote: make(chan struct{}, 1)}
	cmd.SetOut(out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"-f", "--lines", "1"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()

	<-out.wrote
	require.True(t, strings.HasSuffix(out.String(), ": record 2\n"), out.String())

	// A store that did not exist when the history was read.
	appendStore(t, filepath.Join(root, "web-proxy"), recordLine(3, "iron-proxy", "web"))

	<-out.wrote
	cancel()
	require.NoError(t, <-done)
	got := outputLines(out.String())
	require.Len(t, got, 2, out.String())
	assert.True(t, strings.HasSuffix(got[0], ": record 2"), got[0])
	assert.True(t, strings.HasSuffix(got[1], "iron-proxy web: record 3"), got[1])
}

func TestLogs_EmptySince(t *testing.T) {
	dir := writeStore(t, recordLine(1, "daemon", ""))
	out, err := runLogs(t, dir, "--since", "")
	require.Error(t, err)
	assert.Equal(t, `--since "": use 30m, 2h, 1d, HH:MM or YYYY-MM-DD HH:MM`, err.Error())
	assert.Empty(t, out)
}

func TestLogs_NegativeLines(t *testing.T) {
	dir := writeStore(t, recordLine(1, "daemon", ""))
	_, err := runLogs(t, dir, "--lines", "-1")
	require.Error(t, err)
	assert.Equal(t, "--lines must be 0 or more", err.Error())
}

// closedPipe is stdout whose reader exits after taking open writes:
// later writes fail with EPIPE. Each write is reported on wrote.
type closedPipe struct {
	open   int
	writes atomic.Int32
	wrote  chan struct{}
}

func (c *closedPipe) Write(p []byte) (int, error) {
	n := int(c.writes.Add(1))
	if c.wrote != nil {
		c.wrote <- struct{}{}
	}
	if n <= c.open {
		return len(p), nil
	}
	return 0, syscall.EPIPE
}

// `devm logs | head`: once head exits, devm stops quietly.
func TestLogs_ClosedPipeEndsQuietly(t *testing.T) {
	root := writeStore(t, recordLine(1, "daemon", ""), recordLine(2, "daemon", ""))
	out := &closedPipe{}
	require.NoError(t, runLogsTo(only(root), out, context.Background()))
	assert.Equal(t, int32(1), out.writes.Load())
}

// The same while following: the command ends by itself, without its
// context being cancelled.
func TestLogs_ClosedPipeEndsFollowQuietly(t *testing.T) {
	root := writeStore(t, recordLine(1, "daemon", ""))
	out := &closedPipe{open: 1, wrote: make(chan struct{}, 2)}
	done := make(chan error, 1)
	go func() { done <- runLogsTo(only(root), out, context.Background(), "-f", "--lines", "1") }()

	<-out.wrote // the history line: following starts after it
	appendStore(t, filepath.Join(root, "daemon"), recordLine(2, "daemon", ""))

	require.NoError(t, <-done)
	assert.Equal(t, int32(2), out.writes.Load())
}

// lockedHelper is a helper root the user cannot list yet: they are not
// in devm's group in this login session.
func lockedHelper(t *testing.T) string {
	t.Helper()
	helper := t.TempDir()
	appendStore(t, filepath.Join(helper, "helper"), recordLine(3, "helper", ""))
	require.NoError(t, os.Chmod(helper, 0))
	t.Cleanup(func() { _ = os.Chmod(helper, 0o700) })
	return helper
}

// Sources that cannot be in the helper's store never read its root, so
// a locked one does not stop them.
func TestLogs_LockedHelperRootSkippedForOtherSources(t *testing.T) {
	user := writeStore(t, recordLine(1, "daemon", ""))
	places := logPlaces{StoreRoot: user, HelperRoot: lockedHelper(t), Group: "_devm"}
	var out bytes.Buffer
	require.NoError(t, runLogsTo(places, &out, context.Background(), "--source", "daemon"))
	got := outputLines(out.String())
	require.Len(t, got, 1, out.String())
	assert.True(t, strings.HasSuffix(got[0], "daemon: record 1"), got[0])
}

// Wanting the helper's records with its root locked says why and what
// to do, for history and for -f alike.
func TestLogs_LockedHelperRootExplained(t *testing.T) {
	user := writeStore(t, recordLine(1, "daemon", ""))
	helper := lockedHelper(t)
	places := logPlaces{StoreRoot: user, HelperRoot: helper, Group: "_devm"}
	want := fmt.Sprintf("can't read the root helper's logs in %s: permission denied. "+
		"devm install added you to the _devm group, which takes effect in a new login session "+
		"(log out and back in). Meanwhile, read the other sources with --source, "+
		"e.g. --source daemon", helper)
	for _, args := range [][]string{nil, {"--source", "helper"}, {"--since", "1d"}} {
		var out bytes.Buffer
		err := runLogsTo(places, &out, context.Background(), args...)
		require.Error(t, err, args)
		assert.Equal(t, want, err.Error(), args)
		assert.Empty(t, out.String(), args)
	}
}

// The helper's root locked after the history was read: the follow
// stops with the same explanation.
func TestLogs_LockedHelperRootExplainedWhileFollowing(t *testing.T) {
	user := writeStore(t, recordLine(1, "daemon", ""))
	helper := t.TempDir()
	places := logPlaces{StoreRoot: user, HelperRoot: helper, Group: "_devm"}
	out := &signalBuffer{wrote: make(chan struct{}, 1)}
	cmd := newLogsCmd(func() logPlaces { return places })
	cmd.SetOut(out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"-f"})
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(context.Background()) }()

	<-out.wrote
	require.NoError(t, os.Chmod(helper, 0))
	t.Cleanup(func() { _ = os.Chmod(helper, 0o700) })
	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "can't read the root helper's logs in "+helper)
	case <-time.After(5 * time.Second):
		t.Fatal("follow did not stop on the locked helper root")
	}
}

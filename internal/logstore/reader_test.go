package logstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// t0 is well before any file mtime, so Since never skips a segment by age
// unless a test sets that up.
var t0 = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

// rec returns one JSON line in the shape the daemon's handler writes.
func rec(t *testing.T, at time.Time, msg, project string) []byte {
	t.Helper()
	m := map[string]any{
		"time":   at.Format(time.RFC3339Nano),
		"level":  "INFO",
		"msg":    msg,
		"source": "daemon",
	}
	if project != "" {
		m["project"] = project
	}
	b, err := json.Marshal(m)
	require.NoError(t, err)
	return append(b, '\n')
}

func writeRec(t *testing.T, w *Writer, at time.Time, msg, project string) {
	t.Helper()
	_, err := w.Write(rec(t, at, msg, project))
	require.NoError(t, err)
}

func msgs(rs []Record) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.Msg
	}
	return out
}

func appendRaw(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	require.NoError(t, err)
	_, err = f.WriteString(s)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

func TestParseRecord(t *testing.T) {
	line := []byte(`{"time":"2026-12-15T18:22:37.123456789Z","level":"ERROR","msg":"boom","source":"daemon","project":"web","stack":"goroutine 1","n":3,"k":"v"}`)
	r, err := ParseRecord(line)
	require.NoError(t, err)
	assert.True(t, r.Time.Equal(time.Date(2026, 12, 15, 18, 22, 37, 123456789, time.UTC)))
	assert.Equal(t, "ERROR", r.Level)
	assert.Equal(t, "boom", r.Msg)
	assert.Equal(t, "daemon", r.Source)
	assert.Equal(t, "web", r.Project)
	assert.Equal(t, "goroutine 1", r.Stack)
	assert.Equal(t, map[string]any{"n": json.Number("3"), "k": "v"}, r.Attrs)
	assert.Equal(t, string(line), string(r.Raw))
}

func TestParseRecord_Rejects(t *testing.T) {
	for name, line := range map[string]string{
		"not json":       `not json`,
		"missing time":   `{"level":"INFO","msg":"m","source":"daemon"}`,
		"bad time":       `{"time":"yesterday","level":"INFO","msg":"m","source":"daemon"}`,
		"missing level":  `{"time":"2026-12-15T18:00:00Z","msg":"m","source":"daemon"}`,
		"missing msg":    `{"time":"2026-12-15T18:00:00Z","level":"INFO","source":"daemon"}`,
		"missing source": `{"time":"2026-12-15T18:00:00Z","level":"INFO","msg":"m"}`,
		"number project": `{"time":"2026-12-15T18:00:00Z","level":"INFO","msg":"m","source":"daemon","project":1}`,
		"trailing data":  `{"time":"2026-12-15T18:00:00Z","level":"INFO","msg":"m","source":"daemon"} {}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseRecord([]byte(line))
			assert.Error(t, err)
		})
	}
}

func TestTail_LastN(t *testing.T) {
	dir := t.TempDir()
	w := openTest(t, dir, DefaultLimits)
	for i := 1; i <= 5; i++ {
		writeRec(t, w, t0, fmt.Sprint(i), "")
	}

	rs, pos, err := Tail(dir, 3, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"3", "4", "5"}, msgs(rs))
	info, err := os.Stat(filepath.Join(dir, segmentName(1)))
	require.NoError(t, err)
	assert.Equal(t, Position{Segment: 1, Offset: info.Size()}, pos)
}

func TestTail_FilterAcrossSegments(t *testing.T) {
	dir := t.TempDir()
	size := int64(len(rec(t, t0, "a0", "a")))
	w := openTest(t, dir, Limits{SegmentBytes: 2 * size, TotalBytes: 1 << 20, MaxAge: time.Hour})
	// Two lines per segment, four segments: b1 is in segment 1, b2 in 3.
	for _, l := range [][2]string{{"b1", "b"}, {"a1", "a"}, {"a2", "a"}, {"a3", "a"}, {"b2", "b"}, {"a4", "a"}, {"a5", "a"}, {"a6", "a"}} {
		writeRec(t, w, t0, l[0], l[1])
	}
	seqs, err := listSegments(dir)
	require.NoError(t, err)
	require.Equal(t, []uint64{1, 2, 3, 4}, seqs)

	rs, pos, err := Tail(dir, 2, func(r Record) bool { return r.Project == "b" })
	require.NoError(t, err)
	assert.Equal(t, []string{"b1", "b2"}, msgs(rs))
	assert.Equal(t, Position{Segment: 4, Offset: 2 * size}, pos)
}

func TestTail_LongLinesAcrossBlocks(t *testing.T) {
	dir := t.TempDir()
	w := openTest(t, dir, DefaultLimits)
	long := strings.Repeat("y", 100_000) // longer than one 64 KiB read block
	for i := 1; i <= 3; i++ {
		writeRec(t, w, t0, fmt.Sprint(i)+long, "")
	}

	rs, _, err := Tail(dir, 10, nil)
	require.NoError(t, err)
	require.Len(t, rs, 3)
	for i, r := range rs {
		assert.Equal(t, fmt.Sprint(i+1)+long, r.Msg)
	}
}

// threeSegments writes records "1".."6", two per segment, into dir.
func threeSegments(t *testing.T, dir string) {
	t.Helper()
	size := int64(len(rec(t, t0, "1", "")))
	w := openTest(t, dir, Limits{SegmentBytes: 2 * size, TotalBytes: 1 << 20, MaxAge: time.Hour})
	for i := 1; i <= 6; i++ {
		writeRec(t, w, t0, fmt.Sprint(i), "")
	}
	seqs, err := listSegments(dir)
	require.NoError(t, err)
	require.Equal(t, []uint64{1, 2, 3}, seqs)
}

// removeAfterList deletes segment seq once a reader has listed dir, as
// a sweep running in that window would.
func removeAfterList(t *testing.T, dir string, seq uint64) {
	t.Helper()
	afterList = func() { require.NoError(t, os.Remove(filepath.Join(dir, segmentName(seq)))) }
	t.Cleanup(func() { afterList = func() {} })
}

func TestTail_OldestSegmentSweptAfterListing(t *testing.T) {
	dir := t.TempDir()
	threeSegments(t, dir)
	removeAfterList(t, dir, 1)

	rs, pos, err := Tail(dir, 10, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"3", "4", "5", "6"}, msgs(rs))
	assert.Equal(t, uint64(3), pos.Segment)
}

func TestSince_OldestSegmentSweptAfterListing(t *testing.T) {
	dir := t.TempDir()
	threeSegments(t, dir)
	removeAfterList(t, dir, 1)

	rs, pos, err := Since(dir, t0, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"3", "4", "5", "6"}, msgs(rs))
	assert.Equal(t, uint64(3), pos.Segment)
}

func TestSince(t *testing.T) {
	dir := t.TempDir()
	w := openTest(t, dir, DefaultLimits)
	writeRec(t, w, t0, "0", "")
	writeRec(t, w, t0.Add(time.Minute), "1", "")
	writeRec(t, w, t0.Add(2*time.Minute), "2", "")

	rs, pos, err := Since(dir, t0.Add(time.Minute), nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"1", "2"}, msgs(rs))
	info, err := os.Stat(filepath.Join(dir, segmentName(1)))
	require.NoError(t, err)
	assert.Equal(t, Position{Segment: 1, Offset: info.Size()}, pos)
}

func TestSince_SkipsClosedSegmentsModifiedBeforeT(t *testing.T) {
	dir := t.TempDir()
	since := time.Now().Add(-time.Hour)
	// Every record is stamped after since, so only the skip keeps the
	// first two segments out.
	for i := 1; i <= 4; i++ {
		w, err := OpenWriter(dir, DefaultLimits)
		require.NoError(t, err)
		writeRec(t, w, since.Add(time.Minute), fmt.Sprint(i), "")
		require.NoError(t, w.Close())
	}
	old := since.Add(-time.Minute)
	for _, seq := range []uint64{1, 2} {
		require.NoError(t, os.Chtimes(filepath.Join(dir, segmentName(seq)), old, old))
	}

	rs, pos, err := Since(dir, since, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"3", "4"}, msgs(rs))
	assert.Equal(t, uint64(4), pos.Segment)
}

// testCtx bounds a Follow call that should end on its own, so a
// broken guard fails the test instead of hanging it.
func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// follow runs Follow in the background and returns the channel it
// emits into and a function that cancels it and returns its error.
func follow(t *testing.T, dir string, from Position) (<-chan Record, func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan Record, 100)
	done := make(chan error, 1)
	go func() {
		done <- Follow(ctx, dir, from, nil, 5*time.Millisecond, func(r Record) error {
			out <- r
			return nil
		})
	}()
	stop := sync.OnceValue(func() error {
		cancel()
		return <-done
	})
	t.Cleanup(func() { _ = stop() })
	return out, stop
}

// expect reads the next len(want) records and checks their messages.
// A sentinel written after them must be the very next one, which
// proves nothing was emitted twice in between.
func expect(t *testing.T, out <-chan Record, w *Writer, want ...string) {
	t.Helper()
	writeRec(t, w, t0, "sentinel", "")
	var got []string
	for range len(want) + 1 {
		select {
		case r := <-out:
			got = append(got, r.Msg)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out; got %v, want %v", got, want)
		}
	}
	assert.Equal(t, append(want, "sentinel"), got)
}

func TestFollow_NoGapNoDuplicate(t *testing.T) {
	dir := t.TempDir()
	w := openTest(t, dir, DefaultLimits)
	for i := 1; i <= 5; i++ {
		writeRec(t, w, t0, fmt.Sprint(i), "")
	}
	_, pos, err := Tail(dir, 3, nil)
	require.NoError(t, err)
	writeRec(t, w, t0, "6", "")
	writeRec(t, w, t0, "7", "")

	out, stop := follow(t, dir, pos)
	expect(t, out, w, "6", "7")
	assert.NoError(t, stop())
}

func TestFollow_AcrossWriterRestart(t *testing.T) {
	dir := t.TempDir()
	w, err := OpenWriter(dir, DefaultLimits)
	require.NoError(t, err)
	_, pos, err := Tail(dir, 10, nil)
	require.NoError(t, err)

	out, stop := follow(t, dir, pos)
	writeRec(t, w, t0, "1", "")
	require.NoError(t, w.Close())
	w = openTest(t, dir, DefaultLimits)
	writeRec(t, w, t0, "2", "")
	writeRec(t, w, t0, "3", "")

	expect(t, out, w, "1", "2", "3")
	assert.NoError(t, stop())
}

// The follower's position is inside a segment that has since been
// closed with lines it has not read: it must finish that segment
// before moving to the next. TestFollow_AcrossWriterRestart reaches
// this path only when the restart beats the follower's poll.
func TestFollow_DrainsClosedSegment(t *testing.T) {
	dir := t.TempDir()
	w, err := OpenWriter(dir, DefaultLimits)
	require.NoError(t, err)
	writeRec(t, w, t0, "1", "")
	_, pos, err := Tail(dir, 1, nil)
	require.NoError(t, err)
	writeRec(t, w, t0, "2", "")
	require.NoError(t, w.Close())
	w = openTest(t, dir, DefaultLimits)
	writeRec(t, w, t0, "3", "")

	out, stop := follow(t, dir, pos)
	expect(t, out, w, "2", "3")
	assert.NoError(t, stop())
}

func TestFollow_SegmentRemoved(t *testing.T) {
	dir := t.TempDir()
	w, err := OpenWriter(dir, DefaultLimits)
	require.NoError(t, err)
	writeRec(t, w, t0, "1", "")
	require.NoError(t, w.Close())
	w = openTest(t, dir, DefaultLimits)
	writeRec(t, w, t0, "2", "")
	require.NoError(t, os.Remove(filepath.Join(dir, segmentName(1))))

	err = Follow(testCtx(t), dir, Position{Segment: 1}, nil, time.Millisecond, func(Record) error { return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "00000001.jsonl")
	assert.Contains(t, err.Error(), "removed")
}

// A follower idle at the end of the newest segment for longer than
// MaxAge: the next writer's first sweep deletes that segment by age. The
// follower had it open, so it reads it to the end and moves on.
func TestFollow_OpenSegmentAgedOut(t *testing.T) {
	dir := t.TempDir()
	w, err := OpenWriter(dir, DefaultLimits)
	require.NoError(t, err)
	writeRec(t, w, t0, "1", "")

	out, stop := follow(t, dir, Position{Segment: 1})
	select {
	case r := <-out:
		require.Equal(t, "1", r.Msg)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the first record")
	}
	writeRec(t, w, t0, "2", "")
	require.NoError(t, w.Close())
	aged := time.Now().Add(-DefaultLimits.MaxAge - time.Hour)
	require.NoError(t, os.Chtimes(filepath.Join(dir, segmentName(1)), aged, aged))
	w = openTest(t, dir, DefaultLimits)
	require.Equal(t, []uint64{2}, mustList(t, dir), "the new writer swept segment 1")
	writeRec(t, w, t0, "3", "")

	expect(t, out, w, "2", "3")
	assert.NoError(t, stop())
}

func TestFollow_NextSegmentRemoved(t *testing.T) {
	dir := t.TempDir()
	for i := 1; i <= 3; i++ {
		w, err := OpenWriter(dir, DefaultLimits)
		require.NoError(t, err)
		writeRec(t, w, t0, fmt.Sprint(i), "")
		require.NoError(t, w.Close())
	}
	require.NoError(t, os.Remove(filepath.Join(dir, segmentName(2))))

	var got []string
	err := Follow(testCtx(t), dir, Position{Segment: 1}, nil, time.Millisecond, func(r Record) error {
		got = append(got, r.Msg)
		return nil
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "00000002.jsonl")
	assert.Contains(t, err.Error(), "removed")
	assert.Equal(t, []string{"1"}, got)
}

func TestFollow_EmitError(t *testing.T) {
	dir := t.TempDir()
	w := openTest(t, dir, DefaultLimits)
	writeRec(t, w, t0, "1", "")
	stopErr := errors.New("stdout closed")

	err := Follow(testCtx(t), dir, Position{Segment: 1}, nil, time.Millisecond, func(Record) error { return stopErr })
	assert.ErrorIs(t, err, stopErr)
}

func TestFollow_Filter(t *testing.T) {
	dir := t.TempDir()
	w := openTest(t, dir, DefaultLimits)
	writeRec(t, w, t0, "a", "a")
	writeRec(t, w, t0, "b", "b")

	var got []string
	enough := errors.New("enough")
	err := Follow(testCtx(t), dir, Position{Segment: 1}, func(r Record) bool { return r.Project == "b" }, time.Millisecond, func(r Record) error {
		got = append(got, r.Msg)
		return enough
	})
	assert.ErrorIs(t, err, enough)
	assert.Equal(t, []string{"b"}, got)
}

// A newest line the follower finds half-written is emitted once, after
// the rest of it lands.
func TestFollow_TornNewestLineCompletedLater(t *testing.T) {
	dir := t.TempDir()
	w := openTest(t, dir, DefaultLimits)
	writeRec(t, w, t0, "1", "")
	path := filepath.Join(dir, segmentName(1))
	second := string(rec(t, t0, "2", ""))
	half := len(second) / 2
	appendRaw(t, path, second[:half])

	out, stop := follow(t, dir, Position{Segment: 1})
	select {
	case r := <-out:
		require.Equal(t, "1", r.Msg)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the first record")
	}
	appendRaw(t, path, second[half:])

	expect(t, out, w, "2")
	assert.NoError(t, stop())
}

func TestRead_TornLineInClosedSegment(t *testing.T) {
	dir := t.TempDir()
	w, err := OpenWriter(dir, DefaultLimits)
	require.NoError(t, err)
	writeRec(t, w, t0, "1", "")
	require.NoError(t, w.Close())
	w = openTest(t, dir, DefaultLimits)
	writeRec(t, w, t0, "2", "")
	appendRaw(t, filepath.Join(dir, segmentName(1)), `{"time":`)

	_, _, err = Tail(dir, 100, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "00000001.jsonl")

	_, _, err = Since(dir, t0, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "00000001.jsonl")

	err = Follow(testCtx(t), dir, Position{Segment: 1}, nil, time.Millisecond, func(Record) error { return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "00000001.jsonl")
}

func TestRead_TornLineInNewestSegment(t *testing.T) {
	dir := t.TempDir()
	w := openTest(t, dir, DefaultLimits)
	writeRec(t, w, t0, "1", "")
	path := filepath.Join(dir, segmentName(1))
	info, err := os.Stat(path)
	require.NoError(t, err)
	appendRaw(t, path, `{"time":`)

	rs, pos, err := Tail(dir, 100, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"1"}, msgs(rs))
	assert.Equal(t, Position{Segment: 1, Offset: info.Size()}, pos)

	rs, pos, err = Since(dir, t0, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"1"}, msgs(rs))
	assert.Equal(t, Position{Segment: 1, Offset: info.Size()}, pos)
}

func TestRead_UndecodableLine(t *testing.T) {
	dir := t.TempDir()
	w := openTest(t, dir, DefaultLimits)
	writeRec(t, w, t0, "1", "")
	path := filepath.Join(dir, segmentName(1))
	info, err := os.Stat(path)
	require.NoError(t, err)
	appendRaw(t, path, "not json\n")
	offset := fmt.Sprintf("byte %d", info.Size())

	_, _, err = Tail(dir, 100, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "00000001.jsonl")
	assert.Contains(t, err.Error(), offset)

	_, _, err = Since(dir, t0, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "00000001.jsonl")
	assert.Contains(t, err.Error(), offset)

	err = Follow(testCtx(t), dir, Position{Segment: 1}, nil, time.Millisecond, func(Record) error { return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "00000001.jsonl")
	assert.Contains(t, err.Error(), offset)
}

func TestRead_MissingMiddleSegment(t *testing.T) {
	dir := t.TempDir()
	for i := 1; i <= 3; i++ {
		w, err := OpenWriter(dir, DefaultLimits)
		require.NoError(t, err)
		writeRec(t, w, t0, fmt.Sprint(i), "")
		require.NoError(t, w.Close())
	}
	require.NoError(t, os.Remove(filepath.Join(dir, segmentName(2))))

	_, _, err := Tail(dir, 100, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "00000002.jsonl")

	_, _, err = Since(dir, t0, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "00000002.jsonl")
}

func TestNoStore(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope")
	empty := t.TempDir()
	for _, dir := range []string{missing, empty} {
		_, _, err := Tail(dir, 10, nil)
		assert.ErrorIs(t, err, ErrNoStore, dir)
		_, _, err = Since(dir, t0, nil)
		assert.ErrorIs(t, err, ErrNoStore, dir)
	}
}

func TestTail_RejectsNegativeN(t *testing.T) {
	dir := t.TempDir()
	openTest(t, dir, DefaultLimits)
	_, _, err := Tail(dir, -1, nil)
	assert.ErrorContains(t, err, "tail of -1 lines")
}

package logstore

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// line returns a newline-terminated line of exactly n bytes.
func line(n int) []byte {
	return []byte(strings.Repeat("x", n-1) + "\n")
}

func openTest(t *testing.T, dir string, limits Limits) *Writer {
	t.Helper()
	w, err := OpenWriter(dir, limits)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	return w
}

func segmentSizes(t *testing.T, dir string) map[uint64]int64 {
	t.Helper()
	seqs, err := listSegments(dir)
	require.NoError(t, err)
	sizes := make(map[uint64]int64, len(seqs))
	for _, seq := range seqs {
		info, err := os.Stat(filepath.Join(dir, segmentName(seq)))
		require.NoError(t, err)
		sizes[seq] = info.Size()
	}
	return sizes
}

func TestOpenWriter_StartsNextSegment(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "00000003.jsonl"), []byte("old\n"), 0o600))

	w, err := OpenWriter(dir, DefaultLimits)
	require.NoError(t, err)
	_, err = w.Write([]byte("first\n"))
	require.NoError(t, err)
	require.NoError(t, w.Close())

	got, err := os.ReadFile(filepath.Join(dir, "00000004.jsonl"))
	require.NoError(t, err)
	assert.Equal(t, "first\n", string(got))

	w, err = OpenWriter(dir, DefaultLimits)
	require.NoError(t, err)
	_, err = w.Write([]byte("second\n"))
	require.NoError(t, err)
	require.NoError(t, w.Close())

	got, err = os.ReadFile(filepath.Join(dir, "00000005.jsonl"))
	require.NoError(t, err)
	assert.Equal(t, "second\n", string(got))
}

func TestOpenWriter_CreatesDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	w := openTest(t, dir, DefaultLimits)
	_, err := w.Write([]byte("a\n"))
	require.NoError(t, err)

	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	info, err = os.Stat(filepath.Join(dir, "00000001.jsonl"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

// withUmask runs the rest of the test under mask, so a mode the store
// sets only through the create call would come out narrower.
func withUmask(t *testing.T, mask int) {
	t.Helper()
	old := syscall.Umask(mask)
	t.Cleanup(func() { syscall.Umask(old) })
}

func TestOpenWriterWith_Modes(t *testing.T) {
	withUmask(t, 0o077)
	dir := filepath.Join(t.TempDir(), "helper")
	w, err := OpenWriterWith(dir, Options{
		Limits:  Limits{SegmentBytes: 2, TotalBytes: 1 << 20, MaxAge: time.Hour},
		DirMode: 0o755, FileMode: 0o644,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	for range 2 {
		_, err := w.Write([]byte("a\n"))
		require.NoError(t, err)
	}
	require.Equal(t, []uint64{1, 2}, mustList(t, dir), "the second line rotates")

	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
	for _, seq := range []uint64{1, 2} {
		info, err := os.Stat(filepath.Join(dir, segmentName(seq)))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o644), info.Mode().Perm(), "segment %d", seq)
	}
}

func TestListSegments_IgnoresOtherFiles(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"00000010.jsonl", "00000002.jsonl", "notes.txt", "abc.jsonl", "00000003.jsonl.tmp"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
	}
	require.NoError(t, os.Mkdir(filepath.Join(dir, "00000004.jsonl"), 0o700))

	seqs, err := listSegments(dir)
	require.NoError(t, err)
	assert.Equal(t, []uint64{2, 10}, seqs)
}

func TestWrite_RejectsNotOneLine(t *testing.T) {
	dir := t.TempDir()
	w := openTest(t, dir, DefaultLimits)

	for _, p := range []string{"a", "a\nb\n", ""} {
		n, err := w.Write([]byte(p))
		assert.ErrorIs(t, err, ErrNotOneLine, "input %q", p)
		assert.Zero(t, n, "input %q", p)
	}
	for seq, size := range segmentSizes(t, dir) {
		assert.Zero(t, size, "segment %d", seq)
	}
}

func TestWrite_RotatesAtSegmentBytes(t *testing.T) {
	dir := t.TempDir()
	w := openTest(t, dir, Limits{SegmentBytes: 100, TotalBytes: 1 << 20, MaxAge: time.Hour})

	_, err := w.Write(line(150))
	require.NoError(t, err)
	for range 10 {
		_, err := w.Write(line(30))
		require.NoError(t, err)
	}
	_, err = w.Write(line(150))
	require.NoError(t, err)
	_, err = w.Write(line(30))
	require.NoError(t, err)

	sizes := segmentSizes(t, dir)
	// An oversized line into the empty first segment stays there; the
	// next line rotates. 10×30 bytes at 3 per segment fill segments 2–5
	// (90, 90, 90, 30); the second 150-byte line rotates into segment 6
	// alone; the last line rotates again into segment 7.
	assert.Equal(t, map[uint64]int64{1: 150, 2: 90, 3: 90, 4: 90, 5: 30, 6: 150, 7: 30}, sizes)
}

func TestSweep_TotalBytes(t *testing.T) {
	dir := t.TempDir()
	w := openTest(t, dir, Limits{SegmentBytes: 100, TotalBytes: 250, MaxAge: time.Hour})

	for range 20 {
		_, err := w.Write(line(30))
		require.NoError(t, err)
	}

	sizes := segmentSizes(t, dir)
	var total int64
	for _, size := range sizes {
		total += size
	}
	assert.LessOrEqual(t, total, int64(250+100))

	// 20 lines at 3 per segment: segments 1–7, the open one is 7.
	assert.Contains(t, sizes, uint64(7))
	seqs, err := listSegments(dir)
	require.NoError(t, err)
	require.NotEmpty(t, seqs)
	for seq := seqs[0]; seq <= 7; seq++ {
		assert.Contains(t, sizes, seq, "kept segments must be contiguous up to the open one")
	}
	assert.Greater(t, seqs[0], uint64(1), "the lowest-numbered segments are deleted")
}

func TestSweep_MaxAge(t *testing.T) {
	dir := t.TempDir()
	oldPath := filepath.Join(dir, segmentName(1))
	recentPath := filepath.Join(dir, segmentName(2))
	require.NoError(t, os.WriteFile(oldPath, []byte("old\n"), 0o600))
	require.NoError(t, os.WriteFile(recentPath, []byte("recent\n"), 0o600))
	now := time.Now()
	require.NoError(t, os.Chtimes(oldPath, now, now.Add(-31*24*time.Hour)))
	require.NoError(t, os.Chtimes(recentPath, now, now.Add(-24*time.Hour)))

	openTest(t, dir, Limits{SegmentBytes: 1 << 20, TotalBytes: 1 << 30, MaxAge: 30 * 24 * time.Hour})

	assert.NoFileExists(t, oldPath)
	assert.FileExists(t, recentPath)
	assert.FileExists(t, filepath.Join(dir, segmentName(3)))
}

func TestWrite_Concurrent(t *testing.T) {
	dir := t.TempDir()
	w := openTest(t, dir, Limits{SegmentBytes: 4096, TotalBytes: 1 << 30, MaxAge: time.Hour})

	const goroutines, perGoroutine = 50, 200
	want := make(map[string]bool, goroutines*perGoroutine)
	for g := range goroutines {
		for i := range perGoroutine {
			want[fmt.Sprintf(`{"g":%d,"i":%d,"pad":"%s"}`, g, i, strings.Repeat("p", g))] = true
		}
	}

	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	for g := range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perGoroutine {
				p := fmt.Sprintf(`{"g":%d,"i":%d,"pad":"%s"}`+"\n", g, i, strings.Repeat("p", g))
				if _, err := w.Write([]byte(p)); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	seqs, err := listSegments(dir)
	require.NoError(t, err)
	seen := make(map[string]bool, len(want))
	for _, seq := range seqs {
		f, err := os.Open(filepath.Join(dir, segmentName(seq)))
		require.NoError(t, err)
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			l := sc.Text()
			require.True(t, want[l], "unexpected line %q", l)
			require.False(t, seen[l], "duplicate line %q", l)
			seen[l] = true
		}
		require.NoError(t, sc.Err())
		require.NoError(t, f.Close())
	}
	assert.Len(t, seen, goroutines*perGoroutine)
}

func TestSweep_KeepsOpenSegment(t *testing.T) {
	dir := t.TempDir()
	w := openTest(t, dir, Limits{SegmentBytes: 1 << 20, TotalBytes: 1, MaxAge: 30 * 24 * time.Hour})
	_, err := w.Write([]byte("idle for a month\n"))
	require.NoError(t, err)
	open := filepath.Join(dir, segmentName(1))
	old := time.Now().Add(-31 * 24 * time.Hour)
	require.NoError(t, os.Chtimes(open, old, old))

	w.mu.Lock()
	err = w.sweep()
	w.mu.Unlock()
	require.NoError(t, err)

	assert.FileExists(t, open)
}

func TestWrite_SweepFailureKeepsLine(t *testing.T) {
	dir := t.TempDir()
	w := openTest(t, dir, Limits{SegmentBytes: 10, TotalBytes: 1 << 20, MaxAge: time.Hour})
	_, err := w.Write([]byte("first\n"))
	require.NoError(t, err)
	// A segment-shaped name whose number overflows uint64 makes the
	// sweep's listing fail.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "99999999999999999999.jsonl"), nil, 0o600))

	p := []byte("second\n")
	n, err := w.Write(p)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "logstore: sweep "+dir)
	assert.Equal(t, len(p), n)

	got, err := os.ReadFile(filepath.Join(dir, segmentName(2)))
	require.NoError(t, err)
	assert.Equal(t, "second\n", string(got))
}

func TestClose_Idempotent(t *testing.T) {
	w, err := OpenWriter(t.TempDir(), DefaultLimits)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	assert.NoError(t, w.Close())
}

func TestWrite_RecoversFromFailedRotation(t *testing.T) {
	dir := t.TempDir()
	w, err := OpenWriter(dir, Limits{SegmentBytes: 10, TotalBytes: 1 << 20, MaxAge: time.Hour})
	require.NoError(t, err)
	_, err = w.Write([]byte("first\n"))
	require.NoError(t, err)
	obstacle := filepath.Join(dir, segmentName(2))
	require.NoError(t, os.WriteFile(obstacle, nil, 0o600))

	for range 2 {
		n, err := w.Write([]byte("blocked\n"))
		assert.ErrorIs(t, err, fs.ErrExist)
		assert.Zero(t, n)
	}

	require.NoError(t, os.Remove(obstacle))
	_, err = w.Write([]byte("third\n"))
	require.NoError(t, err)
	require.NoError(t, w.Close())

	got, err := os.ReadFile(filepath.Join(dir, segmentName(2)))
	require.NoError(t, err)
	assert.Equal(t, "third\n", string(got))
}

func TestSweep_MaxAgeOnlyFromOldestEnd(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	for seq := uint64(1); seq <= 4; seq++ {
		path := filepath.Join(dir, segmentName(seq))
		require.NoError(t, os.WriteFile(path, []byte("x\n"), 0o600))
		mtime := now.Add(-time.Hour)
		if seq == 2 {
			mtime = now.Add(-31 * 24 * time.Hour)
		}
		require.NoError(t, os.Chtimes(path, mtime, mtime))
	}

	openTest(t, dir, Limits{SegmentBytes: 1 << 20, TotalBytes: 1 << 30, MaxAge: 30 * 24 * time.Hour})

	seqs, err := listSegments(dir)
	require.NoError(t, err)
	assert.Equal(t, []uint64{1, 2, 3, 4, 5}, seqs)
}

func TestWrite_AfterClose(t *testing.T) {
	w, err := OpenWriter(t.TempDir(), DefaultLimits)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	n, err := w.Write([]byte("late\n"))
	assert.ErrorIs(t, err, ErrWriterClosed)
	assert.Zero(t, n)
}

// A write the disk takes only part of leaves no fragment for the next
// line to be appended to.
func TestWrite_ShortWriteLeavesWholeLines(t *testing.T) {
	dir := t.TempDir()
	w := openTest(t, dir, DefaultLimits)
	_, err := w.Write([]byte("first\n"))
	require.NoError(t, err)

	diskFull := errors.New("no space left on device")
	w.mu.Lock()
	w.writeFile = func(f *os.File, p []byte) (int, error) {
		n, err := f.Write(p[:len(p)/2])
		if err != nil {
			return n, err
		}
		return n, diskFull
	}
	w.mu.Unlock()
	n, err := w.Write([]byte("lost in the full disk\n"))
	assert.ErrorIs(t, err, diskFull)
	assert.Zero(t, n)

	w.mu.Lock()
	w.writeFile = (*os.File).Write
	w.mu.Unlock()
	_, err = w.Write([]byte("third\n"))
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(dir, segmentName(1)))
	require.NoError(t, err)
	assert.Equal(t, "first\nthird\n", string(got))
}

func TestOpenWriter_OneWriterPerStore(t *testing.T) {
	dir := t.TempDir()
	first, err := OpenWriter(dir, DefaultLimits)
	require.NoError(t, err)

	second, err := OpenWriter(dir, DefaultLimits)
	require.Error(t, err)
	assert.Nil(t, second)
	assert.Contains(t, err.Error(), dir+" is already open by another writer")
	assert.Equal(t, []uint64{1}, mustList(t, dir), "the refused writer starts no segment")

	require.NoError(t, first.Close())
	second = openTest(t, dir, DefaultLimits)
	_, err = second.Write([]byte("second\n"))
	require.NoError(t, err)
	assert.Equal(t, []uint64{1, 2}, mustList(t, dir))

	info, err := os.Stat(filepath.Join(dir, lockName))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func mustList(t *testing.T, dir string) []uint64 {
	t.Helper()
	seqs, err := listSegments(dir)
	require.NoError(t, err)
	return seqs
}

// openTicked opens a writer whose periodic sweep runs on demand. tick
// returns once that sweep has finished: the loop takes the second send
// only when it is back waiting.
func openTicked(t *testing.T, dir string, limits Limits) (*Writer, func()) {
	t.Helper()
	ticks := make(chan time.Time)
	w, err := openWriter(dir, defaultOptions(limits), 0, ticks, func() {})
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	return w, func() {
		ticks <- time.Now()
		ticks <- time.Now()
	}
}

func TestPeriodicSweep_DeletesAgedSegmentOfIdleWriter(t *testing.T) {
	dir := t.TempDir()
	limits := Limits{SegmentBytes: 1 << 20, TotalBytes: 1 << 30, MaxAge: 30 * 24 * time.Hour}
	old := filepath.Join(dir, segmentName(1))
	require.NoError(t, os.WriteFile(old, []byte("old\n"), 0o600))

	_, tick := openTicked(t, dir, limits)
	require.FileExists(t, old, "not yet aged when the writer opened")

	aged := time.Now().Add(-31 * 24 * time.Hour)
	require.NoError(t, os.Chtimes(old, aged, aged))
	tick()

	assert.NoFileExists(t, old)
	assert.FileExists(t, filepath.Join(dir, segmentName(2)))
}

func TestPeriodicSweep_StoreDirRemoved(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	w, tick := openTicked(t, dir, DefaultLimits)
	_, err := w.Write([]byte("before\n"))
	require.NoError(t, err)

	require.NoError(t, os.RemoveAll(dir))
	tick()
	_, err = w.Write([]byte("after\n"))
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(dir, segmentName(2)))
	require.NoError(t, err)
	assert.Equal(t, "after\n", string(got))

	second, err := OpenWriter(dir, DefaultLimits)
	require.Error(t, err)
	assert.Nil(t, second)
	assert.Contains(t, err.Error(), dir+" is already open by another writer")
}

func TestPeriodicSweep_SegmentReplaced(t *testing.T) {
	dir := t.TempDir()
	w, tick := openTicked(t, dir, DefaultLimits)
	path := filepath.Join(dir, segmentName(1))
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	tick()
	_, err := w.Write([]byte("after\n"))
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(dir, segmentName(2)))
	require.NoError(t, err)
	assert.Equal(t, "after\n", string(got))
}

var waitOptions = Options{Limits: ChildLimits, DirMode: 0o700, FileMode: 0o600}

func TestOpenWriterWait_HolderClosesWithinWait(t *testing.T) {
	dir := t.TempDir()
	holder, err := OpenWriter(dir, DefaultLimits)
	require.NoError(t, err)
	busy := 0
	onLockBusy = func() {
		busy++
		if busy == 1 {
			require.NoError(t, holder.Close())
		}
	}
	t.Cleanup(func() { onLockBusy = func() {} })

	w, err := OpenWriterWait(dir, waitOptions, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	assert.Equal(t, 1, busy, "the first attempt found the lock held")
	_, err = w.Write([]byte("next\n"))
	require.NoError(t, err)
	assert.Equal(t, []uint64{1, 2}, mustList(t, dir))
}

func TestOpenWriterWait_FailsAfterWait(t *testing.T) {
	dir := t.TempDir()
	openTest(t, dir, DefaultLimits)

	start := time.Now()
	w, err := OpenWriterWait(dir, waitOptions, 50*time.Millisecond)
	require.Error(t, err)
	assert.Nil(t, w)
	assert.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond)
	assert.Contains(t, err.Error(), dir+" is already open by another writer, still after 50ms")
	assert.ErrorIs(t, err, errLocked)
	assert.Equal(t, []uint64{1}, mustList(t, dir), "the refused writer starts no segment")
}

func TestOpenWriterWait_RejectsNegativeWait(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	w, err := OpenWriterWait(dir, waitOptions, -time.Second)
	require.Error(t, err)
	assert.Nil(t, w)
	assert.Contains(t, err.Error(), "open "+dir+": negative wait -1s")
	assert.NoDirExists(t, dir, "a refused open creates nothing")
}

func TestOpenWriterWith_RejectsUnsetOptions(t *testing.T) {
	for name, tc := range map[string]struct {
		mut  func(*Options)
		want string
	}{
		"DirMode":      {func(o *Options) { o.DirMode = 0 }, "DirMode is unset"},
		"FileMode":     {func(o *Options) { o.FileMode = 0 }, "FileMode is unset"},
		"SegmentBytes": {func(o *Options) { o.Limits.SegmentBytes = 0 }, "Limits.SegmentBytes is 0"},
		"TotalBytes":   {func(o *Options) { o.Limits.TotalBytes = 0 }, "Limits.TotalBytes is 0"},
		"MaxAge":       {func(o *Options) { o.Limits.MaxAge = 0 }, "Limits.MaxAge is 0s"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "store")
			o := waitOptions
			tc.mut(&o)

			w, err := OpenWriterWith(dir, o)
			require.Error(t, err)
			assert.Nil(t, w)
			assert.Contains(t, err.Error(), dir)
			assert.Contains(t, err.Error(), tc.want)

			w, err = OpenWriterWait(dir, o, time.Second)
			require.Error(t, err)
			assert.Nil(t, w)
			assert.Contains(t, err.Error(), tc.want)

			assert.NoDirExists(t, dir, "rejected before touching the disk")
		})
	}
}

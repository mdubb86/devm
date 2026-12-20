package logstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// openStore opens a writer on store name under root.
func openStore(t *testing.T, root, name string) *Writer {
	t.Helper()
	return openTest(t, filepath.Join(root, name), DefaultLimits)
}

// at is t0 plus m minutes.
func at(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }

// threeStores writes, by time: a1 b2 c3 a4 b5 c6, each store's records
// in file order.
func threeStores(t *testing.T, root string) map[string]*Writer {
	t.Helper()
	ws := map[string]*Writer{}
	for _, name := range []string{"a", "b", "c"} {
		ws[name] = openStore(t, root, name)
	}
	for i, name := range []string{"a", "b", "c", "a", "b", "c"} {
		writeRec(t, ws[name], at(i+1), name+string(rune('1'+i)), "")
	}
	return ws
}

func endOf(t *testing.T, root, name string) Position {
	t.Helper()
	dir := filepath.Join(root, name)
	seqs := mustList(t, dir)
	info, err := os.Stat(filepath.Join(dir, segmentName(seqs[len(seqs)-1])))
	require.NoError(t, err)
	return Position{Segment: seqs[len(seqs)-1], Offset: info.Size()}
}

func TestTailAll_LastNByTime(t *testing.T) {
	root := t.TempDir()
	threeStores(t, root)

	rs, cur, err := TailAll([]string{root}, 4, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"c3", "a4", "b5", "c6"}, msgs(rs))
	assert.Equal(t, Cursor{filepath.Join(root, "a"): endOf(t, root, "a"), filepath.Join(root, "b"): endOf(t, root, "b"), filepath.Join(root, "c"): endOf(t, root, "c")}, cur)
}

func TestTailAll_Filter(t *testing.T) {
	root := t.TempDir()
	threeStores(t, root)

	rs, _, err := TailAll([]string{root}, 3, func(r Record) bool { return r.Msg != "c6" && r.Msg != "b5" })
	require.NoError(t, err)
	assert.Equal(t, []string{"b2", "c3", "a4"}, msgs(rs))
}

func TestTailAll_TiesByStoreThenFileOrder(t *testing.T) {
	root := t.TempDir()
	b := openStore(t, root, "b")
	a := openStore(t, root, "a")
	writeRec(t, b, t0, "b1", "")
	writeRec(t, b, t0, "b2", "")
	writeRec(t, a, t0, "a1", "")
	writeRec(t, a, t0, "a2", "")

	rs, _, err := TailAll([]string{root}, 10, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"a1", "a2", "b1", "b2"}, msgs(rs))
}

func TestSinceAll_Merges(t *testing.T) {
	root := t.TempDir()
	threeStores(t, root)
	// A store with no segment yet and a stray file are not read.
	require.NoError(t, os.Mkdir(filepath.Join(root, "empty"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "stray"), nil, 0o600))

	rs, cur, err := SinceAll([]string{root}, at(3), nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"c3", "a4", "b5", "c6"}, msgs(rs))
	assert.Equal(t, Cursor{filepath.Join(root, "a"): endOf(t, root, "a"), filepath.Join(root, "b"): endOf(t, root, "b"), filepath.Join(root, "c"): endOf(t, root, "c")}, cur)
}

func TestHistoryAll_NoStore(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope")
	empty := t.TempDir()
	emptyStore := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(emptyStore, "daemon"), 0o700))
	for _, root := range []string{missing, empty, emptyStore} {
		_, _, err := TailAll([]string{root}, 10, nil)
		assert.ErrorIs(t, err, ErrNoStore, root)
		_, _, err = SinceAll([]string{root}, t0, nil)
		assert.ErrorIs(t, err, ErrNoStore, root)
	}
}

// The user's stores and the root helper's live under different roots;
// a missing root, as the helper's is before install, holds no stores.
func TestTailAll_AcrossRoots(t *testing.T) {
	user, helper := t.TempDir(), t.TempDir()
	missing := filepath.Join(t.TempDir(), "nope")
	d := openStore(t, user, "daemon")
	h := openStore(t, helper, "helper")
	writeRec(t, d, at(1), "d1", "")
	writeRec(t, h, at(2), "h2", "")
	writeRec(t, d, at(3), "d3", "")

	rs, cur, err := TailAll([]string{user, missing, helper}, 10, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"d1", "h2", "d3"}, msgs(rs))
	assert.Equal(t, Cursor{
		filepath.Join(user, "daemon"):   endOf(t, user, "daemon"),
		filepath.Join(helper, "helper"): endOf(t, helper, "helper"),
	}, cur)

	rs, _, err = SinceAll([]string{user, missing, helper}, at(2), nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"h2", "d3"}, msgs(rs))
}

// Stores of the same name under two roots stay two stores.
func TestTailAll_SameNameUnderTwoRoots(t *testing.T) {
	r1, r2 := t.TempDir(), t.TempDir()
	writeRec(t, openStore(t, r1, "a"), at(1), "one", "")
	writeRec(t, openStore(t, r2, "a"), at(2), "two", "")

	rs, cur, err := TailAll([]string{r1, r2}, 10, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"one", "two"}, msgs(rs))
	assert.Len(t, cur, 2)
}

func TestHistoryAll_NoStoreUnderAnyRoot(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope")
	empty := t.TempDir()
	_, _, err := TailAll([]string{missing, empty}, 10, nil)
	assert.ErrorIs(t, err, ErrNoStore)
	_, _, err = SinceAll([]string{missing, empty}, t0, nil)
	assert.ErrorIs(t, err, ErrNoStore)
}

// assertRootError checks err is a *RootError naming root.
func assertRootError(t *testing.T, err error, root string) {
	t.Helper()
	var re *RootError
	require.ErrorAs(t, err, &re)
	assert.Equal(t, root, re.Root)
	assert.Contains(t, err.Error(), root)
}

// unreadableRoot is a root with a store the test cannot list: the
// helper's root before the user's devm group membership takes effect.
func unreadableRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeRec(t, openStore(t, root, "helper"), at(1), "h1", "")
	require.NoError(t, os.Chmod(root, 0))
	t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
	return root
}

func TestHistoryAll_UnreadableRootFails(t *testing.T) {
	user := t.TempDir()
	writeRec(t, openStore(t, user, "daemon"), at(1), "d1", "")
	locked := unreadableRoot(t)

	_, _, err := TailAll([]string{user, locked}, 10, nil)
	require.ErrorIs(t, err, os.ErrPermission)
	assertRootError(t, err, locked)
	_, _, err = SinceAll([]string{user, locked}, t0, nil)
	require.ErrorIs(t, err, os.ErrPermission)
	assertRootError(t, err, locked)
}

func TestFollowAll_UnreadableRootFails(t *testing.T) {
	user := t.TempDir()
	writeRec(t, openStore(t, user, "daemon"), at(1), "d1", "")
	locked := unreadableRoot(t)

	err := FollowAll(testCtx(t), []string{user, locked}, Cursor{}, nil, time.Millisecond, func(Record) error { return nil })
	require.ErrorIs(t, err, os.ErrPermission)
	assertRootError(t, err, locked)
}

// The root helper's root appears when devm is installed while a follow
// runs; its store is read from the start once it does.
func TestFollowAll_RootCreatedWhileFollowing(t *testing.T) {
	user := t.TempDir()
	helper := filepath.Join(t.TempDir(), "helper-root")
	d := openStore(t, user, "daemon")
	writeRec(t, d, at(1), "d1", "")
	_, cur, err := TailAll([]string{user, helper}, 10, nil)
	require.NoError(t, err)

	out, stop := followAll(t, []string{user, helper}, cur)
	h := openStore(t, helper, "helper")
	writeRec(t, h, at(2), "h1", "")
	receive(t, out, "h1")
	expectNoMore(t, out, d)
	assert.NoError(t, stop())
}

func TestTailAll_RejectsNegativeN(t *testing.T) {
	root := t.TempDir()
	threeStores(t, root)
	_, _, err := TailAll([]string{root}, -1, nil)
	assert.ErrorContains(t, err, "tail of -1 lines")
}

// followAll runs FollowAll in the background, as follow does Follow.
func followAll(t *testing.T, roots []string, from Cursor) (<-chan Record, func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan Record, 100)
	done := make(chan error, 1)
	go func() {
		done <- FollowAll(ctx, roots, from, nil, 5*time.Millisecond, func(r Record) error {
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

// expectNoMore writes a sentinel to w and checks it is the very next
// record FollowAll emits. FollowAll orders each poll's records by time,
// so the sentinel is stamped after every other record: a record emitted
// twice would sort ahead of it and fail the check.
func expectNoMore(t *testing.T, out <-chan Record, w *Writer) {
	t.Helper()
	writeRec(t, w, at(1_000_000), "sentinel", "")
	receive(t, out, "sentinel")
}

// receive reads the next len(want) records and checks their messages.
func receive(t *testing.T, out <-chan Record, want ...string) {
	t.Helper()
	var got []string
	for range want {
		select {
		case r := <-out:
			got = append(got, r.Msg)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out; got %v, want %v", got, want)
		}
	}
	assert.Equal(t, want, got)
}

func TestFollowAll_FromCursorMergedByTime(t *testing.T) {
	root := t.TempDir()
	ws := threeStores(t, root)
	_, cur, err := TailAll([]string{root}, 2, nil)
	require.NoError(t, err)
	// Written before the follower starts, so its first poll reads all
	// three and must order them by time, not by store.
	writeRec(t, ws["a"], at(9), "a9", "")
	writeRec(t, ws["c"], at(7), "c7", "")
	writeRec(t, ws["b"], at(8), "b8", "")

	out, stop := followAll(t, []string{root}, cur)
	receive(t, out, "c7", "b8", "a9")
	expectNoMore(t, out, ws["b"])
	assert.NoError(t, stop())
}

func TestFollowAll_StoreCreatedWhileFollowing(t *testing.T) {
	root := t.TempDir()
	a := openStore(t, root, "a")
	writeRec(t, a, at(1), "a1", "")
	_, cur, err := TailAll([]string{root}, 10, nil)
	require.NoError(t, err)

	out, stop := followAll(t, []string{root}, cur)
	// The store's directory appears before its first segment, as
	// MkdirAll then the segment create would leave it between polls.
	require.NoError(t, os.Mkdir(filepath.Join(root, "web-proxy"), 0o700))
	p := openStore(t, root, "web-proxy")
	writeRec(t, p, at(2), "p1", "")
	writeRec(t, p, at(3), "p2", "")

	receive(t, out, "p1", "p2")
	expectNoMore(t, out, a)
	assert.NoError(t, stop())
}

// Orphan GC removes a torn-down project's whole store: a deliberate
// deletion, so the follower drops it and keeps following the rest.
func TestFollowAll_StoreRemovedWhileFollowing(t *testing.T) {
	root := t.TempDir()
	a := openStore(t, root, "a")
	p := openStore(t, root, "web-proxy")
	writeRec(t, a, at(1), "a1", "")
	writeRec(t, p, at(2), "p1", "")
	_, cur, err := TailAll([]string{root}, 10, nil)
	require.NoError(t, err)

	out, stop := followAll(t, []string{root}, cur)
	writeRec(t, p, at(3), "p2", "")
	receive(t, out, "p2")
	require.NoError(t, p.Close())
	require.NoError(t, os.RemoveAll(filepath.Join(root, "web-proxy")))

	writeRec(t, a, at(4), "a2", "")
	receive(t, out, "a2")
	expectNoMore(t, out, a)
	assert.NoError(t, stop())
}

// A project torn down and brought back within one poll: its store is
// removed and created again, numbering from segment 1, below where the
// follower was. The follower starts the new store from its first line.
// The replacement happens inside emit, so no poll can see the store
// absent and take the drop-and-rediscover path instead.
func TestFollowAll_StoreReplacedWithinOnePoll(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "web-proxy")
	w, err := OpenWriter(dir, DefaultLimits)
	require.NoError(t, err)
	writeRec(t, w, at(1), "p1", "")
	require.NoError(t, w.Close())
	w, err = OpenWriter(dir, DefaultLimits)
	require.NoError(t, err)
	writeRec(t, w, at(2), "p2", "")
	_, cur, err := TailAll([]string{root}, 10, nil)
	require.NoError(t, err)
	require.Equal(t, uint64(2), cur[dir].Segment)
	writeRec(t, w, at(3), "p3", "")

	var got []string
	enough := errors.New("enough")
	err = FollowAll(testCtx(t), []string{root}, cur, nil, 5*time.Millisecond, func(r Record) error {
		got = append(got, r.Msg)
		switch r.Msg {
		case "p3":
			require.NoError(t, w.Close())
			require.NoError(t, os.RemoveAll(dir))
			again := openTest(t, dir, DefaultLimits)
			require.Equal(t, []uint64{1}, mustList(t, dir))
			writeRec(t, again, at(4), "n1", "")
			writeRec(t, again, at(5), "n2", "")
		case "n2":
			return enough
		}
		return nil
	})
	require.ErrorIs(t, err, enough)
	assert.Equal(t, []string{"p3", "n1", "n2"}, got)
}

// As TestFollowAll_StoreReplacedWithinOnePoll, with the follower on
// segment 1: the new store's first segment has the same number, so only
// the file behind the name shows the store was replaced.
func TestFollowAll_StoreReplacedOnSameSegment(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "web-proxy")
	w, err := OpenWriter(dir, DefaultLimits)
	require.NoError(t, err)
	writeRec(t, w, at(1), "p1", "")
	_, cur, err := TailAll([]string{root}, 10, nil)
	require.NoError(t, err)
	require.Equal(t, uint64(1), cur[dir].Segment)
	writeRec(t, w, at(2), "p2", "")

	var got []string
	enough := errors.New("enough")
	err = FollowAll(testCtx(t), []string{root}, cur, nil, 5*time.Millisecond, func(r Record) error {
		got = append(got, r.Msg)
		switch r.Msg {
		case "p2":
			require.NoError(t, w.Close())
			require.NoError(t, os.RemoveAll(dir))
			again := openTest(t, dir, DefaultLimits)
			require.Equal(t, []uint64{1}, mustList(t, dir))
			writeRec(t, again, at(3), "n1", "")
			writeRec(t, again, at(4), "n2", "")
		case "n2":
			return enough
		}
		return nil
	})
	require.ErrorIs(t, err, enough)
	assert.Equal(t, []string{"p2", "n1", "n2"}, got)
}

// TestFollow_OpenSegmentAgedOut through FollowAll: the follower's
// segment is gone but a later one is listed, so the store was not
// replaced and the open segment is read to its end first.
func TestFollowAll_OpenSegmentAgedOut(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "a")
	w, err := OpenWriter(dir, DefaultLimits)
	require.NoError(t, err)
	writeRec(t, w, at(1), "1", "")
	_, cur, err := TailAll([]string{root}, 10, nil)
	require.NoError(t, err)
	writeRec(t, w, at(2), "2", "")

	var got []string
	enough := errors.New("enough")
	err = FollowAll(testCtx(t), []string{root}, cur, nil, 5*time.Millisecond, func(r Record) error {
		got = append(got, r.Msg)
		switch r.Msg {
		case "2":
			writeRec(t, w, at(3), "3", "")
			require.NoError(t, w.Close())
			aged := time.Now().Add(-DefaultLimits.MaxAge - time.Hour)
			require.NoError(t, os.Chtimes(filepath.Join(dir, segmentName(1)), aged, aged))
			next := openTest(t, dir, DefaultLimits)
			require.Equal(t, []uint64{2}, mustList(t, dir), "the new writer swept segment 1")
			writeRec(t, next, at(4), "4", "")
		case "4":
			return enough
		}
		return nil
	})
	require.ErrorIs(t, err, enough)
	assert.Equal(t, []string{"2", "3", "4"}, got)
}

// A segment missing inside a store that still exists is lost lines, not
// a deletion: the follow stops loudly.
func TestFollowAll_SegmentRemovedInLiveStore(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "a")
	for i := 1; i <= 3; i++ {
		w, err := OpenWriter(dir, DefaultLimits)
		require.NoError(t, err)
		writeRec(t, w, at(i), fmt.Sprint(i), "")
		require.NoError(t, w.Close())
	}
	require.NoError(t, os.Remove(filepath.Join(dir, segmentName(2))))

	var got []string
	err := FollowAll(testCtx(t), []string{root}, Cursor{dir: {Segment: 1}}, nil, time.Millisecond, func(r Record) error {
		got = append(got, r.Msg)
		return nil
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), filepath.Join(dir, "00000002.jsonl"))
	assert.Contains(t, err.Error(), "removed")
	assert.Empty(t, got, "a failed poll emits nothing")
}

// A store in the cursor that is gone before following starts was
// removed like any other store: it is dropped, and the rest are
// followed.
func TestFollowAll_CursorStoreGoneAtStart(t *testing.T) {
	root := t.TempDir()
	a := openStore(t, root, "a")
	p := openStore(t, root, "web-proxy")
	writeRec(t, a, at(1), "a1", "")
	writeRec(t, p, at(2), "p1", "")
	_, cur, err := TailAll([]string{root}, 10, nil)
	require.NoError(t, err)
	require.NoError(t, p.Close())
	require.NoError(t, os.RemoveAll(filepath.Join(root, "web-proxy")))

	out, stop := followAll(t, []string{root}, cur)
	writeRec(t, a, at(3), "a2", "")
	receive(t, out, "a2")
	expectNoMore(t, out, a)
	assert.NoError(t, stop())
}

// A root removed while following takes its stores with it: they are
// dropped, and the stores under the other roots are still followed.
func TestFollowAll_RootRemovedWhileFollowing(t *testing.T) {
	user := t.TempDir()
	helper := filepath.Join(t.TempDir(), "helper-root")
	d := openStore(t, user, "daemon")
	h := openStore(t, helper, "helper")
	writeRec(t, d, at(1), "d1", "")
	writeRec(t, h, at(2), "h1", "")
	_, cur, err := TailAll([]string{user, helper}, 10, nil)
	require.NoError(t, err)

	out, stop := followAll(t, []string{user, helper}, cur)
	writeRec(t, h, at(3), "h2", "")
	receive(t, out, "h2")
	require.NoError(t, h.Close())
	require.NoError(t, os.RemoveAll(helper))

	writeRec(t, d, at(4), "d2", "")
	receive(t, out, "d2")
	expectNoMore(t, out, d)
	assert.NoError(t, stop())
}

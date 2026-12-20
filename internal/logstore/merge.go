package logstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Cursor is a place in every store under a set of roots: store
// directory to position. A root is a directory of stores; every
// directory under it is one store. Keys are each store's full path, so
// stores of the same name under two roots never share a position.
type Cursor map[string]Position

// storeRecord is a record and the store directory it came from.
type storeRecord struct {
	store string
	r     Record
}

// TailAll returns the last n records keep accepts (nil accepts all)
// across every store under roots, merged by time, and a cursor just past
// each store's newest complete line. A missing root and a store with no
// segment yet are skipped.
func TailAll(roots []string, n int, keep func(Record) bool) ([]Record, Cursor, error) {
	if n < 0 {
		return nil, nil, fmt.Errorf("logstore: tail of %d lines", n)
	}
	// Each store's last n are its newest n because a store is in time
	// order: its one writer appends records as they happen.
	rs, cur, err := historyAll(roots, func(dir string) ([]Record, Position, error) {
		return Tail(dir, n, keep)
	})
	if err != nil {
		return nil, nil, err
	}
	return rs[max(0, len(rs)-n):], cur, nil
}

// SinceAll returns every record keep accepts (nil accepts all) whose
// Time is at or after t, across every store under roots, merged by time,
// and a cursor just past each store's newest complete line.
func SinceAll(roots []string, t time.Time, keep func(Record) bool) ([]Record, Cursor, error) {
	return historyAll(roots, func(dir string) ([]Record, Position, error) {
		return Since(dir, t, keep)
	})
}

// historyAll runs read on each store under roots and merges the results.
func historyAll(roots []string, read func(dir string) ([]Record, Position, error)) ([]Record, Cursor, error) {
	dirs, err := listAllStores(roots)
	if err != nil {
		return nil, nil, err
	}
	var all []storeRecord
	cur := Cursor{}
	for _, dir := range dirs {
		rs, pos, err := read(dir)
		if errors.Is(err, ErrNoStore) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		for _, r := range rs {
			all = append(all, storeRecord{store: dir, r: r})
		}
		cur[dir] = pos
	}
	if len(cur) == 0 {
		return nil, nil, fmt.Errorf("logstore: %w: no store with a segment under %s", ErrNoStore, strings.Join(roots, ", "))
	}
	return sortMerged(all), cur, nil
}

// FollowAll emits each record keep accepts (nil accepts all) after from,
// across every store under roots, checking for new lines every poll. A
// store not in from, including one created while following, is read
// from its first segment; a store whose directory is removed is dropped.
// A root missing at one poll is looked for again at the next. Each
// poll's records are emitted in time order. It returns nil when ctx
// ends and the error when emit fails or any remaining store or root
// cannot be read.
func FollowAll(ctx context.Context, roots []string, from Cursor, keep func(Record) bool, poll time.Duration, emit func(Record) error) error {
	followers := map[string]*follower{}
	defer func() {
		for _, fl := range followers {
			fl.close()
		}
	}()
	for dir, pos := range from {
		followers[dir] = &follower{dir: dir, seg: pos.Segment, off: pos.Offset}
	}
	for {
		if ctx.Err() != nil {
			return nil
		}
		dirs, err := listAllStores(roots)
		if err != nil {
			return err
		}
		for _, dir := range dirs {
			if _, ok := followers[dir]; ok {
				continue
			}
			seqs, err := listSegments(dir)
			if err != nil {
				return fmt.Errorf("logstore: %w", err)
			}
			if len(seqs) == 0 {
				continue
			}
			followers[dir] = &follower{dir: dir, seg: seqs[0]}
		}
		var batch []storeRecord
		for _, dir := range slices.Sorted(maps.Keys(followers)) {
			seqs, err := listSegments(dir)
			if err != nil {
				err = fmt.Errorf("logstore: %w", err)
			} else {
				err = followers[dir].restartIfReplaced(seqs)
			}
			if err == nil {
				err = followers[dir].advance(seqs, keep, func(r Record) error {
					batch = append(batch, storeRecord{store: dir, r: r})
					return nil
				})
			}
			if err == nil {
				continue
			}
			// Removing a whole store is deliberate (orphan GC removes a
			// torn-down project's), so it loses no lines anyone wants. A
			// segment gone from a store that still exists is still lost.
			if _, serr := os.Stat(dir); errors.Is(serr, fs.ErrNotExist) {
				followers[dir].close()
				delete(followers, dir)
				continue
			}
			return err
		}
		for _, r := range sortMerged(batch) {
			if err := emit(r); err != nil {
				return err
			}
		}
		if !sleep(ctx, poll) {
			return nil
		}
	}
}

// restartIfReplaced moves the follower to the start of its store when
// the store was removed and created again since the follower opened its
// segment, as tearing a project down and bringing it back within one
// poll does. The new store numbers its segments from 1 again, so its
// segments are numbered at or below the follower's, and the follower's
// segment name is missing or names a different file. In a store that
// was not replaced, the follower's segment is gone only once the sweep
// deleted it, and the sweep leaves a later segment listed. Left alone,
// the follower would wait on the old file and miss every new line.
func (fl *follower) restartIfReplaced(seqs []uint64) error {
	if fl.f == nil {
		return nil
	}
	if len(seqs) == 0 || seqs[len(seqs)-1] > fl.seg {
		return nil
	}
	path := filepath.Join(fl.dir, segmentName(fl.seg))
	onDisk, err := os.Stat(path)
	if err == nil {
		held, err := fl.f.Stat()
		if err != nil {
			return fmt.Errorf("logstore: stat open %s: %w", path, err)
		}
		if os.SameFile(onDisk, held) {
			return nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("logstore: %w", err)
	}
	fl.close()
	fl.seg, fl.off = seqs[0], 0
	return nil
}

// sortMerged orders records by Time, then store directory, then the
// order given, which callers build store by store in file order.
func sortMerged(all []storeRecord) []Record {
	slices.SortStableFunc(all, func(a, b storeRecord) int {
		return cmp.Or(a.r.Time.Compare(b.r.Time), cmp.Compare(a.store, b.store))
	})
	out := make([]Record, len(all))
	for i, sr := range all {
		out[i] = sr.r
	}
	return out
}

// RootError is a root of stores that exists but could not be listed.
type RootError struct {
	Root string
	Err  error
}

func (e *RootError) Error() string {
	return fmt.Sprintf("logstore: list stores in %s: %v", e.Root, e.Err)
}

func (e *RootError) Unwrap() error { return e.Err }

// listAllStores returns the directory of every store under roots, root
// by root, each root's in ascending name order. A missing root holds no
// stores: the root helper's does not exist before install. A root that
// exists but cannot be read is a *RootError, so stores the reader is not
// allowed to see are never left out silently.
func listAllStores(roots []string) ([]string, error) {
	var dirs []string
	for _, root := range roots {
		names, err := listStores(root)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, &RootError{Root: root, Err: err}
		}
		for _, name := range names {
			dirs = append(dirs, filepath.Join(root, name))
		}
	}
	return dirs, nil
}

// listStores returns the names of the stores under root, ascending.
// Entries other than directories are ignored, as listSegments ignores
// files that are not segments.
func listStores(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

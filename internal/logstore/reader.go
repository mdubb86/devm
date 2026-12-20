package logstore

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Position is a place in the store: the byte offset just past the last
// complete line read from a segment.
type Position struct {
	Segment uint64
	Offset  int64
}

// ErrNoStore is returned when the store directory is missing or holds
// no segment.
var ErrNoStore = errors.New("no log store")

const blockSize = 64 << 10

// Tail returns the last n records keep accepts (nil accepts all),
// oldest first, and the position just past the newest complete line.
// It reads segments newest first, backwards, and stops once it has n.
func Tail(dir string, n int, keep func(Record) bool) ([]Record, Position, error) {
	if n < 0 {
		return nil, Position{}, fmt.Errorf("logstore: tail of %d lines", n)
	}
	seqs, err := storeSegments(dir)
	if err != nil {
		return nil, Position{}, err
	}
	afterList()
	var newestFirst []Record
	var pos Position
	for i := len(seqs) - 1; i >= 0; i-- {
		if i < len(seqs)-1 && len(newestFirst) >= n {
			break
		}
		path := filepath.Join(dir, segmentName(seqs[i]))
		end, err := readBackward(path, i < len(seqs)-1, func(line []byte, off int64) (bool, error) {
			if len(newestFirst) >= n {
				return false, nil
			}
			r, err := parseAt(path, line, off)
			if err != nil {
				return false, err
			}
			if keep == nil || keep(r) {
				newestFirst = append(newestFirst, r)
			}
			return len(newestFirst) < n, nil
		})
		// The sweep deletes closed segments from the oldest end, so one
		// gone since the listing aged out, along with everything older.
		if i < len(seqs)-1 && errors.Is(err, errRemoved) {
			break
		}
		if err != nil {
			return nil, Position{}, err
		}
		if i == len(seqs)-1 {
			pos = Position{Segment: seqs[i], Offset: end}
		}
	}
	slices.Reverse(newestFirst)
	return newestFirst, pos, nil
}

// Since returns every record keep accepts (nil accepts all) whose Time
// is at or after t, in file order, and the position just past the
// newest complete line.
func Since(dir string, t time.Time, keep func(Record) bool) ([]Record, Position, error) {
	seqs, err := storeSegments(dir)
	if err != nil {
		return nil, Position{}, err
	}
	afterList()
	var out []Record
	var pos Position
	for i, seq := range seqs {
		path := filepath.Join(dir, segmentName(seq))
		closed := i < len(seqs)-1
		if closed {
			info, err := os.Stat(path)
			// The sweep deletes closed segments from the oldest end, so one
			// gone since the listing aged out before it could be read.
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, Position{}, fmt.Errorf("logstore: %w", err)
			}
			// A closed segment's mtime is the time of its last line, so one
			// modified before t holds no record at or after t.
			if info.ModTime().Before(t) {
				continue
			}
		}
		end, err := readForward(path, 0, closed, func(line []byte, off int64) error {
			r, err := parseAt(path, line, off)
			if err != nil {
				return err
			}
			if !r.Time.Before(t) && (keep == nil || keep(r)) {
				out = append(out, r)
			}
			return nil
		})
		if closed && errors.Is(err, errRemoved) {
			continue
		}
		if err != nil {
			return nil, Position{}, err
		}
		pos = Position{Segment: seq, Offset: end}
	}
	return out, pos, nil
}

// Follow emits each record keep accepts (nil accepts all) after from,
// in order, checking for new lines every poll. It returns nil when ctx
// ends and the error when emit fails. A segment deleted before the
// follower opened it is an error, never a silent jump.
func Follow(ctx context.Context, dir string, from Position, keep func(Record) bool, poll time.Duration, emit func(Record) error) error {
	fl := &follower{dir: dir, seg: from.Segment, off: from.Offset}
	defer fl.close()
	for {
		if ctx.Err() != nil {
			return nil
		}
		seqs, err := listSegments(dir)
		if err != nil {
			return fmt.Errorf("logstore: %w", err)
		}
		if err := fl.advance(seqs, keep, emit); err != nil {
			return err
		}
		if !sleep(ctx, poll) {
			return nil
		}
	}
}

// sleep waits for d and reports false if ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// follower is a place in one store that reads forward from there. It
// keeps its segment open, so a segment deleted after it was opened (the
// sweep ages out a segment the follower sat idle at the end of) is
// still read to its end.
type follower struct {
	dir string
	seg uint64
	off int64
	// f is segment seg once opened.
	f *os.File
}

// advance calls fn with each record keep accepts after the follower's
// place, moving through every segment closed since, and stops at the
// end of the newest. seqs is the store's segments, listed before
// advance is called. Listing before reading makes one read enough: the
// writer creates seg+1 only after closing seg, so if a later segment is
// listed, the read below sees all of seg.
func (fl *follower) advance(seqs []uint64, keep func(Record) bool, fn func(Record) error) error {
	for {
		path := filepath.Join(fl.dir, segmentName(fl.seg))
		if fl.f == nil {
			f, err := openForRead(path)
			if errors.Is(err, errRemoved) {
				return removedError(fl.dir, fl.seg)
			}
			if err != nil {
				return err
			}
			fl.f = f
		}
		closed := len(seqs) > 0 && seqs[len(seqs)-1] > fl.seg
		var err error
		fl.off, err = readFrom(fl.f, path, fl.off, closed, func(line []byte, at int64) error {
			r, err := parseAt(path, line, at)
			if err != nil {
				return err
			}
			if keep != nil && !keep(r) {
				return nil
			}
			return fn(r)
		})
		if err != nil {
			return err
		}
		if !closed {
			return nil
		}
		if !slices.Contains(seqs, fl.seg+1) {
			return removedError(fl.dir, fl.seg+1)
		}
		fl.close()
		fl.seg, fl.off = fl.seg+1, 0
	}
}

func (fl *follower) close() {
	if fl.f != nil {
		_ = fl.f.Close()
		fl.f = nil
	}
}

func removedError(dir string, seq uint64) error {
	return fmt.Errorf("logstore: %s was removed before it was read to the end", filepath.Join(dir, segmentName(seq)))
}

// storeSegments lists dir's segments, which must exist and form a
// contiguous run: the sweep deletes only from the oldest end, so a gap
// means lines were lost.
func storeSegments(dir string) ([]uint64, error) {
	seqs, err := listSegments(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("logstore: %w: %s does not exist", ErrNoStore, dir)
	}
	if err != nil {
		return nil, fmt.Errorf("logstore: %w", err)
	}
	if len(seqs) == 0 {
		return nil, fmt.Errorf("logstore: %w: %s holds no segment", ErrNoStore, dir)
	}
	for i := 1; i < len(seqs); i++ {
		if seqs[i] != seqs[i-1]+1 {
			return nil, fmt.Errorf("logstore: %s is missing between %s and %s",
				filepath.Join(dir, segmentName(seqs[i-1]+1)), segmentName(seqs[i-1]), segmentName(seqs[i]))
		}
	}
	return seqs, nil
}

func parseAt(path string, line []byte, off int64) (Record, error) {
	r, err := ParseRecord(line)
	if err != nil {
		return Record{}, fmt.Errorf("logstore: %s at byte %d: %w", path, off, err)
	}
	return r, nil
}

func tornError(path string, off int64) error {
	return fmt.Errorf("logstore: %s: torn line at byte %d in a closed segment", path, off)
}

// errRemoved marks a segment that was listed but gone by the time it
// was opened.
var errRemoved = errors.New("removed while being read")

// afterList runs between listing a store and reading it. Tests use it to
// remove a segment in that window.
var afterList = func() {}

func openForRead(path string) (*os.File, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("logstore: %s was %w", path, errRemoved)
	}
	if err != nil {
		return nil, fmt.Errorf("logstore: %w", err)
	}
	return f, nil
}

// readForward calls fn with each complete line of path from offset
// from, without its newline, and returns the offset just past the last
// one. Trailing bytes with no newline are a line still being written,
// or, when closed, a torn line.
func readForward(path string, from int64, closed bool, fn func(line []byte, off int64) error) (int64, error) {
	f, err := openForRead(path)
	if err != nil {
		return from, err
	}
	defer func() { _ = f.Close() }()
	return readFrom(f, path, from, closed, fn)
}

// readFrom is readForward over f, which is open on path.
func readFrom(f *os.File, path string, from int64, closed bool, fn func(line []byte, off int64) error) (int64, error) {
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return from, fmt.Errorf("logstore: %s: %w", path, err)
	}
	br := bufio.NewReaderSize(f, blockSize)
	off := from
	for {
		line, err := br.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			if len(line) > 0 && closed {
				return off, tornError(path, off)
			}
			return off, nil
		}
		if err != nil {
			return off, fmt.Errorf("logstore: %s: %w", path, err)
		}
		if err := fn(line[:len(line)-1], off); err != nil {
			return off, err
		}
		off += int64(len(line))
	}
}

// readBackward calls fn with each complete line of path, newest first,
// without its newline, until fn returns false. It returns the offset
// just past the last complete line; trailing bytes after it are
// handled as in readForward.
func readBackward(path string, closed bool, fn func(line []byte, off int64) (bool, error)) (int64, error) {
	f, err := openForRead(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("logstore: %w", err)
	}
	// buf holds the bytes of the file from start to the end of the
	// lines not yet handed to fn.
	start := info.Size()
	var buf []byte
	prepend := func() (bool, error) {
		if start == 0 {
			return false, nil
		}
		n := min(int64(blockSize), start)
		block := make([]byte, n, n+int64(len(buf)))
		if _, err := f.ReadAt(block, start-n); err != nil {
			return false, fmt.Errorf("logstore: %s: %w", path, err)
		}
		buf = append(block, buf...)
		start -= n
		return true, nil
	}

	var end int64
	for {
		if i := bytes.LastIndexByte(buf, '\n'); i >= 0 {
			end = start + int64(i) + 1
			buf = buf[:i+1]
			break
		}
		more, err := prepend()
		if err != nil {
			return 0, err
		}
		if !more {
			buf = nil
			break
		}
	}
	if closed && end != info.Size() {
		return 0, tornError(path, end)
	}

	for len(buf) > 0 {
		i := bytes.LastIndexByte(buf[:len(buf)-1], '\n')
		if i < 0 && start > 0 {
			if _, err := prepend(); err != nil {
				return 0, err
			}
			continue
		}
		more, err := fn(buf[i+1:len(buf)-1], start+int64(i)+1)
		if err != nil {
			return 0, err
		}
		if !more {
			break
		}
		buf = buf[:i+1]
	}
	return end, nil
}

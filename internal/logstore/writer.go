package logstore

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// Limits bound the store. A segment is closed once the next line would
// take it past SegmentBytes; closed segments are deleted once older
// than MaxAge, then oldest first until the store fits in TotalBytes.
type Limits struct {
	SegmentBytes int64
	TotalBytes   int64
	MaxAge       time.Duration
}

// DefaultLimits are the limits the daemon's store runs with.
var DefaultLimits = Limits{SegmentBytes: 10 << 20, TotalBytes: 500 << 20, MaxAge: 30 * 24 * time.Hour}

// ChildLimits are the limits every store other than the daemon's runs
// with.
var ChildLimits = Limits{SegmentBytes: 10 << 20, TotalBytes: 100 << 20, MaxAge: 30 * 24 * time.Hour}

// Options configure a [Writer]. DirMode is the store directory's mode
// and FileMode each segment's; both are set exactly, whatever the
// process umask.
type Options struct {
	Limits   Limits
	DirMode  fs.FileMode
	FileMode fs.FileMode
}

func defaultOptions(limits Limits) Options {
	return Options{Limits: limits, DirMode: 0o700, FileMode: 0o600}
}

// validate rejects a field left at its zero value, which would make a
// store nobody can open or one that rotates or sweeps on every line.
func (o Options) validate() error {
	var errs []error
	if o.DirMode == 0 {
		errs = append(errs, errors.New("DirMode is unset"))
	}
	if o.FileMode == 0 {
		errs = append(errs, errors.New("FileMode is unset"))
	}
	if o.Limits.SegmentBytes <= 0 {
		errs = append(errs, fmt.Errorf("Limits.SegmentBytes is %d", o.Limits.SegmentBytes))
	}
	if o.Limits.TotalBytes <= 0 {
		errs = append(errs, fmt.Errorf("Limits.TotalBytes is %d", o.Limits.TotalBytes))
	}
	if o.Limits.MaxAge <= 0 {
		errs = append(errs, fmt.Errorf("Limits.MaxAge is %s", o.Limits.MaxAge))
	}
	return errors.Join(errs...)
}

// ErrNotOneLine is returned by [Writer.Write] for input that is not
// exactly one newline-terminated line.
var ErrNotOneLine = errors.New("logstore: write is not exactly one line")

// ErrWriterClosed is returned by [Writer.Write] after [Writer.Close].
var ErrWriterClosed = errors.New("logstore: writer closed")

const sweepInterval = time.Hour

// lockRetry is how often [OpenWriterWait] tries the lock again.
const lockRetry = 20 * time.Millisecond

// onLockBusy runs each time [OpenWriterWait] finds the lock held. Tests
// use it to release the lock while the writer waits.
var onLockBusy = func() {}

// errLocked marks a store another writer holds.
var errLocked = errors.New("already open by another writer")

// lockName is the file in the store directory a [Writer] holds an
// exclusive flock on. A second writer would start its own segment
// while the first kept writing an older one that followers have
// already left, so only one writer may have the store open.
const lockName = "writer.lock"

// Writer appends lines to the newest segment of a store directory.
// It is safe for concurrent use.
type Writer struct {
	dir  string
	opts Options

	// f is nil between closing a full segment and opening the next one;
	// a failed open leaves it nil so the next Write retries seq+1.
	mu     sync.Mutex
	f      *os.File
	seq    uint64
	size   int64
	closed bool

	// writeFile appends p to the open segment; tests replace it to
	// force a short write.
	writeFile func(f *os.File, p []byte) (int, error)

	lock      *os.File
	ticks     <-chan time.Time
	stopTicks func()
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

// OpenWriter is [OpenWriterWith] with the store private to its owner:
// directory 0700, segments 0600.
func OpenWriter(dir string, limits Limits) (*Writer, error) {
	return OpenWriterWith(dir, defaultOptions(limits))
}

// OpenWriterWith opens the store at dir, creating it if missing, and
// starts a new segment numbered one past the highest existing one. It
// fails while another writer has the store open. It sweeps once
// immediately and then hourly until [Writer.Close].
func OpenWriterWith(dir string, o Options) (*Writer, error) {
	return OpenWriterWait(dir, o, 0)
}

// OpenWriterWait is [OpenWriterWith], except that while another writer
// has the store open it tries again until wait has passed, then fails
// naming dir. It is for a writer that replaces one known to be exiting.
func OpenWriterWait(dir string, o Options, wait time.Duration) (*Writer, error) {
	if wait < 0 {
		return nil, fmt.Errorf("logstore: open %s: negative wait %s", dir, wait)
	}
	t := time.NewTicker(sweepInterval)
	w, err := openWriter(dir, o, wait, t.C, t.Stop)
	if err != nil {
		t.Stop()
		return nil, err
	}
	return w, nil
}

// openWriter is [OpenWriterWait] with the periodic sweep driven by
// ticks. Close calls stopTicks.
func openWriter(dir string, o Options, wait time.Duration, ticks <-chan time.Time, stopTicks func()) (*Writer, error) {
	if err := o.validate(); err != nil {
		return nil, fmt.Errorf("logstore: options for %s: %w", dir, err)
	}
	if err := makeStoreDir(dir, o.DirMode); err != nil {
		return nil, err
	}
	lock, err := lockStoreWait(dir, wait)
	if err != nil {
		return nil, err
	}
	seqs, err := listSegments(dir)
	if err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("logstore: %w", err)
	}
	var seq uint64 = 1
	if len(seqs) > 0 {
		seq = seqs[len(seqs)-1] + 1
	}
	w := &Writer{
		dir: dir, opts: o, writeFile: (*os.File).Write,
		lock: lock, ticks: ticks, stopTicks: stopTicks,
		stop: make(chan struct{}), done: make(chan struct{}),
	}
	if err := w.openSegment(seq); err != nil {
		_ = lock.Close()
		return nil, err
	}
	if err := w.sweep(); err != nil {
		_ = w.f.Close()
		_ = lock.Close()
		return nil, fmt.Errorf("logstore: sweep %s: %w", dir, err)
	}
	go w.sweepLoop()
	return w, nil
}

// makeStoreDir creates dir if missing and sets its mode to mode.
func makeStoreDir(dir string, mode fs.FileMode) error {
	if err := os.MkdirAll(dir, mode); err != nil {
		return fmt.Errorf("logstore: create %s: %w", dir, err)
	}
	if err := os.Chmod(dir, mode); err != nil {
		return fmt.Errorf("logstore: %w", err)
	}
	return nil
}

// lockStoreWait is lockStore, trying again until wait has passed while
// another writer holds the lock.
func lockStoreWait(dir string, wait time.Duration) (*os.File, error) {
	deadline := time.Now().Add(wait)
	for {
		lock, err := lockStore(dir)
		if wait == 0 || !errors.Is(err, errLocked) {
			return lock, err
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("logstore: %s is %w, still after %s", dir, errLocked, wait)
		}
		onLockBusy()
		time.Sleep(lockRetry)
	}
}

// lockStore takes the store's writer lock. Closing the returned file
// releases it.
func lockStore(dir string) (*os.File, error) {
	path := filepath.Join(dir, lockName)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("logstore: open %s: %w", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("logstore: %s is %w", dir, errLocked)
		}
		return nil, fmt.Errorf("logstore: lock %s: %w", path, err)
	}
	return f, nil
}

// Write appends p, which must be exactly one line ending in '\n', in a
// single write so concurrent writers never interleave within a line.
// When the sweep that follows a rotation fails, the line is still
// written and Write returns len(p) with the sweep error. A line the
// file takes only part of is cut back off, so a segment holds whole
// lines only.
func (w *Writer) Write(p []byte) (int, error) {
	if len(p) == 0 || p[len(p)-1] != '\n' || bytes.IndexByte(p, '\n') != len(p)-1 {
		return 0, ErrNotOneLine
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, ErrWriterClosed
	}
	if w.f != nil && w.size > 0 && w.size+int64(len(p)) > w.opts.Limits.SegmentBytes {
		f := w.f
		w.f = nil
		if err := f.Close(); err != nil {
			return 0, fmt.Errorf("logstore: close %s: %w", f.Name(), err)
		}
	}
	var sweepErr error
	if w.f == nil {
		if err := w.openSegment(w.seq + 1); err != nil {
			return 0, err
		}
		if err := w.sweep(); err != nil {
			sweepErr = fmt.Errorf("logstore: sweep %s: %w", w.dir, err)
		}
	}
	n, err := w.writeFile(w.f, p)
	if err != nil {
		err = fmt.Errorf("logstore: write %s: %w", w.f.Name(), err)
		if n > 0 {
			// The segment is opened O_APPEND, so the next line lands at
			// the end the truncate leaves.
			if terr := w.f.Truncate(w.size); terr != nil {
				w.size += int64(n)
				return n, errors.Join(err, fmt.Errorf("logstore: cut partial line from %s: %w", w.f.Name(), terr), sweepErr)
			}
		}
		return 0, errors.Join(err, sweepErr)
	}
	w.size += int64(n)
	return n, sweepErr
}

// Close stops the hourly sweep, closes the open segment and releases
// the store for another writer. Calls after the first return nil.
func (w *Writer) Close() error {
	var err error
	w.closeOnce.Do(func() {
		close(w.stop)
		<-w.done
		w.stopTicks()
		w.mu.Lock()
		defer w.mu.Unlock()
		w.closed = true
		if w.f != nil {
			if cerr := w.f.Close(); cerr != nil {
				err = fmt.Errorf("logstore: close %s: %w", w.f.Name(), cerr)
			}
			w.f = nil
		}
		if cerr := w.lock.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("logstore: release %s: %w", filepath.Join(w.dir, lockName), cerr))
		}
	})
	return err
}

// openSegment creates segment seq, and the store directory if it was
// removed, and makes it the open one. Callers hold w.mu or own w
// exclusively.
func (w *Writer) openSegment(seq uint64) error {
	if err := makeStoreDir(w.dir, w.opts.DirMode); err != nil {
		return err
	}
	path := filepath.Join(w.dir, segmentName(seq))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_APPEND, w.opts.FileMode)
	if err != nil {
		return fmt.Errorf("logstore: open segment: %w", err)
	}
	if err := f.Chmod(w.opts.FileMode); err != nil {
		_ = f.Close()
		return fmt.Errorf("logstore: %w", err)
	}
	w.f, w.seq, w.size = f, seq, 0
	return nil
}

// sweep deletes the oldest closed segments while they are older than
// MaxAge, then while the store, open segment included, exceeds
// TotalBytes. It only ever deletes from the oldest end, so the
// remaining segments stay a contiguous run a reader can walk.
// Callers hold w.mu or own w exclusively.
func (w *Writer) sweep() error {
	seqs, err := listSegments(w.dir)
	if err != nil {
		return err
	}
	type segment struct {
		path string
		size int64
	}
	cutoff := time.Now().Add(-w.opts.Limits.MaxAge)
	total := w.size
	var kept []segment
	aging := true
	for _, seq := range seqs {
		if seq == w.seq {
			continue
		}
		path := filepath.Join(w.dir, segmentName(seq))
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if aging && info.ModTime().Before(cutoff) {
			if err := os.Remove(path); err != nil {
				return err
			}
			continue
		}
		aging = false
		kept = append(kept, segment{path: path, size: info.Size()})
		total += info.Size()
	}
	for _, s := range kept {
		if total <= w.opts.Limits.TotalBytes {
			break
		}
		if err := os.Remove(s.path); err != nil {
			return err
		}
		total -= s.size
	}
	return nil
}

func (w *Writer) sweepLoop() {
	defer close(w.done)
	for {
		select {
		case <-w.stop:
			return
		case <-w.ticks:
			w.mu.Lock()
			err := w.periodic()
			w.mu.Unlock()
			if err != nil {
				fmt.Fprintf(os.Stderr, "logstore: %v\n", err)
			}
		}
	}
}

// periodic moves to a new segment when the open one is no longer in the
// store (its file or the whole directory was removed, so lines written
// to it would reach no reader), then sweeps. Callers hold w.mu.
func (w *Writer) periodic() error {
	if w.f != nil {
		gone, err := w.segmentGone()
		if err != nil {
			return err
		}
		if gone {
			f := w.f
			w.f = nil
			if err := f.Close(); err != nil {
				return fmt.Errorf("close %s: %w", f.Name(), err)
			}
			if err := w.openSegment(w.seq + 1); err != nil {
				return err
			}
			if err := w.relockIfGone(); err != nil {
				return err
			}
		}
	}
	if err := w.sweep(); err != nil {
		return fmt.Errorf("sweep %s: %w", w.dir, err)
	}
	return nil
}

// relockIfGone takes the writer lock again when its file went with a
// removed store directory, so a second writer stays refused. Callers
// hold w.mu.
func (w *Writer) relockIfGone() error {
	path := filepath.Join(w.dir, lockName)
	onDisk, err := os.Stat(path)
	if err == nil {
		held, err := w.lock.Stat()
		if err != nil {
			return fmt.Errorf("stat open %s: %w", path, err)
		}
		if os.SameFile(onDisk, held) {
			return nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	lock, err := lockStore(w.dir)
	if err != nil {
		return err
	}
	old := w.lock
	w.lock = lock
	if err := old.Close(); err != nil {
		return fmt.Errorf("release removed %s: %w", path, err)
	}
	return nil
}

// segmentGone reports whether the open segment's path no longer names
// the file being written.
func (w *Writer) segmentGone() (bool, error) {
	onDisk, err := os.Stat(w.f.Name())
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat %s: %w", w.f.Name(), err)
	}
	open, err := w.f.Stat()
	if err != nil {
		return false, fmt.Errorf("stat open %s: %w", w.f.Name(), err)
	}
	return !os.SameFile(onDisk, open), nil
}

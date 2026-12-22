// devm-setsid-shim runs a child that must outlive the devm daemon (a
// project's iron-proxy): it puts the child in a new session detached
// from the daemon's process tree, and writes the child's output into a
// log store of its own, so that output survives the daemon dying too.
//
//	devm-setsid-shim --log-store DIR --source S --project P -- CHILD ARGS...
//
// # Session detach
//
// The shim's own SysProcAttr can't Setsid (pexec makes the shim a
// process group leader before exec, and setsid(2) refuses process
// group leaders). Instead the shim spawns CHILD as its own child with
// SysProcAttr.Setsid = true — Go's runtime runs Setsid post-fork
// pre-exec in the child, which is not a pgroup leader yet (its pgid
// is inherited from the shim). setsid() succeeds; the child becomes
// session leader in a new session.
//
// # Signal handling
//
// The shim IGNORES termination signals (SIGTERM/HUP/INT/QUIT) because
// launchctl bootout of the daemon walks the daemon's session and
// delivers SIGTERM to every descendant sharing that session —
// including this shim. If the shim forwarded that signal to the
// child, the child would die on every devm install/upgrade, defeating
// the whole reason for the setsid. The child IS in its own session and
// won't receive the launchd SIGTERM directly; the shim's job is just
// to keep out of the way. If someone wants the child to stop, they
// signal its PID directly (supervisor.Stop does this: the supervisor
// records the shim's child as each run starts), NOT the shim.
//
// # Output
//
// The child writes to pipes the shim owns, never to anything the
// daemon holds: a pipe to the daemon breaks when the daemon dies, and
// the child's next write would raise EPIPE, whose SIGPIPE kills a Go
// program writing fd 1 or 2. The shim turns each line of the child's
// stdout and stderr into an INFO record in the store at DIR, with msg
// the line as written. When the store cannot be opened or written, the
// shim reports it on its own stderr and keeps draining the pipes, so
// the child never blocks on a full pipe and never sees EPIPE. Lines read
// while the store cannot be opened are dropped; the shim tries to open
// it again every [storeRetry], and the first record once it opens is a
// WARN counting the lines dropped.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/mdubb86/devm/internal/logstore"
	"github.com/mdubb86/devm/internal/setsidshim/shimargs"
)

// storeWait is how long the shim waits for the store's previous writer
// to let go of it: the shim of the child's last run, which exits once
// that child's pipes close.
const storeWait = 10 * time.Second

// storeRetry is how often the shim tries again to open a store it could
// not open. It is a string so the tests can shorten it with
// -ldflags "-X main.storeRetry=...".
var storeRetry = "30s"

const usage = "usage: devm-setsid-shim --" + shimargs.LogStore + " DIR --" + shimargs.Source + " S --" + shimargs.Project + " P -- CHILD [ARGS...]"

type config struct {
	store, source, project string
	child                  []string
}

func flagSet(c *config) *flag.FlagSet {
	fs := flag.NewFlagSet("devm-setsid-shim", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&c.store, shimargs.LogStore, "", "")
	fs.StringVar(&c.source, shimargs.Source, "", "")
	fs.StringVar(&c.project, shimargs.Project, "", "")
	return fs
}

func parseArgs(args []string) (config, error) {
	var c config
	fs := flagSet(&c)
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	// flag stops at "--" or at the first argument that is not a flag,
	// and consumes only the "--". So the child follows a "--" exactly
	// when the argument before it is "--" and the arguments before that
	// are all flags: a "--" that is a flag's value leaves its flag with
	// no value there.
	c.child = fs.Args()
	sep := len(args) - len(c.child) - 1
	if sep < 0 || args[sep] != "--" || flagSet(&config{}).Parse(args[:sep]) != nil {
		if len(c.child) > 0 {
			return config{}, fmt.Errorf("unexpected argument %q before --", c.child[0])
		}
		return config{}, errors.New("missing -- before the child command")
	}
	if c.store == "" {
		return config{}, fmt.Errorf("--%s is required", shimargs.LogStore)
	}
	if c.source == "" {
		return config{}, fmt.Errorf("--%s is required", shimargs.Source)
	}
	if c.project == "" {
		return config{}, fmt.Errorf("--%s is required", shimargs.Project)
	}
	if len(c.child) == 0 {
		return config{}, errors.New("no child command after --")
	}
	return c, nil
}

func main() {
	c, err := parseArgs(os.Args[1:])
	if err != nil {
		fatalf("%v\n%s", err, usage)
	}
	retry, err := time.ParseDuration(storeRetry)
	if err != nil || retry <= 0 {
		fatalf("store retry interval %q is not a positive duration", storeRetry)
	}

	// Ignore termination signals — see the package doc for the
	// launchctl-bootout rationale. signal.Ignore installs SIG_IGN
	// for the listed signals; Go's runtime never dispatches them
	// to any handler, and they don't kill the shim.
	//
	// Must be installed BEFORE cmd.Start(): a signal arriving between
	// Start and Ignore would hit Go's default disposition (kill the
	// shim on SIGTERM/HUP/INT/QUIT), leaving the child orphaned.
	//
	// SIGPIPE is in the ignore set too: Go's runtime terminates the
	// program on SIGPIPE for writes to fd 1 or fd 2, and the shim's
	// stderr may be a pipe to a daemon that has died. Ignoring lets
	// the write return EPIPE instead of killing the shim, which would
	// leave the child's pipes with no reader.
	signal.Ignore(syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGPIPE)

	outR, outW, err := os.Pipe()
	if err != nil {
		fatalf("stdout pipe: %v", err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		fatalf("stderr pipe: %v", err)
	}

	cmd := exec.Command(c.child[0], c.child[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = outW
	cmd.Stderr = errW
	cmd.Env = os.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	// The child starts before the store is opened: the supervisor gives
	// a shim only a few seconds to start its child, and the store
	// may still be held by the previous run's shim for longer. Until
	// the store is open the child's output waits in its pipes.
	if err := cmd.Start(); err != nil {
		fatalf("start: %v", err)
	}
	// Close our copies of the write-ends. Only the child holds a
	// write-end now, so when the child exits the readers below see EOF.
	_ = outW.Close()
	_ = errW.Close()

	opts := logstore.Options{Limits: logstore.ChildLimits, DirMode: 0o700, FileMode: 0o600}
	sink := &storeSink{}
	log := newLogger(sink, c)
	stopRetry := make(chan struct{})
	retryDone := make(chan struct{})
	// The previous shim exits as soon as its child's pipes close, so
	// this wait, during which the child's writes can block, is
	// normally milliseconds.
	w, err := logstore.OpenWriterWait(c.store, opts, storeWait)
	if err != nil {
		warnf("open log store: %v; dropping the child's output and trying again every %s, reporting no further failures until it opens", err, retry)
		go func() {
			defer close(retryDone)
			retryOpen(c, opts, retry, sink, stopRetry)
		}()
	} else {
		sink.attach(w, nil)
		close(retryDone)
	}

	var readers sync.WaitGroup
	for _, r := range []io.Reader{outR, errR} {
		readers.Add(1)
		go func() {
			defer readers.Done()
			pump(r, log)
		}()
	}

	err = cmd.Wait()
	// Wait for the readers to drain what the child wrote before it
	// exited, or the tail of its output is lost.
	readers.Wait()
	close(stopRetry)
	<-retryDone
	if cerr := sink.close(); cerr != nil {
		warnf("close log store: %v", cerr)
	}

	if err == nil {
		os.Exit(0)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		os.Exit(exitErr.ExitCode())
	}
	fatalf("wait: %v", err)
}

// newLogger is the logger for the child's records, each carrying the
// shim's source and project.
func newLogger(dst io.Writer, c config) *slog.Logger {
	return slog.New(slog.NewJSONHandler(dst, nil).WithAttrs([]slog.Attr{
		slog.String("source", c.source), slog.String("project", c.project),
	}))
}

// retryOpen tries to open the store every interval until it opens or
// stop closes, then hands it to sink with a WARN record counting the
// lines dropped meanwhile, if any were. Its failures were reported with
// the first one, when the shim started.
func retryOpen(c config, opts logstore.Options, interval time.Duration, sink *storeSink, stop <-chan struct{}) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		w, err := logstore.OpenWriterWith(c.store, opts)
		if err != nil {
			continue
		}
		dropped := sink.attach(w, func(dropped int) []byte {
			var rec bytes.Buffer
			newLogger(&rec, c).Warn(droppedMsg(dropped), "dropped", dropped)
			return rec.Bytes()
		})
		warnf("%s", droppedMsg(dropped))
		return
	}
}

func droppedMsg(dropped int) string {
	return fmt.Sprintf("log store open after %d lines were dropped", dropped)
}

// pump logs each line read from src as an INFO record, until src
// EOFs. A line over [logstore.MaxLinePiece] bytes is logged in pieces
// cut as [logstore.LineSplitter] cuts them, every one after the first
// carrying "continued": true. Each stream has its own pump, so lines
// from stdout and stderr never run together.
func pump(src io.Reader, log *slog.Logger) {
	var lines logstore.LineSplitter
	emit := func(piece []byte, continued bool) {
		if continued {
			log.Info(string(piece), "continued", true)
			return
		}
		log.Info(string(piece))
	}
	chunk := make([]byte, 32<<10)
	for {
		n, rerr := src.Read(chunk)
		lines.Write(chunk[:n], emit)
		if rerr != nil {
			lines.Flush(emit)
			return
		}
	}
}

// storeSink is the record handler's destination: the store, or nowhere
// until it is open, counting the records dropped meanwhile. Only the
// first of a run of failed writes is reported on stderr, so a full disk
// cannot flood it with one report per line.
type storeSink struct {
	mu      sync.Mutex
	w       *logstore.Writer
	dropped int
	failing bool
}

// attach makes w the destination and returns how many records were
// dropped before it. When gap is not nil and records were dropped, the
// record gap builds from that count is written first, before any record
// a pump is waiting to write.
func (s *storeSink) attach(w *logstore.Writer, gap func(dropped int) []byte) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.w = w
	if gap != nil && s.dropped > 0 {
		s.writeLocked(gap(s.dropped))
	}
	return s.dropped
}

func (s *storeSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.w == nil {
		s.dropped++
		return len(p), nil
	}
	s.writeLocked(p)
	// A failure is reported by writeLocked: slog drops a handler's error.
	return len(p), nil
}

// close closes the store, or, when it never opened, reports how many
// records were dropped.
func (s *storeSink) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.w == nil {
		warnf("log store never opened; %d lines were dropped", s.dropped)
		return nil
	}
	return s.w.Close()
}

func (s *storeSink) writeLocked(p []byte) {
	_, err := s.w.Write(p)
	switch {
	case err != nil && !s.failing:
		s.failing = true
		warnf("%v; reporting no further failures until a write succeeds", err)
	case err == nil && s.failing:
		s.failing = false
		warnf("log store writes are succeeding again")
	}
}

func warnf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "devm-setsid-shim: "+format+"\n", args...)
}

func fatalf(format string, args ...any) {
	warnf(format, args...)
	os.Exit(1)
}

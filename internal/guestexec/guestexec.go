// Package guestexec is the one interface for running a command inside
// a project's guest VM. internal/sandbox/tart implements it over
// `tart exec`.
package guestexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// Command is one command to run in the guest.
type Command struct {
	Argv []string
	// Env is set for the command; nil sets nothing.
	Env map[string]string
	// Dir is the working directory; nil is the guest user's default.
	Dir *string
	// User runs the command as that user; nil is the guest's default
	// user (devm). "root" runs it through `sudo -n`, any other user
	// through `sudo -n -u <user>`.
	User *string
	// Stdin feeds the command; nil gives it no stdin.
	Stdin io.Reader
	// Stdout and Stderr receive the command's output; nil discards it.
	Stdout io.Writer
	Stderr io.Writer
}

// RunScript runs a bash script inside the guest as root and returns
// its stdout, stderr, exit code, and any transport error.
type RunScript = func(script string) (stdout, stderr string, exitCode int, err error)

// GuestExec runs commands inside a project's guest.
type GuestExec interface {
	// Run runs c in project's guest. err is non-nil only when the
	// command could not run or the transport to the guest failed;
	// otherwise exitCode is the guest command's exit code.
	Run(ctx context.Context, project string, c Command) (exitCode int, err error)
}

// TransportError means the guest agent could not be reached: tart
// exec failed with one of tart's transport-inactive markers in its
// stderr.
type TransportError struct {
	Project string
	Stderr  string
}

func (e *TransportError) Error() string {
	return fmt.Sprintf("could not reach the guest agent of %s: %s", e.Project, strings.TrimSpace(e.Stderr))
}

// retryTransportDelay is how long RunRetryTransport waits before its
// second run. A variable so tests can shorten it.
var retryTransportDelay = 2 * time.Second

// RunRetryTransport runs c, and runs it once more after a pause when
// the first run returns *TransportError: the guest agent's transport
// drops now and then and comes back. A guest command's own failure is
// returned as-is. A command with stdin, or with output writers, is
// refused: the first run may already have read the stdin, and its
// output would reach the writers ahead of the second run's.
func RunRetryTransport(ctx context.Context, g GuestExec, project string, c Command) (int, error) {
	if c.Stdin != nil {
		return -1, errors.New("guest exec: a command with stdin cannot be retried")
	}
	if c.Stdout != nil || c.Stderr != nil {
		return -1, errors.New("guest exec: a command with output writers cannot be retried")
	}
	code, err := g.Run(ctx, project, c)
	var te *TransportError
	if !errors.As(err, &te) {
		return code, err
	}
	select {
	case <-ctx.Done():
		return -1, errors.Join(err, ctx.Err())
	case <-time.After(retryTransportDelay):
	}
	return g.Run(ctx, project, c)
}

// lineLimit is the longest line a LineWriter passes on.
const lineLimit = 1 << 20

// LineTooLongError means a guest command wrote a line longer than
// Limit bytes. The line was not passed on.
type LineTooLongError struct {
	Limit int
}

func (e *LineTooLongError) Error() string {
	return fmt.Sprintf("guest command wrote a line longer than %d bytes", e.Limit)
}

// NewLineWriter returns a writer that calls onLine with each line
// written to it, without its '\n'. Close passes on a final line that
// has no '\n'. A line over 1 MiB is not passed on: the writer drops the
// input up to that line's end, carries on with the next line, and Close
// returns *LineTooLongError. Write never fails and always consumes all
// of its input: as a command's stdout, a Write error would make os/exec
// stop reading, and the command would die of a closed pipe. It is not
// safe for concurrent use.
func NewLineWriter(onLine func(line string)) io.WriteCloser {
	return &lineWriter{onLine: onLine}
}

type lineWriter struct {
	onLine func(string)
	buf    []byte
	// skipping drops input up to the next '\n', the rest of a line
	// over the limit.
	skipping bool
	tooLong  *LineTooLongError
}

func (w *lineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if w.skipping {
			if i < 0 {
				break
			}
			w.skipping = false
			p = p[i+1:]
			continue
		}
		if i < 0 {
			w.buf = append(w.buf, p...)
			p = nil
		} else {
			w.buf = append(w.buf, p[:i]...)
			p = p[i+1:]
		}
		if len(w.buf) > lineLimit {
			w.buf = w.buf[:0]
			w.skipping = i < 0
			w.tooLong = &LineTooLongError{Limit: lineLimit}
			continue
		}
		if i >= 0 {
			w.onLine(string(w.buf))
			w.buf = w.buf[:0]
		}
	}
	return n, nil
}

func (w *lineWriter) Close() error {
	if len(w.buf) > 0 {
		w.onLine(string(w.buf))
		w.buf = w.buf[:0]
	}
	if w.tooLong != nil {
		return w.tooLong
	}
	return nil
}

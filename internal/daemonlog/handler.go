package daemonlog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"sync"

	"github.com/mdubb86/devm/internal/logstore"
)

type projectKey struct{}

// WithProject binds project to ctx; records logged with ctx carry it.
func WithProject(ctx context.Context, project string) context.Context {
	return context.WithValue(ctx, projectKey{}, project)
}

// ProjectFrom returns the project bound to ctx, or "" when none is.
func ProjectFrom(ctx context.Context) string {
	p, _ := ctx.Value(projectKey{}).(string)
	return p
}

// NewHandler writes one JSON record per line to w, at INFO and above,
// with source on every record and project on records whose context
// carries one. A record w fails to take goes to os.Stderr instead.
func NewHandler(w io.Writer, source string) slog.Handler {
	jh := slog.NewJSONHandler(stderrFallback{w}, &slog.HandlerOptions{Level: slog.LevelInfo})
	base := projectHandler{Handler: jh}
	return sourcedHandler{Handler: base.WithAttrs(sourceAttrs(source, "")), base: base}
}

// Source returns a logger whose records go through the installed
// default handler under source, with project when it is not empty.
func Source(source, project string) *slog.Logger {
	h := slog.Default().Handler()
	if s, ok := h.(sourcedHandler); ok {
		h = s.base
	}
	return slog.New(h.WithAttrs(sourceAttrs(source, project)))
}

func sourceAttrs(source, project string) []slog.Attr {
	attrs := []slog.Attr{slog.String("source", source)}
	if project != "" {
		attrs = append(attrs, slog.String("project", project))
	}
	return attrs
}

// sourcedHandler keeps the handler from before source was bound, so
// [Source] can bind its own: a second WithAttrs would write the JSON
// key twice.
type sourcedHandler struct {
	slog.Handler
	base slog.Handler
}

// The sources of the records devm writes: the value of each record's
// source key, and what `devm logs --source` selects.
const (
	// SourceDaemon is the devm daemon's own records.
	SourceDaemon = "daemon"
	// SourceVM is a project VM's output, softnet's lines aside.
	SourceVM = "vm"
	// SourceSoftnet is softnet's lines from a VM's output.
	SourceSoftnet = "softnet"
	// SourceIronProxy is a project's iron-proxy output.
	SourceIronProxy = "iron-proxy"
	// SourceMutagen is the mutagen daemon's output.
	SourceMutagen = "mutagen"
	// SourceHelper is the root helper's records. They are the only
	// records in its store, which `devm logs` reads only when it may
	// want them.
	SourceHelper = "helper"
)

// Install makes a [NewHandler] handler the process default. slog then
// also routes the log package through it at INFO.
func Install(w io.Writer, source string) {
	slog.SetDefault(slog.New(NewHandler(w, source)))
}

const softnetPrefix = "[softnet] "

var errLineWriterClosed = errors.New("daemonlog: write to a closed line writer")

// LineWriter is [LineWriterLevel] at INFO.
func LineWriter(source, project string) io.WriteCloser {
	return LineWriterLevel(slog.LevelInfo, source, project)
}

// LineWriterLevel turns a child's output into records: each line is
// one record at level from [Source](source, project) with the line as
// msg. With source [SourceVM], a line starting "[softnet] " is source
// [SourceSoftnet] without the prefix. A line over
// [logstore.MaxLinePiece] bytes is cut into records as
// [logstore.LineSplitter] cuts it, every one after the first carrying
// "continued": true. Writes may split a line anywhere and may come from
// several goroutines, but a record is one line only if each line
// arrives in one piece: when two goroutines interleave the pieces of
// their lines, the lines are glued together. pexec does this, writing
// a line and its newline in two Writes from a stdout goroutine and a
// stderr goroutine, so a stdout and a stderr line at the same moment
// can become one record followed by an empty one. pexec also cuts a
// child line longer than 4 KiB into separate lines before they get
// here, so such a line becomes several records, none marked continued.
// Close logs a final line that has no newline.
func LineWriterLevel(level slog.Level, source, project string) io.WriteCloser {
	w := &lineWriter{log: Source(source, project), level: level}
	if source == SourceVM {
		w.softnet = Source(SourceSoftnet, project)
	}
	return w
}

type lineWriter struct {
	log     *slog.Logger
	level   slog.Level
	softnet *slog.Logger // nil unless softnet lines are split out

	mu     sync.Mutex
	lines  logstore.LineSplitter
	cur    *slog.Logger // the logger of the line being logged
	closed bool
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, errLineWriterClosed
	}
	w.lines.Write(p, w.emit)
	return len(p), nil
}

func (w *lineWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	w.lines.Flush(w.emit)
	return nil
}

// emit logs one piece of a line, choosing the line's logger on its
// first piece.
func (w *lineWriter) emit(piece []byte, continued bool) {
	if continued {
		w.cur.Log(context.Background(), w.level, string(piece), "continued", true)
		return
	}
	w.cur = w.log
	if w.softnet != nil && bytes.HasPrefix(piece, []byte(softnetPrefix)) {
		w.cur = w.softnet
		piece = piece[len(softnetPrefix):]
	}
	w.cur.Log(context.Background(), w.level, string(piece))
}

// projectHandler adds the context's project to a record, unless the
// logger already bound one: that one wins, so project is never
// written twice. Only a top-level project is bound: an attr added once
// a group is open lands in the group.
type projectHandler struct {
	slog.Handler
	bound bool
	// top is the handler from before the first group was opened, and
	// nest builds Handler from it; nil while no group is open. A record
	// attr lands in the open groups, so a project from the context is
	// bound on top instead, and nest is built on that again.
	top  slog.Handler
	nest []func(slog.Handler) slog.Handler
}

func (h projectHandler) Handle(ctx context.Context, r slog.Record) error {
	p := ProjectFrom(ctx)
	if p == "" || h.bound {
		return h.Handler.Handle(ctx, r)
	}
	if h.top == nil {
		r = r.Clone()
		r.AddAttrs(slog.String("project", p))
		return h.Handler.Handle(ctx, r)
	}
	nested := h.top.WithAttrs([]slog.Attr{slog.String("project", p)})
	for _, f := range h.nest {
		nested = f(nested)
	}
	return nested.Handle(ctx, r)
}

func (h projectHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if h.top != nil {
		return h.nested(func(n slog.Handler) slog.Handler { return n.WithAttrs(attrs) })
	}
	bound := h.bound
	for _, a := range attrs {
		bound = bound || a.Key == "project"
	}
	return projectHandler{Handler: h.Handler.WithAttrs(attrs), bound: bound}
}

func (h projectHandler) WithGroup(name string) slog.Handler {
	if h.top == nil {
		h.top = h.Handler
	}
	return h.nested(func(n slog.Handler) slog.Handler { return n.WithGroup(name) })
}

// nested is h with f applied inside its open groups.
func (h projectHandler) nested(f func(slog.Handler) slog.Handler) projectHandler {
	return projectHandler{
		Handler: f(h.Handler),
		bound:   h.bound,
		top:     h.top,
		nest:    append(slices.Clip(h.nest), f),
	}
}

// stderrFallback reports w's write errors on os.Stderr, which launchd
// captures in the daemon's err file. A line w did not take goes with
// the error; a line it took whole (the store's follow-up sweep failed)
// is already stored and is left out. os.Stderr is read per write so a
// test can swap it.
type stderrFallback struct{ w io.Writer }

func (f stderrFallback) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	switch {
	case err == nil:
	case n == len(p):
		fmt.Fprintf(os.Stderr, "daemonlog: log store sweep failed: %v\n", err)
	default:
		fmt.Fprintf(os.Stderr, "daemonlog: log store write failed: %v\n%s", err, p)
	}
	return n, err
}

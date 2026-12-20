// Package daemonlog is how the devm daemon logs.
//
// # Where records go
//
// The serve command opens the host log store (internal/logstore, at
// identity.Config.LogStoreDir) and calls [Install], which makes a
// [NewHandler] handler the process's slog default. Every record is one
// JSON line in the store carrying time, level, msg and source; project
// when the context carries one; and stack on records from [Errorf].
// `devm logs` reads the store, filtered by `--project` and `--source`.
//
// Records from anything other than the daemon itself (a child's
// output, a sync session) carry their own source: [Source] gives a
// logger for one, and [LineWriter] makes each line written to it a
// record.
//
// Daemon code (anything reachable from daemon.RunService) logs with
// [Infof], [Warnf] and [Errorf], each taking the context first, never
// with the standard log package (a test in this package enforces it,
// and lists every call whose context argument is a literal
// context.Background() or context.TODO()). That list is not every
// record without a project: the scan does not see a context derived
// from one, a lifetime context held past its request, or a helper that
// binds a project in place. [Infof] writes INFO, [Warnf] WARN and
// [Errorf] ERROR with the current goroutine's stack.
//
// # The project
//
// The project a record is about rides on the context. It is bound once
// with [WithProject] where a request or per-project job enters the
// daemon (a gRPC interceptor, an operator relay, a start or stop run,
// a per-project server's base context, a per-project loop head), and
// every call below logs with the context it was handed; the project is
// never passed to [Infof], [Warnf] or [Errorf] per call. A record about
// no project carries no project key.
//
// A record the store cannot take goes to stderr with the write error,
// which launchd captures in the daemon's err file, as is anything
// written before the store opens or after the serve command closes it
// (it points the default at stderr first).
//
// # Which call to use
//
// Reach for [Errorf] when:
//
//   - A goroutine exited unexpectedly (Serve returned, a watchdog
//     died) — the daemon is now in a degraded state.
//   - An operation you can't retry or recover from failed
//     ("supervisor stop for %s: %v" while cleaning up).
//   - An invariant was broken (missing snapshot, unexpected nil,
//     state a code path expected to find).
//
// Reach for [Warnf] for an expected-but-noteworthy event: a drift the
// watchdog observed, an out-of-band mutation the daemon noticed.
//
// Reach for [Infof] when:
//
//   - Reporting normal lifecycle progress ("listening on", "cold-
//     start done", "iron-proxy watchdog: respawned").
//   - A best-effort side operation succeeded ("iron-proxy adopt: N
//     recovered").
//
// A "continuing" (fail-soft) code path is still an error worth a
// stack trace — you swallowed a failure to keep going, but the
// swallowed failure is exactly what a future incident forensics
// needs to explain. Use [Errorf] there too.
package daemonlog

import (
	"context"
	"fmt"
	"io"
	"log"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
)

// Infof logs normal lifecycle progress at INFO. ctx carries the
// project the record is about ([WithProject]), if any.
func Infof(ctx context.Context, format string, args ...any) {
	slog.Default().Log(ctx, slog.LevelInfo, fmt.Sprintf(format, args...))
}

// Errorf logs an error with the current goroutine's stack trace. Format
// string is the same shape as [fmt.Printf]. Callers should include
// enough context in the message that the operator doesn't need the
// stack to identify WHICH operation failed — the stack answers WHERE in
// the code path, not WHAT the operator was trying to do.
func Errorf(ctx context.Context, format string, args ...any) {
	slog.Default().Log(ctx, slog.LevelError, fmt.Sprintf(format, args...), "stack", string(debug.Stack()))
}

// SetOutput makes the slog default a plain-text handler writing to w:
// `msg\n` for INFO and WARN, `msg\ngoroutine stack:\n<stack>` for ERROR.
// Tests use it to read what the daemon logged; the daemon itself never
// calls it.
//
// The log package's output and flags are put back after slog.SetDefault
// replaces them, so code outside the daemon that logs through the log
// package keeps its own output in a test.
func SetOutput(w io.Writer) {
	SetSplitOutput(w, w)
}

// SetSplitOutput is [SetOutput] with INFO records written to info and
// WARN and ERROR records to problems, for a test that tells progress
// from failures.
func SetSplitOutput(info, problems io.Writer) {
	out, flags := log.Writer(), log.Flags()
	slog.SetDefault(slog.New(&textHandler{info: info, problems: problems}))
	log.SetOutput(out)
	log.SetFlags(flags)
}

type textHandler struct {
	mu             sync.Mutex
	info, problems io.Writer
}

func (h *textHandler) Enabled(_ context.Context, l slog.Level) bool {
	return l >= slog.LevelInfo
}

func (h *textHandler) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(r.Message)
	b.WriteByte('\n')
	if r.Level >= slog.LevelError {
		r.Attrs(func(a slog.Attr) bool {
			if a.Key != "stack" {
				return true
			}
			b.WriteString("goroutine stack:\n")
			b.WriteString(a.Value.String())
			return false
		})
	}
	w := h.info
	if r.Level >= slog.LevelWarn {
		w = h.problems
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(w, b.String())
	return err
}

// The test text is the message (and Errorf's stack) alone, so other
// attributes and groups have nowhere to appear.
func (h *textHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *textHandler) WithGroup(string) slog.Handler      { return h }

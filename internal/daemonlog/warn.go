package daemonlog

import (
	"context"
	"fmt"
	"log/slog"
)

// Warnf logs an expected-but-noteworthy event at WARN: a drift the
// watchdog observed, an out-of-band mutation the daemon noticed. No
// stack trace — warnings are not failures.
func Warnf(ctx context.Context, format string, args ...any) {
	slog.Default().Log(ctx, slog.LevelWarn, fmt.Sprintf(format, args...))
}

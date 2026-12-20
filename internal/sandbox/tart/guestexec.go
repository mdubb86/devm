package tart

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"strings"

	"github.com/mdubb86/devm/internal/guestexec"
)

// transportStderrKeep is how much of a command's stderr Run keeps to
// look for tart's transport markers. tart writes its own error last, so
// the tail is kept.
const transportStderrKeep = 64 << 10

type guestExec struct{ t *Tart }

// NewGuestExec runs guest commands through `tart exec` with t's binary.
func NewGuestExec(t *Tart) guestexec.GuestExec { return &guestExec{t: t} }

// Run runs c in project's VM. A tart exec whose stderr carries one of
// the transport-inactive markers returns *guestexec.TransportError.
func (g *guestExec) Run(ctx context.Context, project string, c guestexec.Command) (int, error) {
	args, err := guestExecArgs(project, c)
	if err != nil {
		return -1, err
	}
	cmd := exec.CommandContext(ctx, g.t.Path, args...)
	cmd.Stdin = c.Stdin
	cmd.Stdout = orDiscard(c.Stdout)
	tail := &tailBuffer{limit: transportStderrKeep}
	// Once a write to c.Stderr fails, os/exec stops reading stderr, so a
	// marker after that point is never seen. The callers whose Stderr can
	// fail (a LimitedBuffer) report that failure before the exit code.
	cmd.Stderr = io.MultiWriter(tail, orDiscard(c.Stderr))
	err = cmd.Run()
	code := 0
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee) && ee.ExitCode() >= 0:
		code = ee.ExitCode()
	case ctx.Err() != nil:
		return -1, fmt.Errorf("tart exec in %s: %w (%v)", project, ctx.Err(), err)
	default:
		return -1, fmt.Errorf("tart exec in %s: %w", project, err)
	}
	if IsTransportInactive(ExecResult{ExitCode: code, Stderr: tail.String()}) {
		return code, &guestexec.TransportError{Project: project, Stderr: tail.String()}
	}
	return code, nil
}

// guestExecArgs is the `tart exec` argv that runs c in vm: sudo first
// when c names a user, then env(1) for c's directory and environment.
func guestExecArgs(vm string, c guestexec.Command) ([]string, error) {
	if len(c.Argv) == 0 {
		return nil, errors.New("guest exec: empty argv")
	}
	args := []string{"exec"}
	if c.Stdin != nil {
		args = append(args, "-i")
	}
	args = append(args, vm)
	if c.User != nil {
		args = append(args, "sudo", "-n")
		if *c.User != "root" {
			args = append(args, "-u", *c.User)
		}
	}
	if c.Dir != nil || len(c.Env) > 0 {
		args = append(args, "env")
		if c.Dir != nil {
			args = append(args, "-C", *c.Dir)
		}
		keys := make([]string, 0, len(c.Env))
		for k := range c.Env {
			if k == "" || strings.Contains(k, "=") {
				return nil, fmt.Errorf("guest exec: invalid environment variable name %q", k)
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			args = append(args, k+"="+c.Env[k])
		}
	}
	return append(args, c.Argv...), nil
}

func orDiscard(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}

// tailBuffer keeps the last limit bytes written to it. It trims only
// once it holds twice that, so a write rarely moves the kept bytes.
type tailBuffer struct {
	limit int
	buf   []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.buf = append(b.buf, p...)
	if len(b.buf) >= 2*b.limit {
		b.buf = append(b.buf[:0], b.buf[len(b.buf)-b.limit:]...)
	}
	return len(p), nil
}

// String returns the last limit bytes written.
func (b *tailBuffer) String() string {
	if over := len(b.buf) - b.limit; over > 0 {
		return string(b.buf[over:])
	}
	return string(b.buf)
}

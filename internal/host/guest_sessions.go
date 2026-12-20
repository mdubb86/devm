package host

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/sandbox/tart"
)

// guestSessionsScript walks /proc in the guest and prints one line per
// process whose fd 0 (stdin) is a /dev/pts/N device:
// "<pid> <comm> <pts/N> <user>". System processes (PID 1, daemons
// started without a terminal) have no pts and are left out. Runs under
// bash, which the base image has.
const guestSessionsScript = `for d in /proc/[0-9]*; do
  pid="${d#/proc/}"
  [ -r "$d/comm" ] || continue
  comm=$(cat "$d/comm" 2>/dev/null) || continue
  # fd 0 is a symlink to the controlling device. Pty sessions point at /dev/pts/N.
  tty=$(readlink "$d/fd/0" 2>/dev/null) || continue
  case "$tty" in
    /dev/pts/*) ;;
    *) continue ;;
  esac
  ttyshort="${tty#/dev/}"
  uid=$(awk '/^Uid:/ {print $2}' "$d/status" 2>/dev/null)
  user=$(awk -F: -v u="$uid" '$3==u {print $1; exit}' /etc/passwd 2>/dev/null)
  [ -z "$user" ] && user="uid=$uid"
  printf "%s %s %s %s\n" "$pid" "$comm" "$ttyshort" "$user"
done
`

// parseGuestSessions reads guestSessionsScript's output. A malformed
// line is skipped: the script races processes that exit mid-walk,
// which leave partial lines.
func parseGuestSessions(out string) []*hostv1.GuestSession {
	var sessions []*hostv1.GuestSession
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 4 {
			continue
		}
		pid, err := strconv.ParseInt(fields[0], 10, 32)
		if err != nil {
			continue
		}
		sessions = append(sessions, &hostv1.GuestSession{
			Pid:  int32(pid),
			Comm: fields[1],
			Tty:  fields[2],
			User: fields[3],
		})
	}
	return sessions
}

// probeGuestSessions lists the interactive terminal sessions in
// project's guest.
func probeGuestSessions(ctx context.Context, guest guestexec.GuestExec, project string) ([]*hostv1.GuestSession, error) {
	stdout := tart.NewLimitedBuffer("stdout", tart.ExecOutputLimit)
	stderr := tart.NewLimitedBuffer("stderr", tart.ExecOutputLimit)
	code, err := guest.Run(ctx, project, guestexec.Command{
		Argv:   []string{"bash", "-c", guestSessionsScript},
		Stdout: stdout,
		Stderr: stderr,
	})
	for _, b := range []*tart.LimitedBuffer{stdout, stderr} {
		if over := b.Err(); over != nil {
			return nil, over
		}
	}
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("the session listing exited %d: %s", code, strings.TrimSpace(stderr.String()))
	}
	return parseGuestSessions(stdout.String()), nil
}

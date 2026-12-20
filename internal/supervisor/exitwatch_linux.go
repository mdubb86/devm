package supervisor

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"

	"github.com/mdubb86/devm/internal/procid"
)

// waitExit blocks until p exits. It opens a pidfd on p's PID, then
// checks that p still holds the PID: a pidfd opened while p held it
// refers to p, and a p already gone returns at once, so the exit of a
// later holder of the PID is never taken for p's.
func waitExit(p procid.Process) error {
	fd, err := unix.PidfdOpen(p.PID(), 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("pidfd_open %d: %w", p.PID(), err)
	}
	defer unix.Close(fd)
	running, err := p.Running()
	if err != nil {
		return fmt.Errorf("look up pid %d: %w", p.PID(), err)
	}
	if !running {
		return nil
	}
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for {
		_, err := unix.Poll(fds, -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("wait for pid %d: %w", p.PID(), err)
		}
		if fds[0].Revents != 0 {
			return nil
		}
	}
}

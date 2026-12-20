package supervisor

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"

	"github.com/mdubb86/devm/internal/procid"
)

// waitExit blocks until p exits. It registers a kqueue NOTE_EXIT filter
// on p's PID, then checks that p still holds the PID: a filter
// registered while p held it watches p, and a p already gone returns at
// once, so the exit of a later holder of the PID is never taken for p's.
func waitExit(p procid.Process) error {
	kq, err := unix.Kqueue()
	if err != nil {
		return fmt.Errorf("kqueue: %w", err)
	}
	defer unix.Close(kq)
	ev := unix.Kevent_t{
		Ident:  uint64(p.PID()),
		Filter: unix.EVFILT_PROC,
		Flags:  unix.EV_ADD | unix.EV_ONESHOT,
		Fflags: unix.NOTE_EXIT,
	}
	if _, err := unix.Kevent(kq, []unix.Kevent_t{ev}, nil, nil); err != nil {
		if errors.Is(err, unix.ESRCH) {
			return nil // no process holds the PID any more
		}
		return fmt.Errorf("watch pid %d: %w", p.PID(), err)
	}
	running, err := p.Running()
	if err != nil {
		return fmt.Errorf("look up pid %d: %w", p.PID(), err)
	}
	if !running {
		return nil
	}
	out := make([]unix.Kevent_t, 1)
	for {
		n, err := unix.Kevent(kq, nil, out, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("wait for pid %d: %w", p.PID(), err)
		}
		if n == 1 {
			return nil
		}
	}
}

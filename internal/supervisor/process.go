package supervisor

import (
	"fmt"
	"syscall"
	"time"

	"github.com/mdubb86/devm/internal/procid"
)

// stopProcess sends p SIGTERM and waits for it to exit, escalating to
// SIGKILL once adoptedStopGrace runs out. A p already gone counts as
// stopped; one still there sigkillGrace after the SIGKILL is an error.
func stopProcess(p procid.Process) error {
	sent, err := p.Signal(syscall.SIGTERM)
	if err != nil || !sent {
		return err
	}
	gone, err := waitProcessGone(p, adoptedStopGrace)
	if err != nil || gone {
		return err
	}
	if _, err := p.Signal(syscall.SIGKILL); err != nil {
		return err
	}
	gone, err = waitProcessGone(p, sigkillGrace)
	if err != nil {
		return err
	}
	if !gone {
		return fmt.Errorf("pid %d still running %s after SIGKILL", p.PID(), sigkillGrace)
	}
	return nil
}

// waitProcessGone polls p until it no longer holds its PID or the
// timeout expires, and reports whether it was observed gone. A zombie
// still holds its PID. 50ms poll interval — small enough that a
// fast-exiting process doesn't idle the caller, coarse enough not to
// burn CPU.
func waitProcessGone(p procid.Process, timeout time.Duration) (bool, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ok, err := p.Running()
		if err != nil || !ok {
			return !ok && err == nil, err
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false, nil
}

// waitExitFn is the exit watcher's waitExit; a test replaces it.
var waitExitFn = waitExit

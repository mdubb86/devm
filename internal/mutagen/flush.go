package mutagen

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const (
	// FlushStallTimeout is how long a flush may go without the session
	// reporting anything new (its status, its count of finished cycles,
	// or the bytes and files either side has staged). A working sync
	// reports something new every few seconds; the longest quiet stretch
	// is a scan of a very large tree, which ten minutes is well past.
	FlushStallTimeout = 10 * time.Minute
	// FlushTotalTimeout caps a flush however much progress it reports.
	// On the Mac-to-guest direction the guest's agent reports the
	// staging progress, so a hostile guest can fake progress forever.
	// Two hours is many times the first sync of a multi-gigabyte mirror
	// over the VM's virtual network, and still ends a faked one.
	FlushTotalTimeout = 2 * time.Hour
	// flushPollInterval is how often a flush reads the session's
	// progress: often enough to see a stall soon after the stall
	// timeout, rarely enough that the polls cost nothing.
	flushPollInterval = 10 * time.Second
)

// FlushLimits bound syncFlush: Stall is the longest it waits without
// progress, Total the longest it waits at all, and Poll how often it
// reads the session's progress.
type FlushLimits struct {
	Stall, Total, Poll time.Duration
}

func (c *CLI) flushLimits() FlushLimits {
	if c.FlushLimits == (FlushLimits{}) {
		return FlushLimits{Stall: FlushStallTimeout, Total: FlushTotalTimeout, Poll: flushPollInterval}
	}
	return c.FlushLimits
}

// FlushStalledError is a flush of session ID that saw no progress for
// Stall.
type FlushStalledError struct {
	ID    string
	Stall time.Duration
}

func (e *FlushStalledError) Error() string {
	return fmt.Sprintf("mutagen sync flush %s: the session made no progress for %s", e.ID, e.Stall)
}

// FlushTimeoutError is a flush of session ID that did not finish within
// Total.
type FlushTimeoutError struct {
	ID    string
	Total time.Duration
}

func (e *FlushTimeoutError) Error() string {
	return fmt.Sprintf("mutagen sync flush %s: did not finish within %s", e.ID, e.Total)
}

// SessionPausedError is a flush asked of session Name, which is paused:
// a paused session has no sync loop to flush.
type SessionPausedError struct {
	Name string
}

func (e *SessionPausedError) Error() string {
	return fmt.Sprintf("mutagen session %s is paused, so it cannot be flushed", e.Name)
}

// Flush makes session s complete a sync cycle in both directions: the
// one way devm flushes a session. mutagen refuses a flush until the
// session's sync loop is running, so Flush first resumes the session,
// which does nothing to a connected one, reconnects at once one waiting
// out mutagen's reconnect interval, and fails at once when the guest
// cannot be reached (a VM that is stopped or going away); then it waits
// until mutagen reports the session synchronizing (awaitSynchronizing);
// then it flushes (syncFlush). A paused session is a
// *SessionPausedError: resuming it is the caller's decision.
func (c *CLI) Flush(ctx context.Context, s SyncSession) error {
	if s.Paused {
		return &SessionPausedError{Name: s.Name}
	}
	if err := c.SyncResume(ctx, s.ID); err != nil {
		return fmt.Errorf("reconnect before the flush: %w", err)
	}
	if err := c.awaitSynchronizing(ctx, s.ID); err != nil {
		return err
	}
	return c.syncFlush(ctx, s.ID)
}

// syncFlush forces a synchronization cycle for id and waits for it to
// finish. The guest's mutagen agent is one end of every session, so the
// flush is not trusted to return: while it runs, syncFlush reads the
// session's progress, and ends the mutagen process with a
// *FlushStalledError when nothing changes for the stall timeout, or a
// *FlushTimeoutError at the total cap. It also ends when ctx does.
func (c *CLI) syncFlush(ctx context.Context, id string) error {
	limits := c.flushLimits()
	capped, cancelCap := context.WithTimeout(ctx, limits.Total)
	defer cancelCap()
	flushCtx, stop := context.WithCancelCause(capped)
	defer stop(nil)

	done := make(chan error, 1)
	go func() {
		_, err := c.runContext(flushCtx, "sync", "flush", id)
		done <- err
	}()

	ticker := time.NewTicker(limits.Poll)
	defer ticker.Stop()
	var last SyncProgress
	seen := false
	lastChange := time.Now()
	for {
		select {
		case err := <-done:
			switch cause := context.Cause(flushCtx); {
			case err == nil:
				return nil
			case ctx.Err() == nil && errors.Is(cause, context.DeadlineExceeded):
				return &FlushTimeoutError{ID: id, Total: limits.Total}
			case ctx.Err() == nil && cause != nil && !errors.Is(cause, context.Canceled):
				return cause
			}
			return err
		case <-ticker.C:
			p, err := c.SyncProgress(flushCtx, id)
			if err != nil {
				if flushCtx.Err() == nil {
					stop(fmt.Errorf("mutagen sync flush %s: read its progress: %w", id, err))
				}
				continue
			}
			if !seen || p != last {
				last, seen, lastChange = p, true, time.Now()
				continue
			}
			if time.Since(lastChange) >= limits.Stall {
				stop(&FlushStalledError{ID: id, Stall: limits.Stall})
			}
		}
	}
}

// SyncProgress is what mutagen reports of a session's progress: its
// status, its count of finished sync cycles, and what each side has
// staged in the current cycle.
type SyncProgress struct {
	Status           string
	SuccessfulCycles uint64
	Alpha, Beta      StagingProgress
}

// StagingProgress is one side's staging progress in the current cycle.
type StagingProgress struct {
	ReceivedFiles, ReceivedSize, TotalReceivedSize uint64
}

type progressJSON struct {
	Identifier       string           `json:"identifier"`
	Status           string           `json:"status"`
	SuccessfulCycles uint64           `json:"successfulCycles"`
	Alpha            endpointProgress `json:"alpha"`
	Beta             endpointProgress `json:"beta"`
}

type endpointProgress struct {
	StagingProgress *struct {
		ReceivedFiles     uint64 `json:"receivedFiles"`
		ReceivedSize      uint64 `json:"receivedSize"`
		TotalReceivedSize uint64 `json:"totalReceivedSize"`
	} `json:"stagingProgress"`
}

func (e endpointProgress) progress() StagingProgress {
	if e.StagingProgress == nil {
		return StagingProgress{}
	}
	return StagingProgress{
		ReceivedFiles:     e.StagingProgress.ReceivedFiles,
		ReceivedSize:      e.StagingProgress.ReceivedSize,
		TotalReceivedSize: e.StagingProgress.TotalReceivedSize,
	}
}

// SyncProgress reads session id's progress from `mutagen sync list`,
// ending at the list deadline or with ctx.
func (c *CLI) SyncProgress(ctx context.Context, id string) (SyncProgress, error) {
	ctx, cancel := context.WithTimeout(ctx, c.listTimeout())
	defer cancel()
	stdout, err := c.runContext(ctx, "sync", "list", "--template", "{{json .}}", id)
	if err != nil {
		return SyncProgress{}, err
	}
	var rows []progressJSON
	if err := json.Unmarshal([]byte(stdout), &rows); err != nil {
		return SyncProgress{}, fmt.Errorf("mutagen sync list %s: parse json: %w", id, err)
	}
	for _, r := range rows {
		if r.Identifier == id {
			return SyncProgress{
				Status:           r.Status,
				SuccessfulCycles: r.SuccessfulCycles,
				Alpha:            r.Alpha.progress(),
				Beta:             r.Beta.progress(),
			}, nil
		}
	}
	return SyncProgress{}, fmt.Errorf("mutagen sync list %s: no such session", id)
}

// SessionSynchronizingTimeout bounds awaitSynchronizing. Once a resume
// has connected both ends, mutagen's sync loop starts at once; a session
// whose first cycle fails waits out mutagen's 15 s reconnect interval
// and tries again. A minute covers a few of those tries.
const SessionSynchronizingTimeout = time.Minute

// synchronizingPollInterval is how often awaitSynchronizing reads the
// session's status: a session usually gets there within one or two.
const synchronizingPollInterval = 250 * time.Millisecond

// NotSynchronizingError is session ID, not synchronizing after Timeout;
// Status is the status it last reported.
type NotSynchronizingError struct {
	ID      string
	Status  string
	Timeout time.Duration
}

func (e *NotSynchronizingError) Error() string {
	return fmt.Sprintf("mutagen session %s is not synchronizing after %s: its status is %q", e.ID, e.Timeout, e.Status)
}

// SessionHaltedError is session ID, which mutagen halted for safety
// (its root was emptied, deleted or changed type); Status is the halt.
type SessionHaltedError struct {
	ID     string
	Status string
}

func (e *SessionHaltedError) Error() string {
	return fmt.Sprintf("mutagen session %s is halted (%s): mutagen halts it again on every resume until its root is fixed or the session is reset", e.ID, e.Status)
}

// awaitSynchronizing waits until session id's sync loop is
// synchronizing, the state a flush needs, reading its status from
// `sync list`. It returns a *NotSynchronizingError when the session is
// not there by the timeout (SessionSynchronizingTimeout), a
// *SessionHaltedError at once for a session mutagen halted, and an error
// at once for a status mutagen does not define.
func (c *CLI) awaitSynchronizing(ctx context.Context, id string) error {
	timeout := c.SynchronizingTimeout
	if timeout == 0 {
		timeout = SessionSynchronizingTimeout
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(synchronizingPollInterval)
	defer ticker.Stop()
	for {
		p, err := c.SyncProgress(ctx, id)
		if err != nil {
			return err
		}
		status, err := ParseStatusText(p.Status)
		if err != nil {
			return fmt.Errorf("mutagen session %s: %w", id, err)
		}
		// mutagen refuses a flush (`session is not currently able to
		// synchronize`) until its sync loop is running.
		if status.Synchronizing() {
			return nil
		}
		// A halted sync loop waits for a manual resume
		// (controller.run, errHaltedForSafety); it never synchronizes
		// on its own.
		if status.Halted() {
			return &SessionHaltedError{ID: id, Status: p.Status}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return &NotSynchronizingError{ID: id, Status: p.Status, Timeout: timeout}
		case <-ticker.C:
		}
	}
}

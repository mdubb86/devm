// Package procid identifies a process by its PID and the moment it
// started, so nothing devm does to a process it found earlier lands on
// another process that has since taken its PID. It is the one rule for
// that across the Mac daemon, the CLI and the guest.
package procid

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ErrGone means a process has exited: no process holds its PID, or
// another process, which started at another moment, now does.
var ErrGone = errors.New("process has exited")

// Process is one process: its PID and when it started. Once it has
// exited, the system may give its PID to another process, which started
// later; that process is not this one, and nothing here signals it or
// takes it for this one.
type Process struct {
	pid   int
	start mark
}

// mark is when a process started, in the kernel's own fixed terms, so a
// clock step never changes it: on darwin, p_starttime in microseconds
// (set once, at fork); on Linux, starttime in clock ticks since boot
// together with the boot's id, since ticks restart at every boot.
type mark struct {
	ticks uint64
	boot  string
}

// Lookup returns the process holding pid now, a zombie included, or
// ErrGone when no process does.
func Lookup(pid int) (Process, error) {
	// kill(2) treats 0 and negative PIDs as process groups, so no
	// Process may ever carry one.
	if pid <= 0 {
		return Process{}, fmt.Errorf("pid %d is not a process ID", pid)
	}
	m, err := startMark(pid)
	if err != nil {
		return Process{}, err
	}
	return Process{pid: pid, start: m}, nil
}

// LookupListed returns the process a `ps` line listed as pid with
// elapsed run time, where ps ran between before and after: the one
// holding pid now, when its start time agrees with the line. ps's etime
// is whole seconds, so the start may sit up to a second either side of
// the window. ErrGone when pid is free or held by a process that started
// at another time.
func LookupListed(pid int, elapsed time.Duration, before, after time.Time) (Process, error) {
	p, err := Lookup(pid)
	if err != nil {
		return Process{}, err
	}
	started, err := p.StartedAt()
	if err != nil {
		return Process{}, err
	}
	earliest := before.Add(-elapsed - time.Second)
	latest := after.Add(-elapsed + time.Second)
	if started.Before(earliest) || started.After(latest) {
		return Process{}, fmt.Errorf("pid %d is held by a process that started at %s, not the one listed: %w", pid, started, ErrGone)
	}
	return p, nil
}

// PID is p's process ID.
func (p Process) PID() int { return p.pid }

// StartedAt is when p started, on the wall clock, as ps reports it. It
// is for matching a ps line; identity never uses it, since a clock step
// moves it.
func (p Process) StartedAt() (time.Time, error) { return wallStart(p.start) }

// Predecessor is the identity of a process that held p's PID before p
// and has exited: what a caller still holds when p has taken the PID
// since. Tests stand p in for a reused PID with it.
func (p Process) Predecessor() Process {
	return Process{pid: p.pid, start: mark{ticks: p.start.ticks - 1, boot: p.start.boot}}
}

// MarshalText is p's persisted form, which UnmarshalText reads back:
// <pid>:<ticks>:<boot id>.
func (p Process) MarshalText() ([]byte, error) {
	if p.pid <= 0 {
		return nil, fmt.Errorf("procid: marshal: pid %d is not a process ID", p.pid)
	}
	return []byte(fmt.Sprintf("%d:%d:%s", p.pid, p.start.ticks, p.start.boot)), nil
}

// UnmarshalText reads a Process MarshalText wrote.
func (p *Process) UnmarshalText(text []byte) error {
	parts := strings.SplitN(string(text), ":", 3)
	if len(parts) != 3 {
		return fmt.Errorf("procid: %q: want <pid>:<ticks>:<boot id>", text)
	}
	pid, err := strconv.Atoi(parts[0])
	if err != nil || pid <= 0 {
		return fmt.Errorf("procid: %q: pid %q is not a process ID", text, parts[0])
	}
	ticks, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil {
		return fmt.Errorf("procid: %q: ticks: %w", text, err)
	}
	*p = Process{pid: pid, start: mark{ticks: ticks, boot: parts[2]}}
	return nil
}

// Running reports whether p still holds its PID, as a running process
// or as a zombie not yet reaped.
func (p Process) Running() (bool, error) {
	now, err := Lookup(p.pid)
	if errors.Is(err, ErrGone) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return now.start == p.start, nil
}

// Signal sends sig to p, and reports whether it did: not when p is gone
// and its PID is free or held by another process. The check and the
// signal are two calls, so a PID freed and taken again between them,
// within microseconds, is the one case it cannot rule out.
func (p Process) Signal(sig syscall.Signal) (bool, error) {
	ok, err := p.Running()
	if err != nil || !ok {
		return false, err
	}
	if err := syscall.Kill(p.pid, sig); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return false, nil
		}
		return false, fmt.Errorf("kill pid %d: %w", p.pid, err)
	}
	return true, nil
}

// SignalGroup sends sig to the process group leader leads (its ID is
// the leader's PID), and reports whether it did. The group outlives its
// leader while members remain, so it is signalled when its ID is free as
// a PID, or still held by the leader. While another process holds that
// PID, the system cannot have kept the group (a PID is never handed out
// while a group with that ID exists), so the group is gone and nothing
// is signalled. A leader recorded in an earlier boot is gone, with its
// group. sig 0 asks only whether the group still exists.
//
// Residual: if the group empties, another process takes the PID, starts
// a group of its own, and exits while that group lives on, its group is
// signalled. The check and the signal are also two calls, as in Signal.
func SignalGroup(leader Process, sig syscall.Signal) (bool, error) {
	now, err := Lookup(leader.pid)
	switch {
	case errors.Is(err, ErrGone):
		if boot, err := currentBoot(); err != nil {
			return false, err
		} else if boot != leader.start.boot {
			return false, nil
		}
	case err != nil:
		return false, err
	case now.start != leader.start:
		return false, nil
	}
	if err := syscall.Kill(-leader.pid, sig); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return false, nil
		}
		return false, fmt.Errorf("kill process group %d: %w", leader.pid, err)
	}
	return true, nil
}

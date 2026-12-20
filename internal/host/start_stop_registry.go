package host

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/wire"
)

// StartStopRegistry tracks the starts and stops the daemon is running right
// now, at most one of each per project, by the cancel func of each. A
// start and a stop of the same project never run together: beginStart
// refuses a start while a stop runs, and beginStop cancels the running
// start and hands back its end for the stop to wait on. beginStart and
// beginStop are the only ways in, so two callers racing cannot both get
// through. It also holds the projects whose directory a purge is
// deleting, so no start begins in one. The zero value is ready to use.
type StartStopRegistry struct {
	mu       sync.Mutex
	running  map[string]*runningStart
	stopping map[string]context.CancelFunc
	purging  map[string]bool
}

// runningStart is one registered start: its cancel func, and ended,
// closed when it ends.
type runningStart struct {
	cancel context.CancelFunc
	ended  chan struct{}
}

// StopRunningError refuses a start or a stop because a stop is running
// for Project.
type StopRunningError struct{ Project string }

func (e *StopRunningError) Error() string {
	return fmt.Sprintf("a stop is running for %s; wait for it to finish, then retry", e.Project)
}

// StartRunningError refuses a start because one is already running
// for Project.
type StartRunningError struct{ Project string }

func (e *StartRunningError) Error() string {
	return fmt.Sprintf("a start is already running for %s; `devm status` shows its progress, `devm stop` cancels it", e.Project)
}

// PurgeRunningError refuses a start because devm purge is deleting
// Project's directory.
type PurgeRunningError struct{ Project string }

func (e *PurgeRunningError) Error() string {
	return fmt.Sprintf("devm purge is deleting the directory of %s; retry once it is done", e.Project)
}

// StartRunningRefusal is how devm refuses a command that cannot
// run while project's start does.
func StartRunningRefusal(project string) string {
	return fmt.Sprintf("a start is running for %s", project)
}

// beginStart registers a start for project, or returns *StartRunningError
// when one is already registered and *StopRunningError while a stop
// runs. record runs first, under the registry's lock: it writes the
// start's record, so anything that sees the start registered also sees
// the record, and a refused start never overwrites the running one's.
// When record fails nothing is registered. cancel must not be nil:
// cancelStart calls it.
func (r *StartStopRegistry) beginStart(project string, cancel context.CancelFunc, record func() error) error {
	if cancel == nil {
		return fmt.Errorf("start: begin for %s without a cancel func", project)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.running[project]; ok {
		return &StartRunningError{Project: project}
	}
	if _, ok := r.stopping[project]; ok {
		return &StopRunningError{Project: project}
	}
	if r.purging[project] {
		return &PurgeRunningError{Project: project}
	}
	if err := record(); err != nil {
		return err
	}
	if r.running == nil {
		r.running = map[string]*runningStart{}
	}
	r.running[project] = &runningStart{cancel: cancel, ended: make(chan struct{})}
	return nil
}

// endStart unregisters project's start. Ending a project with no registered
// start is a caller bug; it is logged and otherwise ignored so the
// daemon keeps running.
func (r *StartStopRegistry) endStart(project string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	start, ok := r.running[project]
	if !ok {
		daemonlog.Errorf(daemonlog.WithProject(context.Background(), project), "start: end called for %s with no running start", project)
		return
	}
	delete(r.running, project)
	close(start.ended)
}

// cancelStart cancels project's running start, which stays registered until
// it ends. It reports false when no start is running.
func (r *StartStopRegistry) cancelStart(project string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	start, ok := r.running[project]
	if ok {
		start.cancel()
	}
	return ok
}

// beginStop registers a stop for project, or returns *StopRunningError
// when one is already registered. cancel must not be nil: cancelStop
// calls it. A running start is cancelled, and startEnded is closed once
// it has ended, its cleanup done; it is nil when no start was running.
// From here until endStop, no start of project can begin.
func (r *StartStopRegistry) beginStop(project string, cancel context.CancelFunc) (startEnded <-chan struct{}, err error) {
	if cancel == nil {
		return nil, fmt.Errorf("stop: begin for %s without a cancel func", project)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.stopping[project]; ok {
		return nil, &StopRunningError{Project: project}
	}
	if r.stopping == nil {
		r.stopping = map[string]context.CancelFunc{}
	}
	r.stopping[project] = cancel
	if start, ok := r.running[project]; ok {
		start.cancel()
		return start.ended, nil
	}
	return nil, nil
}

// endStop unregisters project's stop. Ending a project with no
// registered stop is a caller bug; it is logged and otherwise ignored.
func (r *StartStopRegistry) endStop(project string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.stopping[project]; !ok {
		daemonlog.Errorf(daemonlog.WithProject(context.Background(), project), "stop: end called for %s with no running stop", project)
		return
	}
	delete(r.stopping, project)
}

// cancelStop cancels project's running stop, which stays registered
// until it ends. It reports false when no stop is running.
func (r *StartStopRegistry) cancelStop(project string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	cancel, ok := r.stopping[project]
	if ok {
		cancel()
	}
	return ok
}

// startActive reports whether a start is running for project.
func (r *StartStopRegistry) startActive(project string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.running[project]
	return ok
}

// busyReason says what of project runs, a start or a stop, or "" when
// neither does.
func (r *StartStopRegistry) busyReason(project string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.busyReasonLocked(project)
}

func (r *StartStopRegistry) busyReasonLocked(project string) string {
	if _, ok := r.running[project]; ok {
		return "a start is running"
	}
	if _, ok := r.stopping[project]; ok {
		return "a stop is running"
	}
	return ""
}

// beginPurge registers a purge of projects, all or none. When a start
// or a stop of any of them runs, nothing is registered and busy says,
// for each such project, which (busyReason). From here until endPurge,
// no start of them can begin.
func (r *StartStopRegistry) beginPurge(projects []string) (busy map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, project := range projects {
		if reason := r.busyReasonLocked(project); reason != "" {
			if busy == nil {
				busy = map[string]string{}
			}
			busy[project] = reason
		}
	}
	if busy != nil {
		return busy
	}
	if r.purging == nil {
		r.purging = map[string]bool{}
	}
	for _, project := range projects {
		r.purging[project] = true
	}
	return nil
}

// endPurge unregisters the purge of projects.
func (r *StartStopRegistry) endPurge(projects []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, project := range projects {
		delete(r.purging, project)
	}
}

// busy lists, sorted, the projects whose start is running and those
// whose stop is.
func (r *StartStopRegistry) busy() (starting, stopping []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(maps.Keys(r.running)), slices.Sorted(maps.Keys(r.stopping))
}

// startResultNotRecorded is the error a start is shown with when it
// ended without its result reaching its record.
const startResultNotRecorded = "the start's result was not recorded"

// lastStart reads project's last-start record with no start beginning
// or ending meanwhile. A start writes its result before it ends, so a
// "running" record with no start registered is one whose result could
// not be written: it is returned as the failed start it is, keeping the
// step it reached.
func (r *StartStopRegistry) lastStart(ident identity.Config, project string) (*wire.LastStart, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ls, err := ReadLastStart(ident, project)
	if err != nil || ls == nil {
		return ls, err
	}
	if _, ok := r.running[project]; ls.State == "running" && !ok {
		msg := startResultNotRecorded
		ls.State = "failed"
		ls.Error = &msg
	}
	return ls, nil
}

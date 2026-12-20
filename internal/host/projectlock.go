package host

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
)

// ProjectLocks provides per-project mutual exclusion for the daemon's
// state-mutating endpoints: every state mutation (start, stop,
// teardown, reconcile, apply-egress) queues against concurrent
// invocations for the same project.
//
// Daemon restart drops the map — same semantics as flock dying with
// its CLI process today.
type ProjectLocks struct {
	mu    sync.Mutex
	locks map[string]*projectLock
}

// projectLock is one project's mutex, how many Lock callers are
// waiting for it, and what holds it when no user's command does.
type projectLock struct {
	sync.Mutex
	waiting atomic.Int32
	holder  atomic.Pointer[string]
}

// guestRefreshHolder is what holds a project's lock while a bundle
// refresh the guest asked for runs.
const guestRefreshHolder = "a bundle refresh the guest asked for (devm upgrade) is running"

// hold records what holds m until the returned unlock releases it.
func (m *projectLock) hold(what string) func() {
	m.holder.Store(&what)
	return func() {
		m.holder.Store(nil)
		m.Unlock()
	}
}

// NewProjectLocks returns an empty ProjectLocks.
func NewProjectLocks() *ProjectLocks {
	return &ProjectLocks{locks: make(map[string]*projectLock)}
}

// entry returns projectID's lock, creating it on first use.
func (p *ProjectLocks) entry(projectID string) *projectLock {
	p.mu.Lock()
	defer p.mu.Unlock()
	m, ok := p.locks[projectID]
	if !ok {
		m = &projectLock{}
		p.locks[projectID] = m
	}
	return m
}

// Lock blocks until the calling goroutine owns the mutex for
// projectID. Returns an unlock closure — use with defer:
//
//	unlock := p.Lock(id)
//	defer unlock()
func (p *ProjectLocks) Lock(projectID string) func() {
	m := p.entry(projectID)
	m.waiting.Add(1)
	m.Lock()
	m.waiting.Add(-1)
	return m.Unlock
}

// TryLock takes the mutex for projectID if it is free, returning its
// unlock closure, or reports false without waiting.
func (p *ProjectLocks) TryLock(projectID string) (func(), bool) {
	m := p.entry(projectID)
	if !m.TryLock() {
		return nil, false
	}
	return m.Unlock, true
}

// TryLockForGuest is TryLock for a request the guest sends: it also
// reports false while a Lock caller waits for the mutex, so a free mutex
// goes to the waiting user, not to a guest that asks in the moment
// before the waiter wakes. While it holds the mutex, BusyText says so.
func (p *ProjectLocks) TryLockForGuest(projectID string) (func(), bool) {
	m := p.entry(projectID)
	if m.waiting.Load() > 0 || !m.TryLock() {
		return nil, false
	}
	return m.hold(guestRefreshHolder), true
}

// LockBackground takes projectID's lock for work the daemon does on
// its own, what being how BusyText describes it to a user waiting
// meanwhile. It waits like Lock, but gives up with ctx's error once
// ctx ends, so a daemon stopping is not held up behind a long holder;
// the lock it would have taken is released as soon as it comes free.
func (p *ProjectLocks) LockBackground(ctx context.Context, projectID, what string) (func(), error) {
	m := p.entry(projectID)
	if m.TryLock() {
		return m.hold(what), nil
	}
	m.waiting.Add(1)
	got := make(chan struct{})
	go func() {
		m.Lock()
		close(got)
	}()
	select {
	case <-got:
		m.waiting.Add(-1)
		return m.hold(what), nil
	case <-ctx.Done():
		go func() {
			<-got
			m.waiting.Add(-1)
			m.Unlock()
		}()
		return nil, ctx.Err()
	}
}

// BusyText says what holds projectID's lock, for a user waiting on it.
func (p *ProjectLocks) BusyText(projectID string) string {
	holder := fmt.Sprintf("another devm command on %s is running", projectID)
	if what := p.entry(projectID).holder.Load(); what != nil {
		holder = *what
	}
	return fmt.Sprintf("%s is busy: %s", projectID, holder)
}

// LockWaiting takes projectID's lock. When something else holds it, it
// first tells waiting what (BusyText), then waits; an error from
// waiting ends it without the lock.
func (p *ProjectLocks) LockWaiting(projectID string, waiting func(text string) error) (func(), error) {
	if unlock, ok := p.TryLock(projectID); ok {
		return unlock, nil
	}
	if err := waiting(p.BusyText(projectID)); err != nil {
		return nil, err
	}
	return p.Lock(projectID), nil
}

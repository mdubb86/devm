package host

import (
	"sync"
	"time"

	"github.com/mdubb86/devm/internal/wire"
)

type VMState string

const (
	VMAbsent  VMState = "absent"
	VMStopped VMState = "stopped"
	VMRunning VMState = "running"
)

// ApproveStateSummary is the cache-side subset of approve-gate signals
// safe to hold in memory. Byte payloads (current_devm_bytes,
// approved_devm_bytes) are NOT cached — those live on disk and are
// read when the approve review is asked for. This summary supports quick
// "is it diverged?" polling via /status/all and future consumers.
type ApproveStateSummary struct {
	Diverged      bool
	ApprovedSince *time.Time
}

type ProjectRow struct {
	MacCwd              string
	VMState             VMState
	IronProxyHealth     wire.ProxyHealth
	ApproveState        ApproveStateSummary
	ProxyListenerHealth bool
	LastReconciledAt    time.Time
}

type GlobalState struct {
	Build            wire.Build
	LastReconciledAt time.Time
}

// StateCache is the daemon's single authoritative model of "what is
// the current state of every project?" Reads are O(1) map lookups
// under RLock. Writes take the exclusive Lock but do no I/O — callers
// must produce final values off-lock and then call one setter each.
type StateCache struct {
	mu     sync.RWMutex
	rows   map[string]ProjectRow
	global GlobalState
	// onChange, when set, is called with the project after each write
	// to its row, once the lock is released.
	onChange func(project string)
}

func NewStateCache() *StateCache {
	return &StateCache{rows: make(map[string]ProjectRow)}
}

func (c *StateCache) Global() GlobalState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.global
}

func (c *StateCache) ProjectRow(name string) (ProjectRow, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	row, ok := c.rows[name]
	return row, ok
}

func (c *StateCache) AllProjectRows() map[string]ProjectRow {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make(map[string]ProjectRow, len(c.rows))
	for k, v := range c.rows {
		out[k] = v
	}
	return out
}

func (c *StateCache) SetBuild(b wire.Build) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.global.Build = b
}

func (c *StateCache) TouchGlobalReconciled() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.global.LastReconciledAt = time.Now()
}

// Rows are created in exactly two places: startVM (AddProject, under
// the project lock) and daemon boot (seedCacheRows, one per state
// snapshot on disk). Every other write goes through UpdateProject and
// leaves a missing row missing: after stopVM destroys a project, a
// crash callback, approve or watchdog write that lands
// late must not bring the row back.

// AddProject creates an empty row for name if it has none.
func (c *StateCache) AddProject(name string) {
	c.mu.Lock()
	if _, ok := c.rows[name]; !ok {
		c.rows[name] = ProjectRow{}
	}
	c.mu.Unlock()
	c.changed(name)
}

// UpdateProject applies fn to name's row and reports whether the row
// existed. It never creates a row.
func (c *StateCache) UpdateProject(name string, fn func(*ProjectRow)) bool {
	c.mu.Lock()
	row, ok := c.rows[name]
	if !ok {
		c.mu.Unlock()
		return false
	}
	fn(&row)
	c.rows[name] = row
	c.mu.Unlock()
	c.changed(name)
	return true
}

func (c *StateCache) SetMacCwd(name, cwd string) {
	c.UpdateProject(name, func(row *ProjectRow) { row.MacCwd = cwd })
}

func (c *StateCache) SetVMState(name string, state VMState) {
	c.UpdateProject(name, func(row *ProjectRow) { row.VMState = state })
}

func (c *StateCache) SetIronProxyHealth(name string, h wire.ProxyHealth) {
	c.UpdateProject(name, func(row *ProjectRow) { row.IronProxyHealth = h })
}

func (c *StateCache) SetApproveState(name string, s ApproveStateSummary) {
	c.UpdateProject(name, func(row *ProjectRow) { row.ApproveState = s })
}

func (c *StateCache) SetProxyListenerHealth(name string, healthy bool) {
	c.UpdateProject(name, func(row *ProjectRow) { row.ProxyListenerHealth = healthy })
}

func (c *StateCache) TouchProjectReconciled(name string) {
	c.UpdateProject(name, func(row *ProjectRow) { row.LastReconciledAt = time.Now() })
}

func (c *StateCache) RemoveProject(name string) {
	c.mu.Lock()
	delete(c.rows, name)
	c.mu.Unlock()
	c.changed(name)
}

func (c *StateCache) changed(project string) {
	if c.onChange != nil {
		c.onChange(project)
	}
}

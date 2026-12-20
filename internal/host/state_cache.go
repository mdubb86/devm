package host

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/mutagen/syncname"
	"github.com/mdubb86/devm/internal/wire"
)

type VMState string

const (
	VMAbsent  VMState = "absent"
	VMStopped VMState = "stopped"
	VMRunning VMState = "running"
)

// MutagenSessionHealth is the per-session cache entry for one mutagen
// sync session: its current State, a short machine-readable Reason
// explaining why it's in that state (used by the Hint formatter and
// the daemon logs), and the Conflicts count mutagen is currently
// reporting for it (0 when none).
type MutagenSessionHealth struct {
	State     wire.MutagenState
	Reason    string
	Conflicts int
}

// MutagenHealth is the per-project view of mutagen sync health: one
// MutagenSessionHealth per observed session, keyed by the session's
// entity label (mutagen.EntityLabel).
type MutagenHealth struct {
	Sessions map[string]MutagenSessionHealth
}

// Aggregate returns the worst state across every session in h,
// following dead > degraded > ok precedence. A nil receiver or an
// empty Sessions map both report MutagenOK, so callers never need to
// nil-check before asking.
func (h *MutagenHealth) Aggregate() wire.MutagenState {
	if h == nil || len(h.Sessions) == 0 {
		return wire.MutagenOK
	}
	worst := wire.MutagenOK
	for _, s := range h.Sessions {
		switch s.State {
		case wire.MutagenDead:
			return wire.MutagenDead
		case wire.MutagenDegraded:
			worst = wire.MutagenDegraded
		}
	}
	return worst
}

// Hint returns a one-line operator-facing recovery suggestion for the
// project's current aggregate. A session reported unlabeled →
// `run `devm stop && devm start` to relabel its sessions`. Otherwise:
// nil receiver or healthy aggregate → "";
// dead aggregate → `run `devm start` to recreate` (session-independent);
// degraded aggregate → `run `mutagen sync list <session-name>` to
// review`, naming the first "worst" session — config-sync first, then
// alphabetical by label among the degraded ones.
func (h *MutagenHealth) Hint(projectID string) string {
	if h == nil {
		return ""
	}
	for _, s := range h.Sessions {
		if s.Reason == wire.MutagenReasonUnlabeled {
			return "run `devm stop && devm start` to relabel its sessions"
		}
	}
	switch h.Aggregate() {
	case wire.MutagenDead:
		return "run `devm start` to recreate"
	case wire.MutagenDegraded:
		label := firstDegradedSessionLabel(h.Sessions)
		return fmt.Sprintf("run `mutagen sync list %s` to review", mutagen.SessionName(projectID, label))
	}
	return ""
}

// firstDegradedSessionLabel picks the label whose session the Hint
// names for a degraded aggregate. config-sync sorts first (it's the
// one the operator least expects to fail; surfacing it ahead of a
// repo entity makes the common devm.yaml-drift case diagnosable at a
// glance); the rest are alphabetical.
func firstDegradedSessionLabel(sessions map[string]MutagenSessionHealth) string {
	var labels []string
	for label, s := range sessions {
		if s.State == wire.MutagenDegraded {
			labels = append(labels, label)
		}
	}
	sort.Slice(labels, func(i, j int) bool {
		if labels[i] == syncname.ConfigSyncLabel {
			return true
		}
		if labels[j] == syncname.ConfigSyncLabel {
			return false
		}
		return labels[i] < labels[j]
	})
	if len(labels) == 0 {
		return ""
	}
	return labels[0]
}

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
	MutagenHealth       *MutagenHealth
	ApproveState        ApproveStateSummary
	ProxyListenerHealth bool
	LastReconciledAt    time.Time

	// ExpectedSessionLabels is the project's complete set of mutagen
	// sync-session labels, written once at SetupVolumesPhase time and
	// rehydrated from the state snapshot on daemon-restart adopt. nil
	// means "not yet populated" (a project whose volumeSync hasn't
	// run this daemon lifetime and whose snapshot didn't carry the
	// field either); a non-nil slice (possibly empty) means "populated"
	// — the monitor diff path and MarkProjectMutagenSessionsDead both
	// treat the nil / non-nil distinction as the authoritative signal
	// for whether this project's expected-session set is known yet.
	ExpectedSessionLabels []string
}

type GlobalState struct {
	Build            wire.Build
	MutagenDaemonPID int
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

func (c *StateCache) SetMutagenDaemonPID(pid int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.global.MutagenDaemonPID = pid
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
// crash callback, monitor update, approve or watchdog write that lands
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

// SetMutagenSessionHealth upserts one session's health under project.
// Copy-on-write: builds a fresh *MutagenHealth + Sessions map and
// swaps the pointer on the row, so any reader-held alias from a prior
// ProjectRow()/AllProjectRows() copy keeps iterating an immutable
// snapshot. In-place mutation would race readers calling Aggregate /
// Hint off-lock — the RWMutex only guards the rows map, not the
// *MutagenHealth it carries.
func (c *StateCache) SetMutagenSessionHealth(project, label string, h MutagenSessionHealth) {
	c.UpdateProject(project, func(row *ProjectRow) {
		sessions := make(map[string]MutagenSessionHealth)
		if row.MutagenHealth != nil {
			for k, v := range row.MutagenHealth.Sessions {
				sessions[k] = v
			}
		}
		sessions[label] = h
		row.MutagenHealth = &MutagenHealth{Sessions: sessions}
	})
}

// MarkMutagenSessionMissing is the shorthand for the case the monitor
// stopped reporting a session: dead state with reason "missing".
func (c *StateCache) MarkMutagenSessionMissing(project, label string) {
	c.SetMutagenSessionHealth(project, label, MutagenSessionHealth{
		State:  wire.MutagenDead,
		Reason: "missing",
	})
}

// MarkProjectMutagenSessionsDead flips every label in the project's
// ExpectedSessionLabels to dead with the supplied reason — the
// aggregate-fail path for daemon-down and monitor-down. The expected
// list is the source of truth: on a fresh adopt the Sessions map may
// be empty while the monitor hasn't yet observed the first tick, and
// those labels still need to flip. A project whose ExpectedSessionLabels
// is nil (never seeded, not even by rehydrate) is a no-op.
// Copy-on-write (see SetMutagenSessionHealth).
func (c *StateCache) MarkProjectMutagenSessionsDead(project, reason string) {
	c.UpdateProject(project, func(row *ProjectRow) {
		if row.ExpectedSessionLabels == nil {
			return
		}
		sessions := make(map[string]MutagenSessionHealth, len(row.ExpectedSessionLabels))
		for _, label := range row.ExpectedSessionLabels {
			sessions[label] = MutagenSessionHealth{State: wire.MutagenDead, Reason: reason}
		}
		row.MutagenHealth = &MutagenHealth{Sessions: sessions}
	})
}

// SetMutagenExpectedLabels seeds the complete expected-label set for
// project. Defensive copy: the caller's slice is cloned on the way in,
// so a later caller-side mutation can't corrupt the cache. nil input
// is distinct from an empty slice: nil means "not yet populated" and
// an empty non-nil slice means "populated with zero expected labels"
// (the degenerate case of a project with no mirrored entities, where
// config-sync still runs).
func (c *StateCache) SetMutagenExpectedLabels(project string, labels []string) {
	c.UpdateProject(project, func(row *ProjectRow) {
		if labels == nil {
			row.ExpectedSessionLabels = nil
			return
		}
		cp := make([]string, len(labels))
		copy(cp, labels)
		row.ExpectedSessionLabels = cp
	})
}

// MutagenExpectedLabels returns the project's expected-label set as a
// defensive copy. nil iff the project has never been seeded (the
// "unknown" signal; distinguishable from a populated but empty slice).
func (c *StateCache) MutagenExpectedLabels(project string) []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	row, ok := c.rows[project]
	if !ok || row.ExpectedSessionLabels == nil {
		return nil
	}
	cp := make([]string, len(row.ExpectedSessionLabels))
	copy(cp, row.ExpectedSessionLabels)
	return cp
}

// ClearMutagenHealth sets ProjectRow.MutagenHealth back to nil — the
// canonical "no mutagen sessions for this project" signal, distinct
// from an empty Sessions map.
func (c *StateCache) ClearMutagenHealth(project string) {
	c.UpdateProject(project, func(row *ProjectRow) { row.MutagenHealth = nil })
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

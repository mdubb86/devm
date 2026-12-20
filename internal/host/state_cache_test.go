package host

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/mutagen/syncname"
	"github.com/mdubb86/devm/internal/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStateCache_NewIsEmpty(t *testing.T) {
	c := NewStateCache()
	assert.Empty(t, c.AllProjectRows())
	g := c.Global()
	assert.Equal(t, 0, g.MutagenDaemonPID)
}

func TestStateCache_SetMacCwd_ThenGet(t *testing.T) {
	c := NewStateCache()
	c.AddProject("proj")
	c.SetMacCwd("proj", "/Users/x/proj")
	row, ok := c.ProjectRow("proj")
	require.True(t, ok)
	assert.Equal(t, "/Users/x/proj", row.MacCwd)
}

func TestStateCache_SetVMState_TransitionsCorrectly(t *testing.T) {
	c := NewStateCache()
	c.AddProject("p")
	c.SetMacCwd("p", "/x")
	c.SetVMState("p", VMRunning)
	row, _ := c.ProjectRow("p")
	assert.Equal(t, VMRunning, row.VMState)
	c.SetVMState("p", VMStopped)
	row, _ = c.ProjectRow("p")
	assert.Equal(t, VMStopped, row.VMState)
}

func TestStateCache_ProjectRow_UnknownReturnsFalse(t *testing.T) {
	c := NewStateCache()
	row, ok := c.ProjectRow("missing")
	assert.False(t, ok)
	assert.Equal(t, ProjectRow{}, row)
}

func TestStateCache_AllProjectRows_ReturnsCopy(t *testing.T) {
	c := NewStateCache()
	c.AddProject("p")
	c.SetMacCwd("p", "/x")
	m := c.AllProjectRows()
	m["p"] = ProjectRow{MacCwd: "/mutated"}
	row, _ := c.ProjectRow("p")
	assert.Equal(t, "/x", row.MacCwd, "AllProjectRows must return a copy; caller mutation must not leak")
}

func TestStateCache_RemoveProject_RemovesRow(t *testing.T) {
	c := NewStateCache()
	c.AddProject("p")
	c.SetMacCwd("p", "/x")
	c.RemoveProject("p")
	_, ok := c.ProjectRow("p")
	assert.False(t, ok)
}

func TestStateCache_TouchProjectReconciled_UpdatesTimestamp(t *testing.T) {
	c := NewStateCache()
	c.AddProject("p")
	c.SetMacCwd("p", "/x")
	before := time.Now()
	c.TouchProjectReconciled("p")
	row, _ := c.ProjectRow("p")
	assert.False(t, row.LastReconciledAt.Before(before))
}

func TestStateCache_UpdateProject_NeverCreatesRow(t *testing.T) {
	c := NewStateCache()
	assert.False(t, c.UpdateProject("p", func(row *ProjectRow) { row.VMState = VMRunning }))
	c.TouchProjectReconciled("p")
	_, ok := c.ProjectRow("p")
	assert.False(t, ok)
}

// Every per-project setter leaves a missing row missing; only
// AddProject creates one.
func TestStateCache_Setters_NeverCreateRow(t *testing.T) {
	c := NewStateCache()
	c.SetMacCwd("p", "/x")
	c.SetVMState("p", VMRunning)
	c.SetIronProxyHealth("p", wire.ProxyHealth{Status: wire.ProxyOK})
	c.SetMutagenSessionHealth("p", "repo", MutagenSessionHealth{State: wire.MutagenOK})
	c.MarkMutagenSessionMissing("p", "repo")
	c.MarkProjectMutagenSessionsDead("p", "daemon-down")
	c.SetMutagenExpectedLabels("p", []string{syncname.ConfigSyncLabel})
	c.ClearMutagenHealth("p")
	c.SetApproveState("p", ApproveStateSummary{Diverged: true})
	c.SetProxyListenerHealth("p", true)
	c.TouchProjectReconciled("p")
	_, ok := c.ProjectRow("p")
	assert.False(t, ok)
}

func TestStateCache_UpdateProject_AppliesToExistingRow(t *testing.T) {
	c := NewStateCache()
	c.AddProject("p")
	assert.True(t, c.UpdateProject("p", func(row *ProjectRow) { row.VMState = VMRunning }))
	row, ok := c.ProjectRow("p")
	require.True(t, ok)
	assert.Equal(t, VMRunning, row.VMState)
}

func TestStateCache_AddProject_KeepsExistingRow(t *testing.T) {
	c := NewStateCache()
	c.AddProject("p")
	c.SetMacCwd("p", "/x")
	c.AddProject("p")
	row, _ := c.ProjectRow("p")
	assert.Equal(t, "/x", row.MacCwd)
}

func TestStateCache_Global_SetBuildAndMutagenPID(t *testing.T) {
	c := NewStateCache()
	b := wire.Build{Version: "0.99.0", Commit: "abc", Date: "2026-09-08"}
	c.SetBuild(b)
	c.SetMutagenDaemonPID(4242)
	g := c.Global()
	assert.Equal(t, b, g.Build)
	assert.Equal(t, 4242, g.MutagenDaemonPID)
}

// ---------- MutagenHealth: Aggregate ----------

// TestMutagenHealth_Aggregate_DeadDominates proves the dead > degraded
// > ok precedence in Aggregate — one dead session makes the whole
// project dead regardless of what the rest are reporting.
func TestMutagenHealth_Aggregate_DeadDominates(t *testing.T) {
	h := &MutagenHealth{Sessions: map[string]MutagenSessionHealth{
		"repo":        {State: wire.MutagenOK},
		"vol-data":    {State: wire.MutagenDegraded},
		"config-sync": {State: wire.MutagenDead, Reason: "missing"},
	}}
	assert.Equal(t, wire.MutagenDead, h.Aggregate())
}

// TestMutagenHealth_Aggregate_DegradedBeatsOK proves one degraded
// session trumps every ok one, matching the brief's precedence rule.
func TestMutagenHealth_Aggregate_DegradedBeatsOK(t *testing.T) {
	h := &MutagenHealth{Sessions: map[string]MutagenSessionHealth{
		"repo":        {State: wire.MutagenOK},
		"vol-data":    {State: wire.MutagenOK},
		"config-sync": {State: wire.MutagenDegraded, Conflicts: 1},
	}}
	assert.Equal(t, wire.MutagenDegraded, h.Aggregate())
}

// TestMutagenHealth_Aggregate_NilAndEmpty_AreOK pins the nil-safe path:
// a nil receiver and an empty Sessions map both report healthy, so
// callers never have to nil-check before asking for the aggregate.
func TestMutagenHealth_Aggregate_NilAndEmpty_AreOK(t *testing.T) {
	var h *MutagenHealth
	assert.Equal(t, wire.MutagenOK, h.Aggregate(), "nil receiver must aggregate to ok")
	empty := &MutagenHealth{}
	assert.Equal(t, wire.MutagenOK, empty.Aggregate(), "empty Sessions map must aggregate to ok")
	emptyMap := &MutagenHealth{Sessions: map[string]MutagenSessionHealth{}}
	assert.Equal(t, wire.MutagenOK, emptyMap.Aggregate(), "zero-length Sessions map must aggregate to ok")
}

// TestMutagenHealth_Aggregate_SingleSession proves a single-session
// map reports that session's own state rather than defaulting to ok.
func TestMutagenHealth_Aggregate_SingleSession(t *testing.T) {
	for _, state := range []wire.MutagenState{wire.MutagenOK, wire.MutagenDegraded, wire.MutagenDead} {
		h := &MutagenHealth{Sessions: map[string]MutagenSessionHealth{
			"repo": {State: state},
		}}
		assert.Equal(t, state, h.Aggregate(), "single session of state %q must aggregate to that state", state)
	}
}

// ---------- MutagenHealth: Hint ----------

// TestMutagenHealth_Hint_Dead_PointsAtDevmStart pins the dead-aggregate
// hint text verbatim — the operator-facing recovery suggestion for a
// project whose sessions are gone is `devm start`, not a per-session
// mutagen query.
func TestMutagenHealth_Hint_Dead_PointsAtDevmStart(t *testing.T) {
	h := &MutagenHealth{Sessions: map[string]MutagenSessionHealth{
		"repo":        {State: wire.MutagenDead, Reason: "missing"},
		"config-sync": {State: wire.MutagenDead, Reason: "missing"},
	}}
	assert.Equal(t, "run `devm start` to recreate", h.Hint("myproj"))
}

// TestMutagenHealth_Hint_Degraded_PointsAtMutagenSyncList pins the
// degraded-aggregate hint text: it names the first worst session's
// FULL mutagen session name, with config-sync sorting first and then
// alphabetical by label among the degraded ones.
func TestMutagenHealth_Hint_Degraded_PointsAtMutagenSyncList(t *testing.T) {
	// config-sync degraded: hint must name the config-sync session even
	// though a repo entry sorts earlier alphabetically.
	withConfigSync := &MutagenHealth{Sessions: map[string]MutagenSessionHealth{
		"a-repo":      {State: wire.MutagenOK},
		"b-vol":       {State: wire.MutagenDegraded, Conflicts: 1},
		"config-sync": {State: wire.MutagenDegraded, Conflicts: 1},
	}}
	assert.Equal(t,
		"run `mutagen sync list devm-myproj-config-sync` to review",
		withConfigSync.Hint("myproj"))

	// No config-sync degraded: pick alphabetical first among degraded.
	noConfigSync := &MutagenHealth{Sessions: map[string]MutagenSessionHealth{
		"a-repo":      {State: wire.MutagenOK},
		"b-vol":       {State: wire.MutagenDegraded, Conflicts: 1},
		"c-vol":       {State: wire.MutagenDegraded, Conflicts: 1},
		"config-sync": {State: wire.MutagenOK},
	}}
	assert.Equal(t,
		"run `mutagen sync list devm-myproj-b-vol` to review",
		noConfigSync.Hint("myproj"))
}

// TestMutagenHealth_Hint_OKAndNil_AreEmpty pins the "no hint when
// nothing is wrong" contract: an ok aggregate and a nil receiver both
// return "".
func TestMutagenHealth_Hint_OKAndNil_AreEmpty(t *testing.T) {
	var h *MutagenHealth
	assert.Empty(t, h.Hint("myproj"), "nil receiver must hint empty")
	ok := &MutagenHealth{Sessions: map[string]MutagenSessionHealth{
		"repo": {State: wire.MutagenOK},
	}}
	assert.Empty(t, ok.Hint("myproj"), "healthy aggregate must hint empty")
}

// ---------- StateCache: per-session setters ----------

// TestStateCache_SetMutagenSessionHealth_ReplacesPrior proves the setter
// is upsert — a second call for the same label overwrites the first
// rather than appending. The non-nil-pointer invariant is also asserted:
// after any set, ProjectRow.MutagenHealth is non-nil.
func TestStateCache_SetMutagenSessionHealth_ReplacesPrior(t *testing.T) {
	c := NewStateCache()
	c.AddProject("p")
	c.SetMutagenSessionHealth("p", "repo", MutagenSessionHealth{State: wire.MutagenOK})
	c.SetMutagenSessionHealth("p", "repo", MutagenSessionHealth{State: wire.MutagenDead, Reason: "missing"})
	row, ok := c.ProjectRow("p")
	require.True(t, ok)
	require.NotNil(t, row.MutagenHealth)
	require.Len(t, row.MutagenHealth.Sessions, 1)
	assert.Equal(t, MutagenSessionHealth{State: wire.MutagenDead, Reason: "missing"}, row.MutagenHealth.Sessions["repo"])
}

// TestStateCache_SetMutagenSessionHealth_AllocatesOnFirstCall proves
// the setter lazily allocates MutagenHealth and its Sessions map — a
// caller must never have to pre-initialize the pointer.
func TestStateCache_SetMutagenSessionHealth_AllocatesOnFirstCall(t *testing.T) {
	c := NewStateCache()
	c.AddProject("p")
	c.SetMutagenSessionHealth("p", "config-sync", MutagenSessionHealth{State: wire.MutagenOK})
	row, _ := c.ProjectRow("p")
	require.NotNil(t, row.MutagenHealth)
	require.NotNil(t, row.MutagenHealth.Sessions)
	assert.Equal(t, wire.MutagenOK, row.MutagenHealth.Sessions["config-sync"].State)
}

// TestStateCache_MarkMutagenSessionMissing_SetsDeadWithReasonMissing
// pins the shorthand: a session mutagen has stopped reporting gets a
// dead entry with the literal reason "missing", not just unspecified
// dead — the reason is what drives the "run `devm start` to recreate"
// hint downstream.
func TestStateCache_MarkMutagenSessionMissing_SetsDeadWithReasonMissing(t *testing.T) {
	c := NewStateCache()
	c.AddProject("p")
	c.MarkMutagenSessionMissing("p", "repo")
	row, _ := c.ProjectRow("p")
	require.NotNil(t, row.MutagenHealth)
	got, ok := row.MutagenHealth.Sessions["repo"]
	require.True(t, ok)
	assert.Equal(t, wire.MutagenDead, got.State)
	assert.Equal(t, "missing", got.Reason)
}

// TestStateCache_MarkProjectMutagenSessionsDead_FlipsEveryKnownLabel
// pins the aggregate-fail setter: every label in the project's
// ExpectedSessionLabels flips to dead with the supplied reason,
// regardless of prior state or whether a Sessions entry for it exists
// yet. The expected-labels list is the source of truth — the monitor
// may not have reported some of them yet on a fresh adopt, and they
// still get flipped.
func TestStateCache_MarkProjectMutagenSessionsDead_FlipsEveryKnownLabel(t *testing.T) {
	c := NewStateCache()
	c.AddProject("p")
	c.SetMutagenExpectedLabels("p", []string{"config-sync", "repo"})
	// Seed only one of the two expected labels in the Sessions map —
	// the other must still get flipped from the expected list.
	c.SetMutagenSessionHealth("p", "config-sync", MutagenSessionHealth{State: wire.MutagenDegraded, Conflicts: 2})

	c.MarkProjectMutagenSessionsDead("p", "daemon-down")

	row, _ := c.ProjectRow("p")
	require.NotNil(t, row.MutagenHealth)
	require.Len(t, row.MutagenHealth.Sessions, 2)
	for _, label := range []string{"config-sync", "repo"} {
		s, ok := row.MutagenHealth.Sessions[label]
		require.True(t, ok, "label %q must be present", label)
		assert.Equal(t, wire.MutagenDead, s.State, "label %q must be flipped to dead", label)
		assert.Equal(t, "daemon-down", s.Reason, "label %q must carry the supplied reason", label)
	}
}

// TestStateCache_MarkProjectMutagenSessionsDead_NoopOnEmpty pins that
// a project the cache has never seeded ExpectedSessionLabels for stays
// nil — no phantom row gets created, no empty MutagenHealth gets
// materialized. The expected-labels list is the source; without it,
// there's no "every known label" to flip.
func TestStateCache_MarkProjectMutagenSessionsDead_NoopOnEmpty(t *testing.T) {
	c := NewStateCache()
	c.MarkProjectMutagenSessionsDead("unseen", "daemon-down")
	_, ok := c.ProjectRow("unseen")
	assert.False(t, ok, "unseen project must not be materialized by MarkProjectMutagenSessionsDead")
}

// ---------- ExpectedSessionLabels ----------

// TestStateCache_ExpectedSessionLabels_RoundTrip pins the setter +
// getter contract: the slice passed in survives the round-trip in the
// same order, and both sides take a defensive copy so a caller mutating
// its own slice after the set (or after the get) doesn't corrupt the
// cache's state.
func TestStateCache_ExpectedSessionLabels_RoundTrip(t *testing.T) {
	c := NewStateCache()
	c.AddProject("p")
	in := []string{"config-sync", "app", "pg-data"}
	c.SetMutagenExpectedLabels("p", in)

	got := c.MutagenExpectedLabels("p")
	assert.Equal(t, []string{"config-sync", "app", "pg-data"}, got, "round-trip must preserve order")

	// Mutate the caller's input slice after the set — the cache must
	// have taken a defensive copy.
	in[0] = "mutated"
	gotAfterInputMutation := c.MutagenExpectedLabels("p")
	assert.Equal(t, []string{"config-sync", "app", "pg-data"}, gotAfterInputMutation,
		"SetMutagenExpectedLabels must defensively copy; later caller-side mutation must not leak in")

	// Mutate the getter's output — a subsequent get must still see the
	// original value.
	got[0] = "clobbered"
	gotAfterOutputMutation := c.MutagenExpectedLabels("p")
	assert.Equal(t, []string{"config-sync", "app", "pg-data"}, gotAfterOutputMutation,
		"MutagenExpectedLabels must defensively copy; caller-side mutation of the returned slice must not leak back")
}

// TestStateCache_MutagenExpectedLabels_EmptyForUnknownProject pins that
// a project the cache has never seeded expected labels for returns nil
// — distinguishable from the "seeded with zero expected labels" case,
// which returns a non-nil empty slice.
func TestStateCache_MutagenExpectedLabels_EmptyForUnknownProject(t *testing.T) {
	c := NewStateCache()
	c.AddProject("seeded-empty")
	assert.Nil(t, c.MutagenExpectedLabels("unseen"),
		"never-seeded project must return nil (not an empty slice) to distinguish 'unknown' from 'empty'")

	c.SetMutagenExpectedLabels("seeded-empty", []string{})
	got := c.MutagenExpectedLabels("seeded-empty")
	require.NotNil(t, got, "a project seeded with an explicitly empty slice must return non-nil")
	assert.Empty(t, got)
}

// TestStateCache_ClearMutagenHealth_SetsNilPointer pins the clear
// setter: it must set MutagenHealth back to nil, not to an empty
// struct — "no sessions observed" vs "zero sessions observed" are
// distinguishable, and only the nil form carries the right signal.
func TestStateCache_ClearMutagenHealth_SetsNilPointer(t *testing.T) {
	c := NewStateCache()
	c.SetMutagenSessionHealth("p", "repo", MutagenSessionHealth{State: wire.MutagenDead})
	c.ClearMutagenHealth("p")
	row, _ := c.ProjectRow("p")
	assert.Nil(t, row.MutagenHealth, "ClearMutagenHealth must set the pointer back to nil")
}

// TestStateCache_ConcurrentReadWrite_MutagenHealth_RaceFree pins that
// a reader iterating ProjectRow.MutagenHealth off-lock (via Aggregate
// or Hint) never races a concurrent writer mutating the same project's
// sessions. The RWMutex only guards the rows map; a *MutagenHealth
// aliased out to a reader-copy row must be treated as immutable by
// the setters — or runtime's "concurrent map read and map write"
// fatal fires under enough load. Run with -race to exercise it.
func TestStateCache_ConcurrentReadWrite_MutagenHealth_RaceFree(t *testing.T) {
	c := NewStateCache()
	// Seed one session so the first writer iteration touches a
	// non-empty Sessions map (MarkProjectMutagenSessionsDead no-ops
	// otherwise, which would mask the race).
	c.SetMutagenSessionHealth("p", "repo", MutagenSessionHealth{State: wire.MutagenOK})
	// Seed expected labels so MarkProjectMutagenSessionsDead has
	// something to iterate (its source of truth is now the expected
	// list, not the Sessions map).
	c.SetMutagenExpectedLabels("p", []string{"repo"})

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Writers: hammer the two mutating setters with a fresh label each
	// iteration so Sessions grows, then fold it all to dead.
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			n := 0
			for {
				select {
				case <-stop:
					return
				default:
					n++
					c.SetMutagenSessionHealth("p", fmtLabel(id, n), MutagenSessionHealth{State: wire.MutagenOK})
					c.MarkProjectMutagenSessionsDead("p", "daemon-down")
					c.MarkMutagenSessionMissing("p", fmtLabel(id, n))
				}
			}
		}(i)
	}

	// Readers: hold the aliased pointer and iterate it off-lock via
	// Aggregate / Hint, which both range over Sessions.
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					rows := c.AllProjectRows()
					for _, row := range rows {
						_ = row.MutagenHealth.Aggregate()
						_ = row.MutagenHealth.Hint("p")
					}
				}
			}
		}()
	}

	time.Sleep(100 * time.Millisecond)
	close(stop)
	wg.Wait()
}

func fmtLabel(id, n int) string {
	return fmt.Sprintf("label-%d-%d", id, n)
}

func TestStateCache_ConcurrentReadWrite_RaceFree(t *testing.T) {
	// Verifies RWMutex + copy-on-return semantics under -race.
	c := NewStateCache()
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					c.AddProject("p")
					c.SetMacCwd("p", "/x")
					c.SetVMState("p", VMRunning)
					_, _ = c.ProjectRow("p")
					_ = c.AllProjectRows()
					_ = c.Global()
				}
			}
		}(i)
	}
	time.Sleep(50 * time.Millisecond)
	close(stop)
	wg.Wait()
}

package host

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/wire"
)

// ---------- parseMutagenMonitorLine ----------

func TestParseMutagenMonitorLine_FourFields(t *testing.T) {
	line, ok := parseMutagenMonitorLine("proj|code|devm-proj|Watching|0")
	require.True(t, ok)
	assert.Equal(t, monitorLine{project: "proj", entity: "code", host: "devm-proj", status: "Watching"}, line)
}

func TestParseMutagenMonitorLine_ParsesPositiveConflicts(t *testing.T) {
	line, ok := parseMutagenMonitorLine("proj|code|devm-proj|Watching|7")
	require.True(t, ok)
	assert.Equal(t, monitorLine{project: "proj", entity: "code", host: "devm-proj", status: "Watching", conflicts: 7}, line)
}

// A session devm did not label renders with empty label fields; the
// line parses, carries no project, and keeps its guest host.
func TestParseMutagenMonitorLine_UnlabelledSession(t *testing.T) {
	line, ok := parseMutagenMonitorLine("||devm-proj|Watching|0")
	require.True(t, ok)
	assert.Equal(t, monitorLine{host: "devm-proj", status: "Watching"}, line)
}

func TestParseMutagenMonitorLine_RejectsNonNumericConflicts(t *testing.T) {
	_, ok := parseMutagenMonitorLine("proj|code|devm-proj|Watching|notanumber")
	assert.False(t, ok)
}

func TestParseMutagenMonitorLine_RejectsNegativeConflicts(t *testing.T) {
	_, ok := parseMutagenMonitorLine("proj|code|devm-proj|Watching|-1")
	assert.False(t, ok)
}

func TestParseMutagenMonitorLine_RejectsMalformed(t *testing.T) {
	for _, line := range []string{
		"",
		"no-pipes-here",
		"proj|code|devm-proj|Watching",
		"proj|code|devm-proj||0",
		"proj||devm-proj|Watching|0",
		"|code|devm-|Watching|0",
		"proj|code|devm-proj|Watching|0|extra",
		"proj|code|Watching|0",
		mutagenMonitorTickMarker,
	} {
		_, ok := parseMutagenMonitorLine(line)
		assert.False(t, ok, "expected %q to be rejected", line)
	}
}

// TestParseMutagenMonitorLine_EmptyConflictsReadAsZero pins the
// belt-and-suspenders tolerance for an empty conflicts field. Mutagen's
// template renders `{{len .Conflicts}}` on a nil slice as empty
// string; the live template already guards against that, but the
// parser must also tolerate "project|entity|devm-project|status|" shapes so a future
// upstream render regression (or a mutagen version that drops the
// field) does not take down every session via sustained parse failure.
// Pinned by the e2e silent-stall regression test.
func TestParseMutagenMonitorLine_EmptyConflictsReadAsZero(t *testing.T) {
	line, ok := parseMutagenMonitorLine("proj|code|devm-proj|Disconnected|")
	require.True(t, ok, "empty conflicts field must be accepted as conflicts=0")
	assert.Equal(t, monitorLine{project: "proj", entity: "code", host: "devm-proj", status: "Disconnected"}, line)
}

// TestMutagenMonitorTemplate_GuardsOnSessionState pins the form of
// the template's conflicts field: the guard MUST be on
// `.SessionState`, not `.Conflicts`.
//
// Backstory: in the mutagen 0.18.1 per-session template context,
// `.Conflicts` is a slice field promoted through an embedded
// `*SessionState` pointer. On a session that hasn't connected yet
// (`Disconnected`, almost certainly pre-handshake `ConnectingAlpha`),
// `.SessionState` is nil and any reference to `.Conflicts` — even
// inside a `{{if .Conflicts}}` guard — blows up the template engine
// with "indirection through nil pointer to embedded struct field
// SessionState" and aborts the monitor subprocess mid-tick. Guarding
// on `.SessionState` makes the `len .Conflicts` branch unreachable
// when the pointer is nil, so pre-connect sessions render `|0`
// cleanly.
//
// This test locks the written form of the template so a future edit
// back to guarding on `.Conflicts` (or no guard at all) fails here
// immediately, not via the e2e. The render-against-stub below is a
// sanity check — Go's `text/template` deref semantics on an embedded
// nil pointer match mutagen's engine (both error on access), so the
// stub renders correctly only when the written guard is on the
// pointer field itself.
func TestMutagenMonitorTemplate_GuardsOnSessionState(t *testing.T) {
	assert.Contains(t, mutagenMonitorTemplate, "{{if .SessionState}}{{len .Conflicts}}{{else}}0{{end}}",
		"template must guard on .SessionState (the pointer field that's nil on pre-connect sessions), not .Conflicts (a slice promoted through it — referencing it on a nil-SessionState session aborts the monitor subprocess)")

	// Render against a stub whose session type embeds a nilable
	// *SessionState pointer and promotes Conflicts through it — the
	// same shape mutagen's per-session template context uses. A nil
	// SessionState models a Disconnected session.
	type SessionState struct {
		Conflicts []struct{}
	}
	type endpoint struct {
		Host string
	}
	type session struct {
		Name   string
		Labels map[string]string
		Beta   endpoint
		Status string
		*SessionState
	}
	labels := map[string]string{mutagen.ProjectLabel: "proj", mutagen.EntityLabel: "code"}
	beta := endpoint{Host: "devm-proj"}

	tmpl, err := template.New("monitor").Parse(mutagenMonitorTemplate)
	require.NoError(t, err)

	// Disconnected (nil *SessionState) — must render |0.
	var discBuf bytes.Buffer
	require.NoError(t, tmpl.Execute(&discBuf, []session{{Name: "devm-proj-code", Labels: labels, Beta: beta, Status: "Disconnected"}}))
	assert.Equal(t,
		"proj|code|devm-proj|Disconnected|0\n"+mutagenMonitorTickMarker+"\n",
		discBuf.String(),
		"nil-SessionState session must render |0; if this fails, the written guard is wrong")

	// Watching (non-nil SessionState, nil Conflicts slice) — must render |0.
	var watchBuf bytes.Buffer
	require.NoError(t, tmpl.Execute(&watchBuf, []session{{
		Name:         "devm-proj-code",
		Labels:       labels,
		Beta:         beta,
		Status:       "Watching",
		SessionState: &SessionState{},
	}}))
	assert.Equal(t,
		"proj|code|devm-proj|Watching|0\n"+mutagenMonitorTickMarker+"\n",
		watchBuf.String())

	// Watching with conflicts — must render the slice length.
	var confBuf bytes.Buffer
	require.NoError(t, tmpl.Execute(&confBuf, []session{{
		Name:         "devm-proj-code",
		Labels:       labels,
		Beta:         beta,
		Status:       "Watching",
		SessionState: &SessionState{Conflicts: make([]struct{}, 3)},
	}}))
	assert.Equal(t,
		"proj|code|devm-proj|Watching|3\n"+mutagenMonitorTickMarker+"\n",
		confBuf.String())

	// A session with no labels renders empty label fields.
	var plainBuf bytes.Buffer
	require.NoError(t, tmpl.Execute(&plainBuf, []session{{Name: "devm-proj-old", Beta: beta, Status: "Watching"}}))
	assert.Equal(t, "||devm-proj|Watching|0\n"+mutagenMonitorTickMarker+"\n", plainBuf.String())
}

// ---------- sessionHealthFromObservation ----------

// TestSessionHealthFromObservation_FailedStatusDominatesConflicts pins
// the precedence rule: a denylist status maps to Dead with the status
// as its Reason, and any Conflicts count mutagen is also reporting on
// that same session is dropped — "dead" subsumes "has conflicts" as a
// cause.
func TestSessionHealthFromObservation_FailedStatusDominatesConflicts(t *testing.T) {
	h := sessionHealthFromObservation(context.Background(), "HaltedOnRootDeletion", 5)
	assert.Equal(t, wire.MutagenDead, h.State)
	assert.Equal(t, "HaltedOnRootDeletion", h.Reason)
	assert.Equal(t, 0, h.Conflicts)
}

// TestSessionHealthFromObservation_ConflictsDegradeHealthyStatus pins
// the second rung of the decision tree: an otherwise healthy status
// with any non-zero Conflicts count maps to Degraded with reason
// "conflicts" and the count carried forward.
func TestSessionHealthFromObservation_ConflictsDegradeHealthyStatus(t *testing.T) {
	h := sessionHealthFromObservation(context.Background(), "Watching", 3)
	assert.Equal(t, wire.MutagenDegraded, h.State)
	assert.Equal(t, "conflicts", h.Reason)
	assert.Equal(t, 3, h.Conflicts)
}

// TestSessionHealthFromObservation_UnknownStatusIsDegradedNotOK pins
// the third rung of the decision tree: a status outside both the
// failure denylist and the known-healthy set maps to Degraded with
// reason "unknown-status". Operators still get the one-time warnf
// (pinned separately in TestSubscribeMutagenMonitor_UnknownStatusLoggedOnce),
// and the aggregate reflects "we don't know what this means" rather
// than quietly treating it as healthy.
func TestSessionHealthFromObservation_UnknownStatusIsDegradedNotOK(t *testing.T) {
	for _, status := range []string{"SomeFutureStatus", "HaltedOnConnectionError", ""} {
		h := sessionHealthFromObservation(context.Background(), status, 0)
		assert.Equal(t, wire.MutagenDegraded, h.State, "status %q should be degraded", status)
		assert.Equal(t, "unknown-status", h.Reason)
		assert.Equal(t, 0, h.Conflicts)
	}
}

// TestSessionHealthFromObservation_AllKnownHealthyStatuses_NoConflicts_AreOK
// covers all ten non-failure values of the real synchronization.Status
// enum: every one maps to MutagenOK with an empty Reason and zero
// Conflicts when Conflicts==0.
func TestSessionHealthFromObservation_AllKnownHealthyStatuses_NoConflicts_AreOK(t *testing.T) {
	for _, status := range []string{
		"Watching", "Scanning", "StagingBeta", "ConnectingAlpha", "ConnectingBeta",
		"StagingAlpha", "Reconciling", "Saving", "Transitioning", "WaitingForRescan",
	} {
		h := sessionHealthFromObservation(context.Background(), status, 0)
		assert.Equal(t, wire.MutagenOK, h.State, "status %q should be ok", status)
		assert.Equal(t, "", h.Reason, "status %q should have no reason", status)
		assert.Equal(t, 0, h.Conflicts, "status %q should have no conflicts", status)
	}
}

// TestSessionHealthFromObservation_AllStoppedStatuses_AreDeadWithMatchingReason
// covers all four stopped statuses (mutagen.Status.Stopped):
// each maps to MutagenDead with the status string itself as the Reason
// so the hint formatter and the logs name the specific failure mode.
func TestSessionHealthFromObservation_AllStoppedStatuses_AreDeadWithMatchingReason(t *testing.T) {
	for _, status := range []string{
		"Disconnected", "HaltedOnRootEmptied", "HaltedOnRootDeletion", "HaltedOnRootTypeChange",
	} {
		h := sessionHealthFromObservation(context.Background(), status, 0)
		assert.Equal(t, wire.MutagenDead, h.State, "status %q should be dead", status)
		assert.Equal(t, status, h.Reason, "status %q should carry itself as reason", status)
		assert.Equal(t, 0, h.Conflicts)
	}
}

// ---------- subscribeMutagenMonitorFromReader ----------

// writeMutagenMonitorTick writes one tick's session lines followed by
// the tick marker, in the exact shape mutagenMonitorTemplate renders.
func writeMutagenMonitorTick(t *testing.T, w io.Writer, lines ...string) {
	t.Helper()
	for _, l := range lines {
		fmt.Fprintf(w, "%s\n", l)
	}
	fmt.Fprintf(w, "%s\n", mutagenMonitorTickMarker)
}

// TestSubscribeMutagenMonitor_PerTickDiffUpdatesCache pins the core
// per-tick-diff behavior the spike (task-2-report.md finding 5)
// forced onto this design: mutagen re-emits every session's line on
// every tick, so the subscriber must diff the full table per tick
// against the previous tick's table, writing only real deltas rather
// than treating every re-emitted line as its own transition.
func TestSubscribeMutagenMonitor_PerTickDiffUpdatesCache(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("proj-a")
	cache.SetMacCwd("proj-a", "/a")
	cache.AddProject("proj-b")
	cache.SetMacCwd("proj-b", "/b")

	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		subscribeMutagenMonitorFromReader(context.Background(), reader, cache)
		close(done)
	}()

	// Tick 1: both sessions healthy — first-ever observation, so both
	// get written even though "previous" started empty.
	writeMutagenMonitorTick(t, writer,
		"proj-a|repo|devm-proj-a|Watching|0",
		"proj-b|repo|devm-proj-b|Watching|0",
	)
	// Wait for tick 1 to actually land in the cache — a nil-safe
	// Aggregate() alone would read MutagenOK off a never-written
	// MutagenHealth too, so the explicit non-nil check is what makes
	// this a wait rather than a vacuous pass.
	require.Eventually(t, func() bool {
		rowA, _ := cache.ProjectRow("proj-a")
		rowB, _ := cache.ProjectRow("proj-b")
		return rowA.MutagenHealth != nil && rowB.MutagenHealth != nil &&
			rowA.MutagenHealth.Aggregate() == wire.MutagenOK && rowB.MutagenHealth.Aggregate() == wire.MutagenOK
	}, 2*time.Second, 10*time.Millisecond)

	// Poison proj-a's cached session with a value a correct re-write
	// of "Watching|0" would clear (Watching with no conflicts maps to
	// MutagenOK, never MutagenDead). proj-a's observation does NOT
	// change in tick 2 below — if the subscriber wrongly rewrote every
	// re-emitted line instead of diffing, this poisoned value would be
	// clobbered back to MutagenOK and the assertion below would fail.
	cache.SetMutagenSessionHealth("proj-a", "repo", MutagenSessionHealth{State: wire.MutagenDead})

	// Tick 2: only proj-b transitions, to Disconnected.
	writeMutagenMonitorTick(t, writer,
		"proj-a|repo|devm-proj-a|Watching|0",
		"proj-b|repo|devm-proj-b|Disconnected|0",
	)
	require.Eventually(t, func() bool {
		rowB, _ := cache.ProjectRow("proj-b")
		return rowB.MutagenHealth.Aggregate() == wire.MutagenDead
	}, 2*time.Second, 10*time.Millisecond)

	rowA, _ := cache.ProjectRow("proj-a")
	assert.Equal(t, wire.MutagenDead, rowA.MutagenHealth.Aggregate(),
		"proj-a's unchanged session must not be rewritten by tick 2's diff")

	require.NoError(t, writer.Close())
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscribeMutagenMonitorFromReader did not return after writer close")
	}
}

// TestSubscribeMutagenMonitor_UnknownStatusMapsToDegraded feeds a
// status mutagen.ParseStatusName does not know through the full
// subscriber pipeline and asserts it surfaces as degraded with reason
// "unknown-status". See TestSubscribeMutagenMonitor_UnknownStatusLoggedOnce
// for the accompanying one-time warning this should also produce.
func TestSubscribeMutagenMonitor_UnknownStatusMapsToDegraded(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("proj-a")
	cache.SetMacCwd("proj-a", "/a")

	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		subscribeMutagenMonitorFromReader(context.Background(), reader, cache)
		close(done)
	}()

	writeMutagenMonitorTick(t, writer, "proj-a|repo|devm-proj-a|SomeNeverSeenStatus|0")

	require.Eventually(t, func() bool {
		row, _ := cache.ProjectRow("proj-a")
		return row.MutagenHealth != nil && row.MutagenHealth.Aggregate() == wire.MutagenDegraded
	}, 2*time.Second, 10*time.Millisecond)

	row, _ := cache.ProjectRow("proj-a")
	s := row.MutagenHealth.Sessions["repo"]
	assert.Equal(t, wire.MutagenDegraded, s.State)
	assert.Equal(t, "unknown-status", s.Reason)
	assert.Equal(t, 0, s.Conflicts)

	require.NoError(t, writer.Close())
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscribeMutagenMonitorFromReader did not return after writer close")
	}
}

// TestSubscribeMutagenMonitor_UnknownStatusLoggedOnce proves the
// per-status dedupe in sessionHealthFromObservation: the same
// unrecognized status, observed by two different sessions and then
// again after an intervening transition (three appearances total),
// produces exactly one daemonlog.Warnf line — not one per occurrence,
// which would flood the log if mutagen started emitting an
// unrecognized value on every tick.
func TestSubscribeMutagenMonitor_UnknownStatusLoggedOnce(t *testing.T) {
	const unknownStatus = "TestUnknownStatusLoggedOnce_NeverARealMutagenStatus"
	// The dedupe set lives for the whole process; leave this status out
	// of it so the next run of the test (-count) logs it again.
	t.Cleanup(func() { loggedUnknownStatuses.Delete(unknownStatus) })

	cache := NewStateCache()
	cache.AddProject("proj-a")
	cache.SetMacCwd("proj-a", "/a")
	cache.AddProject("proj-b")
	cache.SetMacCwd("proj-b", "/b")

	logs := captureDaemonErrors(t)

	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		subscribeMutagenMonitorFromReader(context.Background(), reader, cache)
		close(done)
	}()

	// Tick 1: both sessions report the unknown status for the first
	// time (previous is empty, so both trigger).
	writeMutagenMonitorTick(t, writer,
		"proj-a|repo|devm-proj-a|"+unknownStatus+"|0",
		"proj-b|repo|devm-proj-b|"+unknownStatus+"|0",
	)
	// Tick 2: proj-a transitions away, proj-b stays (no re-trigger).
	writeMutagenMonitorTick(t, writer,
		"proj-a|repo|devm-proj-a|Watching|0",
		"proj-b|repo|devm-proj-b|"+unknownStatus+"|0",
	)
	// Tick 3: proj-a transitions back into the unknown status — a
	// third distinct occurrence of the same status value.
	writeMutagenMonitorTick(t, writer,
		"proj-a|repo|devm-proj-a|"+unknownStatus+"|0",
		"proj-b|repo|devm-proj-b|"+unknownStatus+"|0",
	)

	require.Eventually(t, func() bool {
		rowA, _ := cache.ProjectRow("proj-a")
		return rowA.MutagenHealth != nil && rowA.MutagenHealth.Sessions["repo"].State == wire.MutagenDegraded &&
			rowA.MutagenHealth.Sessions["repo"].Reason == "unknown-status"
	}, 2*time.Second, 10*time.Millisecond)

	require.NoError(t, writer.Close())
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscribeMutagenMonitorFromReader did not return after writer close")
	}

	assert.Equal(t, 1, strings.Count(logs.String(), unknownStatus),
		"expected exactly one log line for the unrecognized status; got: %s", logs.String())
}

// TestSubscribeMutagenMonitor_HandlesReaderClose feeds a bounded
// reader that reaches EOF on its own (no explicit close call needed)
// and asserts the subscriber returns promptly instead of hanging —
// the failure mode -l/--long's bare-\r spinner mode would have hit
// with a \n-splitting bufio.Scanner (task-2-report.md finding 2).
func TestSubscribeMutagenMonitor_HandlesReaderClose(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("proj-a")
	cache.SetMacCwd("proj-a", "/a")

	body := "proj-a|repo|devm-proj-a|Watching|0\n" + mutagenMonitorTickMarker + "\n"
	r := strings.NewReader(body)

	done := make(chan struct{})
	go func() {
		subscribeMutagenMonitorFromReader(context.Background(), r, cache)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscribeMutagenMonitorFromReader did not return after reader EOF")
	}

	row, _ := cache.ProjectRow("proj-a")
	assert.Equal(t, wire.MutagenOK, row.MutagenHealth.Aggregate())
}

// TestSubscribeMutagenMonitorFromReader_ObservedTickSignal pins the
// return-value contract that the outer loop's backoff-reset gate
// depends on: a reader that emits at least one complete tick (session
// line + marker) returns true; a reader that closes before the first
// marker returns false. Without this signal, the outer loop's
// "successful reconnect resets backoff" logic would reset even when
// the subprocess died before ever serving state — a start-then-die
// crash loop would stay at the initial 5s cadence forever, defeating
// the exponential backoff.
func TestSubscribeMutagenMonitorFromReader_ObservedTickSignal(t *testing.T) {
	t.Run("full tick emitted", func(t *testing.T) {
		cache := NewStateCache()
		cache.AddProject("proj-a")
		cache.SetMacCwd("proj-a", "/a")
		body := "proj-a|repo|devm-proj-a|Watching|0\n" + mutagenMonitorTickMarker + "\n"
		got := subscribeMutagenMonitorFromReader(context.Background(), strings.NewReader(body), cache)
		assert.True(t, got, "reader with a complete tick must return true")
	})

	t.Run("no tick marker before EOF", func(t *testing.T) {
		cache := NewStateCache()
		got := subscribeMutagenMonitorFromReader(context.Background(), strings.NewReader(""), cache)
		assert.False(t, got, "empty reader must return false — no tick observed")
	})

	t.Run("session lines but no marker", func(t *testing.T) {
		cache := NewStateCache()
		cache.SetMacCwd("proj-a", "/a")
		// Session data arrived but the subprocess died before its
		// first tick boundary — from the outer loop's perspective this
		// is still a crash-before-first-full-observation.
		body := "proj-a|repo|devm-proj-a|Watching|0\n"
		got := subscribeMutagenMonitorFromReader(context.Background(), strings.NewReader(body), cache)
		assert.False(t, got, "session lines without a tick marker must return false")
	})
}

// ---------- subscribeMutagenMonitor (outer loop) ----------

// TestSubscribeMutagenMonitor_MarksDeadOnMonitorExit proves the fix for
// the real gap this monitor had: when the `mutagen sync monitor`
// subprocess exits — here, a fake mutagen binary that exits
// immediately with no output, standing in for the Mac-side mutagen
// daemon dying underneath it — nothing else writes to
// cache.MutagenHealth until the outer loop reconnects and observes a
// fresh tick. Without marking known projects dead on exit, a
// previously-healthy project would keep reporting "ok" for up to the
// watchdog's 60s tick, defeating the near-real-time signal. Seeds the
// cache with two known-healthy projects so there is something for the
// exit to flip.
func TestSubscribeMutagenMonitor_MarksDeadOnMonitorExit(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("proj-a")
	cache.SetMacCwd("proj-a", "/a")
	cache.AddProject("proj-b")
	cache.SetMacCwd("proj-b", "/b")
	// markRunningProjectsMutagenDead skips non-running projects (a stopped
	// project has no sync sessions to report dead about); mark both
	// running so the loop actually flips them.
	cache.SetVMState("proj-a", VMRunning)
	cache.SetVMState("proj-b", VMRunning)
	// Seed ExpectedSessionLabels — MarkProjectMutagenSessionsDead's
	// source of truth for "every known label" is now the expected list,
	// so without this the loop would no-op.
	cache.SetMutagenExpectedLabels("proj-a", []string{"repo"})
	cache.SetMutagenExpectedLabels("proj-b", []string{"repo"})
	cache.SetMutagenSessionHealth("proj-a", "repo", MutagenSessionHealth{State: wire.MutagenOK})
	cache.SetMutagenSessionHealth("proj-b", "repo", MutagenSessionHealth{State: wire.MutagenOK})

	fakeMutagen := useFakeExec(t, fakeExecSpec{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		subscribeMutagenMonitor(ctx, fakeMutagen, identity.Config{Name: "devm-test"}, cache)
		close(done)
	}()

	require.Eventually(t, func() bool {
		rowA, _ := cache.ProjectRow("proj-a")
		rowB, _ := cache.ProjectRow("proj-b")
		return rowA.MutagenHealth.Aggregate() == wire.MutagenDead && rowB.MutagenHealth.Aggregate() == wire.MutagenDead
	}, 2*time.Second, 10*time.Millisecond, "expected both known projects marked dead once the monitor subprocess exited")

	// Interrupt the reconnect backoff so the loop exits promptly
	// instead of respawning the fake binary for up to
	// mutagenMonitorReconnectBackoffInitial.
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscribeMutagenMonitor did not return after ctx cancellation")
	}
}

// TestSubscribeMutagenMonitor_NeverStartsADaemon pins that the monitor
// runs with mutagen's autostart disabled: a monitor that reconnects while
// the daemon is down must fail and retry, not start a daemon of its own
// that nothing supervises. The watchdog's mutagen check is what starts
// the daemon again.
//
// The fake `mutagen` captures its own env to a file rather than
// executing the real binary.
func TestSubscribeMutagenMonitor_NeverStartsADaemon(t *testing.T) {
	// A FIFO rather than a plain file: the read below returns only once
	// the shim has written its whole line, so the test never sees a file
	// the shell's redirection has created but not yet filled.
	envDump, fifo := openTestFIFO(t, "env-dump")
	// The fake writes MUTAGEN_DISABLE_AUTOSTART as a "key=val" line, then exits.
	// The exit makes subscribeMutagenMonitor's outer loop iterate; the
	// ctx cancel below stops the loop before the reconnect backoff
	// elapses.
	fakeMutagen := useFakeExec(t, fakeExecSpec{EnvKey: "MUTAGEN_DISABLE_AUTOSTART", EnvPath: envDump})
	cfg := identity.Config{Name: "devm-test-monitor-env"}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		subscribeMutagenMonitor(ctx, fakeMutagen, cfg, NewStateCache())
		close(done)
	}()

	type dump struct {
		line string
		err  error
	}
	dumped := make(chan dump, 1)
	go func() {
		line, err := bufio.NewReader(fifo).ReadString('\n')
		dumped <- dump{line, err}
	}()
	var body string
	select {
	case d := <-dumped:
		require.NoError(t, d.err)
		body = d.line
	case <-time.After(2 * time.Second):
		// Unblock the reader so its goroutine does not outlive the test.
		_, _ = fifo.WriteString("\n")
		t.Fatal("fake mutagen shim never ran or never dumped env")
	}
	assert.Equal(t, "MUTAGEN_DISABLE_AUTOSTART=1\n", body, "the monitor may start a mutagen daemon")

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscribeMutagenMonitor did not return after ctx cancellation")
	}
}

// TestMarkRunningProjectsMutagenDead_FlipsEveryExpectedSessionToMonitorDown
// pins the fan-out at the per-session layer: every expected label of
// every running project flips to {Dead, "monitor-down"}, not just the
// aggregate. Catches a scoping bug that would only mark the first
// label (or only a single hard-coded label) when the monitor
// subprocess is what's gone.
func TestMarkRunningProjectsMutagenDead_FlipsEveryExpectedSessionToMonitorDown(t *testing.T) {
	cache := NewStateCache()
	for _, p := range []string{"proj-a", "proj-b"} {
		cache.AddProject(p)
		cache.SetMacCwd(p, "/"+p)
		cache.SetVMState(p, VMRunning)
		cache.SetMutagenExpectedLabels(p, []string{"config-sync", "code"})
		cache.SetMutagenSessionHealth(p, "config-sync", MutagenSessionHealth{State: wire.MutagenOK})
		cache.SetMutagenSessionHealth(p, "code", MutagenSessionHealth{State: wire.MutagenOK})
	}

	markRunningProjectsMutagenDead(cache, "monitor-down")

	for _, p := range []string{"proj-a", "proj-b"} {
		row, ok := cache.ProjectRow(p)
		require.True(t, ok)
		require.NotNil(t, row.MutagenHealth, "project %s MutagenHealth lost", p)
		for _, label := range []string{"config-sync", "code"} {
			got := row.MutagenHealth.Sessions[label]
			assert.Equal(t, wire.MutagenDead, got.State, "project=%s label=%s", p, label)
			assert.Equal(t, "monitor-down", got.Reason, "project=%s label=%s", p, label)
		}
	}
}

// TestMarkRunningProjectsMutagenDead_SkipsStoppedProjects pins that a
// stopped/absent project is NOT flipped to MutagenDead when the
// monitor subprocess exits: a stopped project has no sync sessions to
// report dead about, and `devm stop myapp` should not make `myapp`
// show mutagen_health: dead the next time some OTHER project's
// monitor hiccups.
func TestMarkRunningProjectsMutagenDead_SkipsStoppedProjects(t *testing.T) {
	cache := NewStateCache()

	cache.AddProject("running-proj")
	cache.SetMacCwd("running-proj", "/r")
	cache.SetVMState("running-proj", VMRunning)
	cache.SetMutagenExpectedLabels("running-proj", []string{"repo"})
	cache.SetMutagenSessionHealth("running-proj", "repo", MutagenSessionHealth{State: wire.MutagenOK})

	cache.AddProject("stopped-proj")
	cache.SetMacCwd("stopped-proj", "/s")
	cache.SetVMState("stopped-proj", VMStopped)
	cache.SetMutagenExpectedLabels("stopped-proj", []string{"repo"})
	cache.SetMutagenSessionHealth("stopped-proj", "repo", MutagenSessionHealth{State: wire.MutagenOK})

	cache.AddProject("absent-proj")
	cache.SetMacCwd("absent-proj", "/a")
	cache.SetVMState("absent-proj", VMAbsent)
	cache.SetMutagenExpectedLabels("absent-proj", []string{"repo"})
	cache.SetMutagenSessionHealth("absent-proj", "repo", MutagenSessionHealth{State: wire.MutagenOK})

	markRunningProjectsMutagenDead(cache, "monitor-down")

	running, _ := cache.ProjectRow("running-proj")
	assert.Equal(t, wire.MutagenDead, running.MutagenHealth.Aggregate(),
		"running project must flip to dead when the monitor exits")

	stopped, _ := cache.ProjectRow("stopped-proj")
	assert.Equal(t, wire.MutagenOK, stopped.MutagenHealth.Aggregate(),
		"stopped project must NOT flip to dead — no sessions to report dead about")

	absent, _ := cache.ProjectRow("absent-proj")
	assert.Equal(t, wire.MutagenOK, absent.MutagenHealth.Aggregate(),
		"absent project must NOT flip to dead — no sessions to report dead about")
}

// TestSubscribeMutagenMonitorFromReader_ConflictsReadAsDegraded drives
// one tick with a healthy status but a non-zero Conflicts count all
// the way from the raw template bytes to the cache and asserts the
// resulting session row is Degraded with reason "conflicts" and the
// count carried forward. Covers the template-parser-mapper chain
// end-to-end, not just sessionHealthFromObservation in isolation.
func TestSubscribeMutagenMonitorFromReader_ConflictsReadAsDegraded(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("proj")
	cache.SetMacCwd("proj", "/p")

	body := "proj|code|devm-proj|Watching|2\n" + mutagenMonitorTickMarker + "\n"
	r := strings.NewReader(body)

	done := make(chan struct{})
	go func() {
		subscribeMutagenMonitorFromReader(context.Background(), r, cache)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscribeMutagenMonitorFromReader did not return")
	}

	row, _ := cache.ProjectRow("proj")
	require.NotNil(t, row.MutagenHealth)
	s := row.MutagenHealth.Sessions["code"]
	assert.Equal(t, wire.MutagenDegraded, s.State)
	assert.Equal(t, "conflicts", s.Reason)
	assert.Equal(t, 2, s.Conflicts)
}

// TestSubscribeMutagenMonitorFromReader_FailedStatusPrecedenceOverLaterConflicts
// pins the decision-tree precedence end-to-end: a session seen as
// "Watching|0" then later "HaltedOnRootDeletion|5" must settle on
// {Dead, HaltedOnRootDeletion, Conflicts:0} — the denylist rung wins
// over the conflicts rung, and the conflict count is dropped once the
// session is Dead. Catches a decision-tree reorder that would surface
// the session as Degraded with reason "conflicts" (or carry a stale
// Conflicts count through the Dead write).
func TestSubscribeMutagenMonitorFromReader_FailedStatusPrecedenceOverLaterConflicts(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("proj")
	cache.SetMacCwd("proj", "/p")

	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		subscribeMutagenMonitorFromReader(context.Background(), reader, cache)
		close(done)
	}()

	writeMutagenMonitorTick(t, writer, "proj|code|devm-proj|Watching|0")
	require.Eventually(t, func() bool {
		row, _ := cache.ProjectRow("proj")
		return row.MutagenHealth != nil && row.MutagenHealth.Sessions["code"].State == wire.MutagenOK
	}, 2*time.Second, 10*time.Millisecond)

	writeMutagenMonitorTick(t, writer, "proj|code|devm-proj|HaltedOnRootDeletion|5")
	require.Eventually(t, func() bool {
		row, _ := cache.ProjectRow("proj")
		return row.MutagenHealth.Sessions["code"].State == wire.MutagenDead
	}, 2*time.Second, 10*time.Millisecond)

	row, _ := cache.ProjectRow("proj")
	s := row.MutagenHealth.Sessions["code"]
	assert.Equal(t, wire.MutagenDead, s.State)
	assert.Equal(t, "HaltedOnRootDeletion", s.Reason)
	assert.Equal(t, 0, s.Conflicts, "conflicts count must be dropped once the session is Dead")

	require.NoError(t, writer.Close())
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscribeMutagenMonitorFromReader did not return after writer close")
	}
}

// clearMonitorParseFailureDedup resets the package-level dedup map so
// a test sees a clean baseline regardless of what other tests in this
// package wrote. The daemonlog.Errorf wired behind logMonitorParseFailureOnce
// only fires on first observation per prefix, and both sync.Map
// population and the Errorf call are gated by the same LoadOrStore,
// so clearing before and after keeps tests independent.
func clearMonitorParseFailureDedup() {
	loggedMonitorParseFailures.Range(func(k, _ any) bool {
		loggedMonitorParseFailures.Delete(k)
		return true
	})
}

// TestLogMonitorParseFailureOnce_DedupesByPrefix pins the log-once
// dedup for unparseable monitor lines: the helper swallows every
// repeat of the same raw-line prefix (first 40 chars) after the first
// observation, so a template drift that keeps emitting the same shape
// does not fill the daemon's err log. Two distinct shapes each log
// once; a third repeat of either is silent. Asserts on the sync.Map
// (not stderr) because daemonlog.Errorf binds its writer to os.Stderr
// at package init and does not observe in-test reassignment — see
// TestSubscribeMutagenMonitorFromReader_ParseFailureWiring for the
// end-to-end subscriber-to-helper wiring assertion that complements
// this unit-level check.
func TestLogMonitorParseFailureOnce_DedupesByPrefix(t *testing.T) {
	clearMonitorParseFailureDedup()
	t.Cleanup(clearMonitorParseFailureDedup)

	shapeA := "proj-a|code|devm-proj-a|SomeStatus|not-a-number-aaaaaaaaaaaaaaaaaaaaa"
	shapeB := "proj-b|code|devm-proj-b|SomeStatus|also-not-a-number-bbbbbbbbbbbbbbb"

	// First observation of each shape → stored.
	logMonitorParseFailureOnce(context.Background(), shapeA)
	logMonitorParseFailureOnce(context.Background(), shapeB)
	// Repeats → no-op (dedup).
	logMonitorParseFailureOnce(context.Background(), shapeA)
	logMonitorParseFailureOnce(context.Background(), shapeB)
	logMonitorParseFailureOnce(context.Background(), shapeA)

	count := 0
	loggedMonitorParseFailures.Range(func(k, _ any) bool {
		count++
		return true
	})
	assert.Equal(t, 2, count, "expected exactly one dedup entry per distinct raw-line prefix")

	// Dedup is by the raw line's first 40 chars: two lines that share
	// the first 40 chars but diverge after must share one dedup entry.
	sharedPrefix := "proj-shared|c|h|SomeStatus|zzzzzzzzzzzzzzz" // 42 chars → first 40 chars identical between the two
	require.Len(t, sharedPrefix, 42)
	logMonitorParseFailureOnce(context.Background(), sharedPrefix+"-one")
	logMonitorParseFailureOnce(context.Background(), sharedPrefix+"-two")

	count = 0
	loggedMonitorParseFailures.Range(func(k, _ any) bool {
		count++
		return true
	})
	assert.Equal(t, 3, count, "shared-prefix lines must collapse to one dedup entry")
}

// TestSubscribeMutagenMonitorFromReader_ParseFailureWiring pins the
// subscriber-to-helper wiring: a malformed session line fed through
// the real reader loop must route through parseMutagenMonitorLine's
// !ok branch into logMonitorParseFailureOnce, which populates the
// dedup map. Deleting the helper call from subscribeMutagenMonitorFromReader
// or the daemonlog.Errorf call from logMonitorParseFailureOnce
// (both sides of the wiring this task is adding) must make this test
// fail, so it covers the branch the pure dedup unit test cannot.
//
// Asserts on the dedup map rather than stderr: daemonlog.Errorf's
// writer binds to os.Stderr at package init, so in-test os.Stderr
// reassignment does not reach it — the map-population check is what's
// observable from inside the test. The LoadOrStore in
// logMonitorParseFailureOnce gates both the map write AND the
// Errorf call, so a populated map is proof the Errorf branch ran.
func TestSubscribeMutagenMonitorFromReader_ParseFailureWiring(t *testing.T) {
	clearMonitorParseFailureDedup()
	t.Cleanup(clearMonitorParseFailureDedup)

	const malformed = "proj|code|devm-proj|Watching|not-a-number"
	// Confirm this really is a parse failure — guards against a
	// future parser widening that would silently defang this test.
	_, ok := parseMutagenMonitorLine(malformed)
	require.False(t, ok, "test fixture must itself be a parse failure")

	cache := NewStateCache()

	body := malformed + "\n" + mutagenMonitorTickMarker + "\n"
	done := make(chan struct{})
	go func() {
		subscribeMutagenMonitorFromReader(context.Background(), strings.NewReader(body), cache)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscribeMutagenMonitorFromReader did not return")
	}

	// The subscriber hit the !ok branch, called the helper, and the
	// helper populated the dedup map with the raw line's first-40
	// prefix. A missing wiring on either side leaves the map empty.
	key := malformed
	if len(key) > 40 {
		key = key[:40]
	}
	_, found := loggedMonitorParseFailures.Load(key)
	assert.True(t, found, "subscribeMutagenMonitorFromReader must route malformed lines through logMonitorParseFailureOnce")
}

// ---------- applyMutagenMonitorMissingPass ----------

// TestApplyMutagenMonitorTick_MissingExpectedSessionFlipsDead pins the
// core of the missing-pass: a project whose ExpectedSessionLabels names
// two labels but whose tick observes only one must flip the unobserved
// label to {Dead, "missing"} end-to-end through the subscriber. The
// observed label is written through the normal per-session path; the
// missing one is the test target.
func TestApplyMutagenMonitorTick_MissingExpectedSessionFlipsDead(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("proj")
	cache.SetMacCwd("proj", "/p")
	cache.SetMutagenExpectedLabels("proj", []string{"config-sync", "code"})

	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		subscribeMutagenMonitorFromReader(context.Background(), reader, cache)
		close(done)
	}()

	writeMutagenMonitorTick(t, writer, "proj|config-sync|devm-proj|Watching|0")

	require.Eventually(t, func() bool {
		row, _ := cache.ProjectRow("proj")
		if row.MutagenHealth == nil {
			return false
		}
		code, ok := row.MutagenHealth.Sessions["code"]
		return ok && code.State == wire.MutagenDead && code.Reason == "missing"
	}, 2*time.Second, 10*time.Millisecond)

	row, _ := cache.ProjectRow("proj")
	code := row.MutagenHealth.Sessions["code"]
	assert.Equal(t, wire.MutagenDead, code.State)
	assert.Equal(t, "missing", code.Reason)
	assert.Equal(t, 0, code.Conflicts)

	cs := row.MutagenHealth.Sessions["config-sync"]
	assert.Equal(t, wire.MutagenOK, cs.State, "observed session must stay ok, not get swept by missing-pass")

	require.NoError(t, writer.Close())
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscribeMutagenMonitorFromReader did not return after writer close")
	}
}

// TestApplyMutagenMonitorTick_ReappearingSessionRestoresOK pins the
// watchdog-recovery path: a label marked {Dead, "missing"} on an
// earlier tick that reappears in a later tick must be restored to its
// observed health by the normal per-session diff path. Proves the
// missing-pass doesn't prevent recovery — the tick-local diff map
// never saw the session before, so reappearance registers as a
// transition and overwrites the missing marker.
func TestApplyMutagenMonitorTick_ReappearingSessionRestoresOK(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("proj")
	cache.SetMacCwd("proj", "/p")
	cache.SetMutagenExpectedLabels("proj", []string{"config-sync", "code"})

	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		subscribeMutagenMonitorFromReader(context.Background(), reader, cache)
		close(done)
	}()

	// Tick 1: only config-sync observed; code gets missing-marked.
	writeMutagenMonitorTick(t, writer, "proj|config-sync|devm-proj|Watching|0")
	require.Eventually(t, func() bool {
		row, _ := cache.ProjectRow("proj")
		return row.MutagenHealth != nil &&
			row.MutagenHealth.Sessions["code"].State == wire.MutagenDead &&
			row.MutagenHealth.Sessions["code"].Reason == "missing"
	}, 2*time.Second, 10*time.Millisecond)

	// Tick 2: code reappears healthy.
	writeMutagenMonitorTick(t, writer,
		"proj|config-sync|devm-proj|Watching|0",
		"proj|code|devm-proj|Watching|0",
	)
	require.Eventually(t, func() bool {
		row, _ := cache.ProjectRow("proj")
		return row.MutagenHealth.Sessions["code"].State == wire.MutagenOK
	}, 2*time.Second, 10*time.Millisecond)

	row, _ := cache.ProjectRow("proj")
	code := row.MutagenHealth.Sessions["code"]
	assert.Equal(t, wire.MutagenOK, code.State)
	assert.Equal(t, "", code.Reason)

	require.NoError(t, writer.Close())
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscribeMutagenMonitorFromReader did not return after writer close")
	}
}

// TestApplyMutagenMonitorTick_NilExpectedLabels_SkipsMissingPass pins
// that a project whose ExpectedSessionLabels is nil — never seeded,
// i.e. still starting or never adopted — is skipped entirely by the
// missing-pass. Even if a tick observes zero sessions for it, its
// MutagenHealth must stay nil rather than be materialized as a row of
// dead sessions out of thin air.
func TestApplyMutagenMonitorTick_NilExpectedLabels_SkipsMissingPass(t *testing.T) {
	cache := NewStateCache()
	cache.SetMacCwd("proj", "/p")
	// Intentionally no SetMutagenExpectedLabels call — ExpectedSessionLabels stays nil.

	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		subscribeMutagenMonitorFromReader(context.Background(), reader, cache)
		close(done)
	}()

	// Tick with zero session lines — tick arrives, missing-pass runs,
	// but the project with nil expected labels is skipped.
	writeMutagenMonitorTick(t, writer)

	// Pump a second tick after a brief wait to prove the first tick was
	// processed: if the subscriber were going to materialize a row for
	// this project it would have by now.
	writeMutagenMonitorTick(t, writer)

	require.NoError(t, writer.Close())
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscribeMutagenMonitorFromReader did not return after writer close")
	}

	row, _ := cache.ProjectRow("proj")
	assert.Nil(t, row.MutagenHealth, "nil ExpectedSessionLabels must leave MutagenHealth untouched")
	assert.Nil(t, row.ExpectedSessionLabels)
}

// TestApplyMutagenMonitorTick_EmptyExpectedLabels_SkipsMissingPass pins
// the zero-mutagen-sessions case: a project whose devm.yaml declares no
// repos and no volumes has a populated-but-empty expected-labels slice.
// The missing-pass loop iterates zero times, nothing is marked, and
// MutagenHealth stays nil — a project with no mutagen sessions must
// never surface as dead.
func TestApplyMutagenMonitorTick_EmptyExpectedLabels_SkipsMissingPass(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("proj")
	cache.SetMacCwd("proj", "/p")
	cache.SetMutagenExpectedLabels("proj", []string{})

	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		subscribeMutagenMonitorFromReader(context.Background(), reader, cache)
		close(done)
	}()

	writeMutagenMonitorTick(t, writer)
	writeMutagenMonitorTick(t, writer)

	require.NoError(t, writer.Close())
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscribeMutagenMonitorFromReader did not return after writer close")
	}

	row, _ := cache.ProjectRow("proj")
	assert.Nil(t, row.MutagenHealth, "populated-but-empty expected labels must leave MutagenHealth nil")
	assert.NotNil(t, row.ExpectedSessionLabels, "empty slice must still be distinguishable from nil")
	assert.Len(t, row.ExpectedSessionLabels, 0)
}

// TestApplyMutagenMonitorTick_ConfigSyncExpectedByDefault pins that a
// project with only config-sync in its expected labels (no repos or
// volumes) whose tick observes nothing flips config-sync to
// {Dead, "missing"}. Config-sync is always expected on every
// project — it's not a legitimately-absent session like a repo that
// devm.yaml never declared.
func TestApplyMutagenMonitorTick_ConfigSyncExpectedByDefault(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("proj")
	cache.SetMacCwd("proj", "/p")
	cache.SetMutagenExpectedLabels("proj", []string{"config-sync"})

	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		subscribeMutagenMonitorFromReader(context.Background(), reader, cache)
		close(done)
	}()

	writeMutagenMonitorTick(t, writer)

	require.Eventually(t, func() bool {
		row, _ := cache.ProjectRow("proj")
		return row.MutagenHealth != nil &&
			row.MutagenHealth.Sessions["config-sync"].State == wire.MutagenDead &&
			row.MutagenHealth.Sessions["config-sync"].Reason == "missing"
	}, 2*time.Second, 10*time.Millisecond)

	require.NoError(t, writer.Close())
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscribeMutagenMonitorFromReader did not return after writer close")
	}
}

// TestApplyMutagenMonitorTick_CollidingProjectNames_ResolveCorrectly
// pins attribution by label: foo and foo-bar, where foo's session for
// its "bar-baz" volume is named devm-foo-bar-baz, exactly as foo-bar's
// session for "baz" is. Each session's health goes to the project and
// entity its labels name, so neither project gets the other's health
// or a spurious missing-mark on its own label.
func TestApplyMutagenMonitorTick_CollidingProjectNames_ResolveCorrectly(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("foo")
	cache.AddProject("foo-bar")
	cache.SetMacCwd("foo", "/foo")
	cache.SetMacCwd("foo-bar", "/foo-bar")
	cache.SetMutagenExpectedLabels("foo", []string{"code"})
	cache.SetMutagenExpectedLabels("foo-bar", []string{"baz"})

	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		subscribeMutagenMonitorFromReader(context.Background(), reader, cache)
		close(done)
	}()

	writeMutagenMonitorTick(t, writer,
		"foo|code|devm-foo|Watching|0",
		"foo|bar-baz|devm-foo|Disconnected|0",
		"foo-bar|baz|devm-foo-bar|Watching|0",
	)

	require.Eventually(t, func() bool {
		fooRow, _ := cache.ProjectRow("foo")
		fooBarRow, _ := cache.ProjectRow("foo-bar")
		return fooRow.MutagenHealth != nil && fooBarRow.MutagenHealth != nil &&
			fooRow.MutagenHealth.Sessions["code"].State == wire.MutagenOK &&
			fooBarRow.MutagenHealth.Sessions["baz"].State == wire.MutagenOK
	}, 2*time.Second, 10*time.Millisecond)

	// Flush a second tick with the same observations to prove the
	// missing-pass ran at least twice without wrongly marking either
	// project's own label as missing — a buggy resolver that bucketed
	// "devm-foo-bar-baz" under "foo" would leave foo's "code" marked
	// missing (foo's own code line was observed but under the wrong
	// project bucket).
	writeMutagenMonitorTick(t, writer,
		"foo|code|devm-foo|Watching|0",
		"foo|bar-baz|devm-foo|Disconnected|0",
		"foo-bar|baz|devm-foo-bar|Watching|0",
	)

	require.NoError(t, writer.Close())
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscribeMutagenMonitorFromReader did not return after writer close")
	}

	fooRow, _ := cache.ProjectRow("foo")
	assert.Equal(t, wire.MutagenOK, fooRow.MutagenHealth.Sessions["code"].State, "foo's own code session must not be missing-marked")
	assert.Equal(t, "", fooRow.MutagenHealth.Sessions["code"].Reason)

	assert.Equal(t, wire.MutagenDead, fooRow.MutagenHealth.Sessions["bar-baz"].State, "foo's bar-baz session is foo's")

	fooBarRow, _ := cache.ProjectRow("foo-bar")
	assert.Equal(t, wire.MutagenOK, fooBarRow.MutagenHealth.Sessions["baz"].State, "foo-bar's own baz session must not be missing-marked")
	assert.Equal(t, "", fooBarRow.MutagenHealth.Sessions["baz"].Reason)
	assert.NotContains(t, fooBarRow.MutagenHealth.Sessions, "bar-baz")
}

// TestApplyMutagenMonitorTick_SteadyStateMissingDedupesLog pins that a
// label which remains missing across consecutive ticks emits exactly
// one transition log line, not one per tick. Protects the
// prev={Dead,"missing"} short-circuit — removing it would log on every
// tick and flood the operator log for any legitimately-absent session.
func TestApplyMutagenMonitorTick_SteadyStateMissingDedupesLog(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("proj")
	cache.SetMacCwd("proj", "/p")
	cache.SetMutagenExpectedLabels("proj", []string{"code"})

	logBuf := captureLog(t)

	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		subscribeMutagenMonitorFromReader(context.Background(), reader, cache)
		close(done)
	}()

	// Tick 1: code is missing — must log ok->dead reason=missing.
	writeMutagenMonitorTick(t, writer)
	require.Eventually(t, func() bool {
		row, _ := cache.ProjectRow("proj")
		return row.MutagenHealth != nil &&
			row.MutagenHealth.Sessions["code"].State == wire.MutagenDead &&
			row.MutagenHealth.Sessions["code"].Reason == "missing"
	}, 2*time.Second, 10*time.Millisecond)

	// Tick 2: code still missing — must NOT log. If the short-circuit
	// is removed, this tick re-fires the Printf and the count below
	// jumps from 1 to 2.
	writeMutagenMonitorTick(t, writer)

	// Pump a third tick to force the subscriber to actually process
	// tick 2's marker (the scanner is line-buffered; without another
	// write the test could race ahead of tick 2's apply).
	writeMutagenMonitorTick(t, writer)
	require.Eventually(t, func() bool {
		// Confirm at least three ticks worth of pipe progress by
		// re-reading the state: steady-state dead+missing persists.
		row, _ := cache.ProjectRow("proj")
		return row.MutagenHealth.Sessions["code"].State == wire.MutagenDead
	}, 2*time.Second, 10*time.Millisecond)

	require.NoError(t, writer.Close())
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscribeMutagenMonitorFromReader did not return after writer close")
	}

	out := logBuf.String()
	assert.Equal(t, 1, strings.Count(out, "mutagen: project=proj session=code state="),
		"expected exactly one transition log line across three ticks of steady-state missing; got: %q", out)
}

// TestSubscribeMutagenMonitorFromReader_TransitionLogged pins the
// tick-diff transition logging in both directions: ok→degraded emits
// one line naming the new reason, degraded→ok emits one line with an
// empty reason, and the ok→ok steady state is silent. Covers a
// swapped prev/new in the log formatter — if the arguments were
// reversed, the degraded→ok tick would print "ok->degraded" and this
// test would fail.
func TestSubscribeMutagenMonitorFromReader_TransitionLogged(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("proj")
	cache.SetMacCwd("proj", "/p")

	logBuf := captureLog(t)

	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		subscribeMutagenMonitorFromReader(context.Background(), reader, cache)
		close(done)
	}()

	// Tick 1: healthy — must NOT log (default prev-state is ok, new
	// state is ok).
	writeMutagenMonitorTick(t, writer, "proj|code|devm-proj|Watching|0")
	require.Eventually(t, func() bool {
		row, _ := cache.ProjectRow("proj")
		return row.MutagenHealth != nil && row.MutagenHealth.Sessions["code"].State == wire.MutagenOK
	}, 2*time.Second, 10*time.Millisecond)

	// Tick 2: ok → degraded (conflicts) — must log.
	writeMutagenMonitorTick(t, writer, "proj|code|devm-proj|Watching|3")
	require.Eventually(t, func() bool {
		row, _ := cache.ProjectRow("proj")
		return row.MutagenHealth.Sessions["code"].State == wire.MutagenDegraded
	}, 2*time.Second, 10*time.Millisecond)

	// Tick 3: degraded → ok (conflicts cleared) — must log with empty
	// reason. Pins the prev/new wiring in the reverse direction.
	writeMutagenMonitorTick(t, writer, "proj|code|devm-proj|Watching|0")
	require.Eventually(t, func() bool {
		row, _ := cache.ProjectRow("proj")
		return row.MutagenHealth.Sessions["code"].State == wire.MutagenOK
	}, 2*time.Second, 10*time.Millisecond)

	require.NoError(t, writer.Close())
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscribeMutagenMonitorFromReader did not return after writer close")
	}

	out := logBuf.String()
	assert.Contains(t, out, "mutagen: project=proj session=code state=ok->degraded reason=conflicts",
		"expected ok->degraded transition log line; got: %q", out)
	assert.Contains(t, out, "mutagen: project=proj session=code state=degraded->ok reason=",
		"expected degraded->ok transition log line; got: %q", out)
	assert.Equal(t, 2, strings.Count(out, "mutagen: project=proj session=code state="),
		"expected exactly two transition log lines (ok->ok tick 1 must be silent); got: %q", out)
}

// A project whose expected sessions are missing while sessions with no
// labels sync with its guest is one that was running when devm was
// upgraded: its sessions are reported as unlabeled, to be relabelled by
// a restart, not as missing.
func TestApplyMutagenMonitorTick_UnlabeledSessionsAreReportedAsSuch(t *testing.T) {
	cache := NewStateCache()
	cache.AddProject("proj")
	cache.SetMacCwd("proj", "/p")
	cache.SetMutagenExpectedLabels("proj", []string{"config-sync", "code"})
	cache.AddProject("other")
	cache.SetMacCwd("other", "/o")
	cache.SetMutagenExpectedLabels("other", []string{"code"})

	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		subscribeMutagenMonitorFromReader(context.Background(), reader, cache)
		close(done)
	}()
	writeMutagenMonitorTick(t, writer, "||devm-proj|Watching|0", "||devm-proj|Watching|0")
	require.NoError(t, writer.Close())
	<-done

	row, _ := cache.ProjectRow("proj")
	for _, label := range []string{"config-sync", "code"} {
		assert.Equal(t, MutagenSessionHealth{State: wire.MutagenDegraded, Reason: wire.MutagenReasonUnlabeled}, row.MutagenHealth.Sessions[label], label)
	}
	assert.Equal(t, "run `devm stop && devm start` to relabel its sessions", row.MutagenHealth.Hint("proj"))
	other, _ := cache.ProjectRow("other")
	assert.Equal(t, MutagenSessionHealth{State: wire.MutagenDead, Reason: "missing"}, other.MutagenHealth.Sessions["code"], "a project with no unlabeled session is missing")
}

// mutagen ends every templated tick with an empty line after the marker
// (it appends "\n" to a command-line template): that line is expected
// and never logged as unparseable. An empty line anywhere else still is.
func TestSubscribeMutagenMonitorFromReader_BlankLineAfterTheMarkerIsExpected(t *testing.T) {
	clearMonitorParseFailureDedup()
	t.Cleanup(clearMonitorParseFailureDedup)

	run := func(body string) {
		done := make(chan struct{})
		go func() {
			subscribeMutagenMonitorFromReader(context.Background(), strings.NewReader(body), NewStateCache())
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("subscribeMutagenMonitorFromReader did not return")
		}
	}

	line := "proj|code|devm-proj|Watching|0"
	run(line + "\n" + mutagenMonitorTickMarker + "\n\n" + line + "\n" + mutagenMonitorTickMarker + "\n\n")
	_, found := loggedMonitorParseFailures.Load("")
	assert.False(t, found, "the empty line mutagen ends each tick with is not a parse failure")

	run(line + "\n\n" + mutagenMonitorTickMarker + "\n")
	_, found = loggedMonitorParseFailures.Load("")
	assert.True(t, found, "an empty line inside a tick is still reported")
}

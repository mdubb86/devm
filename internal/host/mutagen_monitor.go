package host

import (
	"bufio"
	"context"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/guesthost"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/wire"
)

// mutagenMonitorTickMarker is a literal line emitted once per redraw
// ("tick") of the monitor template. text/template renders the whole
// template string fresh on every redraw, so a line placed after the
// {{range}} block is guaranteed to appear exactly once per tick,
// following that tick's session lines and preceding the next tick's —
// an unambiguous boundary the subscriber can split on without relying
// on any undocumented mutagen framing (the spike found no reliable
// blank-line separator between ticks; see task-2-report.md finding 5).
const mutagenMonitorTickMarker = "===devm-tick==="

// mutagenMonitorTemplate is the --template argument for `mutagen sync
// monitor`. Verified against the mutagen 0.18.1 binary embedded at
// internal/mutagen/embed/mutagen.gz: `sync monitor --help` confirms
// `--template` is a real flag and `--long-format` is not (only
// `-l`/`--long`, whose spinner mode redraws via bare `\r` with no
// `\n` at all — not bufio.Scanner-compatible; see task-2-report.md
// finding 1-2). `.Labels`, `.Status`, `.SessionState` and `.Conflicts`
// are real fields on the per-session template context, sourced from
// the same mutagen 0.18.1 session type that this package's own
// internal/mutagen/cli.go drives via `sync list --template "{{json .}}"`.
//
// The guard MUST be on `.SessionState`, not `.Conflicts`. `.Conflicts`
// is a slice field promoted through an embedded `*SessionState`
// pointer; on a session that hasn't connected yet (observed on
// `Disconnected`; almost certainly also pre-handshake
// `ConnectingAlpha`), `.SessionState` is nil and any reference to a
// promoted field blows up the template engine with:
//
//	template: :1:38: executing "" at <.Conflicts>:
//	  reflect: indirection through nil pointer to embedded struct
//	  field SessionState
//
// That aborts the monitor subprocess mid-tick — not a stderr noise
// problem but a subprocess exit. Guarding on `.SessionState` means
// the `len .Conflicts` branch is only evaluated when the pointer is
// non-nil, and the `0` branch produces a numeric third field
// otherwise. The parser additionally tolerates an empty third field
// (reads as 0) as belt-and-suspenders against a future upstream
// render regression.
//
// Each line leads with the session's project and entity labels, so a
// session is attributed by its labels, never by its name, then its
// guest host. A session without labels (`index` on a missing key
// yields "") renders empty label fields; one whose guest is a devm
// project's was made by an older devm, and tells the missing pass that
// project's sessions are unlabeled rather than missing.
//
// Ending every line in a literal "\n" keeps every redraw newline-
// terminated, unlike -l/--long's spinner.
var mutagenMonitorTemplate = "{{range .}}" +
	`{{index .Labels "` + mutagen.ProjectLabel + `"}}|{{index .Labels "` + mutagen.EntityLabel + `"}}|{{.Beta.Host}}|` +
	"{{.Status}}|{{if .SessionState}}{{len .Conflicts}}{{else}}0{{end}}\n{{end}}" + mutagenMonitorTickMarker + "\n"

// mutagenMonitorReconnectBackoff{Initial,Max} bound the exponential
// backoff subscribeMutagenMonitor uses between reconnect attempts. A
// transient daemon restart (mutagen watchdog respawns within one
// daemon.StateWatchdogInterval tick) recovers on the first or second retry at the initial delay;
// a persistent outage (mutagen unavailable for minutes) stops filling
// the stderr log with per-5s retry lines and settles into a per-60s
// cadence. Values chosen so the fastest reconnect still gives the
// mutagen watchdog check one tick to repair the daemon before this
// actor tries again.
var (
	mutagenMonitorReconnectBackoffInitial = 5 * time.Second
	mutagenMonitorReconnectBackoffMax     = 60 * time.Second
)

// subscribeMutagenMonitor runs `mutagen sync monitor --template
// mutagenMonitorTemplate` and reflects every session's health into
// cache.ProjectRow.MutagenHealth as transitions are observed — within
// the monitor's own redraw cadence (~1-1.5s at rest, faster on a real
// transition per task-2-report.md finding 4), not the watchdog's
// daemon.StateWatchdogInterval tick. Blocks until ctx is cancelled.
//
// The subprocess runs with NewMutagenCLI's command env, so it monitors
// cfg's daemon and, with mutagen's autostart disabled, fails rather than
// starts a daemon when none answers. This actor uses exec.Command
// directly rather than a mutagen.CLI because it needs StdoutPipe and
// CommandContext.
//
// On the monitor process exiting — the mutagen daemon crashed, or was
// never reachable — this loops and reconnects with an exponential
// backoff (mutagenMonitorReconnectBackoff{Initial,Max}). It does not
// itself repair the
// daemon: that's the mutagen watchdog check's job
// (watchdog_check_mutagen.go); this actor only resumes watching once
// the daemon is back.
func subscribeMutagenMonitor(ctx context.Context, mutagenBin string, cfg identity.Config, cache *StateCache) {
	env := NewMutagenCLI(cfg, mutagenBin, nil).Env()
	backoff := mutagenMonitorReconnectBackoffInitial
	for ctx.Err() == nil {
		cmd := exec.CommandContext(ctx, mutagenBin, "sync", "monitor", "--template", mutagenMonitorTemplate)
		cmd.Env = env
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			daemonlog.Errorf(ctx, "host: mutagen monitor: stdout pipe: %v", err)
			markRunningProjectsMutagenDead(cache, "monitor-down")
			if !sleepOrDone(ctx, backoff) {
				return
			}
			backoff = nextMonitorBackoff(backoff)
			continue
		}
		if err := cmd.Start(); err != nil {
			daemonlog.Errorf(ctx, "host: mutagen monitor: start: %v", err)
			markRunningProjectsMutagenDead(cache, "monitor-down")
			if !sleepOrDone(ctx, backoff) {
				return
			}
			backoff = nextMonitorBackoff(backoff)
			continue
		}
		daemonlog.Infof(ctx, "mutagen monitor: subscribed (pid=%d)", cmd.Process.Pid)
		observedAnyTick := subscribeMutagenMonitorFromReader(ctx, stdout, cache)
		_ = cmd.Wait()
		// Reset the backoff ONLY when this iteration actually saw at
		// least one complete tick — a "started, exited before any
		// output, respawned" tight loop must keep escalating so the
		// operator log doesn't fill with per-5s retry lines forever.
		// A single tick is proof the mutagen daemon was reachable long
		// enough to serve real state, not just accept the connection.
		if observedAnyTick {
			backoff = mutagenMonitorReconnectBackoffInitial
		} else {
			backoff = nextMonitorBackoff(backoff)
		}
		daemonlog.Infof(ctx, "mutagen monitor: subprocess exited (observed ticks=%v), reconnecting after %s", observedAnyTick, backoff)
		// The monitor subprocess exited — whether because the mutagen
		// daemon it was watching died or because the reader hit EOF —
		// so nothing is observing session health until the next
		// iteration reconnects. Mark every known project dead now
		// rather than leaving the cache on its last-observed value
		// (typically "ok") until the watchdog's next tick.
		markRunningProjectsMutagenDead(cache, "monitor-down")
		if ctx.Err() != nil {
			return
		}
		if !sleepOrDone(ctx, backoff) {
			return
		}
		backoff = nextMonitorBackoff(backoff)
	}
}

// nextMonitorBackoff doubles current up to mutagenMonitorReconnectBackoffMax.
func nextMonitorBackoff(current time.Duration) time.Duration {
	next := current * 2
	if next > mutagenMonitorReconnectBackoffMax {
		return mutagenMonitorReconnectBackoffMax
	}
	return next
}

// markRunningProjectsMutagenDead flips every expected session of every
// RUNNING project to dead with reason. Called with "monitor-down"
// whenever the `mutagen sync monitor` subprocess is not running (failed
// to start, or exited), and by the watchdog with "daemon-down" when the
// mutagen daemon is gone, so the cache never reports stale "ok" health
// during an outage.
//
// Stopped/absent projects are skipped: they have no sync sessions
// mutagen could be observing, so reporting them dead would be a lie
// (`devm stop myapp` then a subscriber crash on some other project
// should not make `myapp` show mutagen_health: dead).
func markRunningProjectsMutagenDead(cache *StateCache, reason string) {
	for name, row := range cache.AllProjectRows() {
		if row.VMState != VMRunning {
			continue
		}
		cache.MarkProjectMutagenSessionsDead(name, reason)
	}
}

// sleepOrDone waits for d or ctx cancellation, whichever comes first.
// Returns false iff ctx was cancelled first.
func sleepOrDone(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// subscribeMutagenMonitorFromReader reads mutagenMonitorTemplate
// output from r one tick at a time and, for every session whose
// status changed since the previous tick, writes its derived
// MutagenHealth to cache under the project and entity its labels name.
//
// `mutagen sync monitor` run with no positional session filter
// re-emits EVERY session's line on every redraw, not just the one
// that changed (task-2-report.md finding 5) — so this cannot treat
// "a new line" as itself a transition event. Instead it accumulates
// each tick's full session->status table (delimited by
// mutagenMonitorTickMarker) and diffs it against the previous tick's
// table, writing only the sessions whose status actually differs —
// including a session seen for the first time, where the previous
// table has no entry for it at all.
//
// Returns cleanly on EOF (r closed) or ctx cancellation — never
// blocks past either. Return value is whether at least one complete
// tick was observed; the outer loop uses it to gate resetting the
// reconnect backoff — a subprocess that starts and dies before
// emitting anything must not clear the escalating backoff, or a
// crash-loop stays at the initial delay forever.
func subscribeMutagenMonitorFromReader(ctx context.Context, r io.Reader, cache *StateCache) bool {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20) // long session names, many sessions per tick

	previous := map[monitorKey]monitorObservation{}
	tick := map[monitorKey]monitorObservation{}
	unlabeled := map[string]bool{}
	observedTick := false
	afterMarker := false

	for sc.Scan() {
		if ctx.Err() != nil {
			return observedTick
		}
		line := sc.Text()
		if line == mutagenMonitorTickMarker {
			applyMutagenMonitorTick(ctx, cache, previous, tick)
			applyMutagenMonitorMissingPass(ctx, cache, groupObservedByProject(tick), unlabeled)
			previous = tick
			tick = map[monitorKey]monitorObservation{}
			unlabeled = map[string]bool{}
			observedTick = true
			afterMarker = true
			continue
		}
		// mutagen appends "\n" to a --template given on the command line
		// (cmd/mutagen/common/templating/flags.go), so every tick ends
		// with an empty line after the marker.
		if afterMarker && line == "" {
			afterMarker = false
			continue
		}
		afterMarker = false
		parsed, ok := parseMutagenMonitorLine(line)
		if !ok {
			logMonitorParseFailureOnce(ctx, line)
			continue
		}
		if parsed.project == "" {
			if p := guesthost.Project(parsed.host); p != "" && guesthost.For(p) == parsed.host {
				unlabeled[p] = true
			}
			continue
		}
		key := monitorKey{project: parsed.project, entity: parsed.entity}
		tick[key] = monitorObservation{status: parsed.status, conflicts: parsed.conflicts}
	}
	if err := sc.Err(); err != nil {
		daemonlog.Errorf(ctx, "host: mutagen monitor: read: %v", err)
	}
	return observedTick
}

// monitorKey is one session, by its project and entity labels.
type monitorKey struct {
	project, entity string
}

// monitorObservation is one session's (status, conflicts) pair as
// rendered by mutagenMonitorTemplate. Both fields together form the
// per-tick diff key: a session whose status is unchanged but whose
// conflict count moved from 0→N (or N→M) is a real transition the
// subscriber must re-evaluate through sessionHealthFromObservation,
// not a no-op.
type monitorObservation struct {
	status    string
	conflicts int
}

// applyMutagenMonitorTick writes cache.MutagenHealth for every session
// in tick whose observation differs from its value in previous. A
// session of a project with no cache row is skipped — this daemon
// instance doesn't (yet) have one for it, and the session resolves on
// a later tick once one exists.
//
// Every real state change (prev→new, as read from the cache
// immediately before this tick's write) is emitted to the daemon's
// stdout-logged lifecycle channel. Nothing is logged for ok→ok ticks —
// a per-session status that stays healthy across many ticks must not
// fill the log.
func applyMutagenMonitorTick(ctx context.Context, cache *StateCache, previous, tick map[monitorKey]monitorObservation) {
	for key, obs := range tick {
		if previous[key] == obs {
			continue
		}
		project, label := key.project, key.entity
		if _, ok := cache.ProjectRow(project); !ok {
			continue
		}
		// The unknown-status warning is logged once daemon-wide, so it
		// takes the monitor's context, not this session's project.
		newHealth := sessionHealthFromObservation(ctx, obs.status, obs.conflicts)
		prevState := currentSessionState(cache, project, label)
		if prevState != newHealth.State {
			daemonlog.Infof(daemonlog.WithProject(ctx, project), "mutagen: project=%s session=%s state=%s->%s reason=%s", project, label, prevState, newHealth.State, newHealth.Reason)
		}
		cache.SetMutagenSessionHealth(project, label, newHealth)
	}
}

// groupObservedByProject buckets a tick's observed entities by the
// project their labels name.
func groupObservedByProject(tick map[monitorKey]monitorObservation) map[string]map[string]struct{} {
	out := map[string]map[string]struct{}{}
	for key := range tick {
		bucket := out[key.project]
		if bucket == nil {
			bucket = map[string]struct{}{}
			out[key.project] = bucket
		}
		bucket[key.entity] = struct{}{}
	}
	return out
}

// applyMutagenMonitorMissingPass runs the per-project second pass after
// applyMutagenMonitorTick: for every project in the cache, any
// expected label with no session in this tick's observed set is written
// as {Dead, "missing"}, or, for a project in unlabeled (sessions with
// no labels sync with its guest: it was running when devm was upgraded,
// and a restart relabels them), as {Degraded, MutagenReasonUnlabeled}. Nil and empty
// ExpectedSessionLabels behave the same at this layer — both iterate
// zero labels and write nothing — so this pass needs no nil guard;
// the nil-versus-empty distinction that SetMutagenExpectedLabels keeps
// ("not yet populated" vs "populated with zero expected") is used by
// MarkProjectMutagenSessionsDead and other upstream consumers, not
// here.
//
// A reappearance in a later tick is handled by applyMutagenMonitorTick
// naturally: the previous-tick observation map does not contain the
// missing-marked session (it was never observed), so the new
// observation diffs as a transition and overwrites the missing marker
// with the session's real health.
func applyMutagenMonitorMissingPass(ctx context.Context, cache *StateCache, observedByProject map[string]map[string]struct{}, unlabeled map[string]bool) {
	for project, row := range cache.AllProjectRows() {
		ctx := daemonlog.WithProject(ctx, project)
		observed := observedByProject[project]
		for _, label := range row.ExpectedSessionLabels {
			if _, ok := observed[label]; ok {
				continue
			}
			if unlabeled[project] {
				health := MutagenSessionHealth{State: wire.MutagenDegraded, Reason: wire.MutagenReasonUnlabeled}
				if prev := currentSessionState(cache, project, label); prev != health.State {
					daemonlog.Infof(ctx, "mutagen: project=%s session=%s state=%s->%s reason=%s", project, label, prev, health.State, health.Reason)
				}
				cache.SetMutagenSessionHealth(project, label, health)
				continue
			}
			var prev MutagenSessionHealth
			if row.MutagenHealth != nil {
				prev = row.MutagenHealth.Sessions[label]
			}
			if prev.State == wire.MutagenDead && prev.Reason == "missing" {
				continue
			}
			prevState := prev.State
			if prevState == "" {
				prevState = wire.MutagenOK
			}
			daemonlog.Infof(ctx, "mutagen: project=%s session=%s state=%s->%s reason=%s", project, label, prevState, wire.MutagenDead, "missing")
			cache.MarkMutagenSessionMissing(project, label)
		}
	}
}

// currentSessionState reads the state a given (project, label) is
// recorded with in the cache right now, defaulting to MutagenOK when
// the project has no MutagenHealth yet or no entry for this label.
// Defaulting-to-OK means the first observation of a never-seen session
// transitions "ok → <new>" in the log — a brand-new degraded or dead
// still prints a transition line (which is what the operator wants),
// while a brand-new healthy session stays silent.
func currentSessionState(cache *StateCache, project, label string) wire.MutagenState {
	row, ok := cache.ProjectRow(project)
	if !ok || row.MutagenHealth == nil {
		return wire.MutagenOK
	}
	s, ok := row.MutagenHealth.Sessions[label]
	if !ok {
		return wire.MutagenOK
	}
	return s.State
}

// monitorLine is one session's line as mutagenMonitorTemplate renders
// it. project and entity are both empty for a session without devm's
// labels.
type monitorLine struct {
	project, entity, host, status string
	conflicts                     int
}

// parseMutagenMonitorLine splits one "project|entity|host|status|conflicts"
// line rendered by mutagenMonitorTemplate. Any line that doesn't match —
// including a stray blank line, the wrong field count, an empty status,
// only one of the two labels, or a non-numeric or negative conflicts
// token — is rejected rather than guessed at.
//
// An empty conflicts field is read as `conflicts=0` rather than
// rejected: upstream mutagen's `{{len .Conflicts}}` on a nil slice
// renders as empty string, and the template guards against that — but
// keeping the parser tolerant means a future template render regression
// (or a mutagen version that omits the field entirely) doesn't take
// down every session via sustained parse failure. "Field present but
// empty" is treated as "zero conflicts" because that's the only
// coherent interpretation for a count.
//
// The caller is responsible for logging sustained parse failures
// (log-once by raw-line prefix via logMonitorParseFailureOnce) so a
// lone malformed line doesn't flood the log but a mutagen template
// drift does surface loudly.
func parseMutagenMonitorLine(line string) (monitorLine, bool) {
	fields := strings.Split(line, "|")
	if len(fields) != 5 {
		return monitorLine{}, false
	}
	out := monitorLine{project: fields[0], entity: fields[1], host: fields[2], status: fields[3]}
	if out.status == "" || (out.project == "") != (out.entity == "") {
		return monitorLine{}, false
	}
	if fields[4] == "" {
		return out, true
	}
	n, err := strconv.Atoi(fields[4])
	if err != nil || n < 0 {
		return monitorLine{}, false
	}
	out.conflicts = n
	return out, true
}

// loggedMonitorParseFailures dedupes logMonitorParseFailureOnce by the
// raw line's first 40 chars, so a template drift that keeps emitting
// the same shape produces one stderr line total, not one per tick.
var loggedMonitorParseFailures sync.Map

// logMonitorParseFailureOnce emits a single daemonlog.Errorf the first
// time a given parse-failure shape (keyed by the raw line's first 40
// chars) is observed. Subsequent occurrences of the same shape are
// silent — the operator's signal is "the template drifted", not
// "there are N drifted lines". Full raw line is included in the log
// message so the shape is visible even if it's longer than 40 chars.
func logMonitorParseFailureOnce(ctx context.Context, line string) {
	key := line
	if len(key) > 40 {
		key = key[:40]
	}
	if _, seen := loggedMonitorParseFailures.LoadOrStore(key, true); !seen {
		daemonlog.Errorf(ctx, "host: mutagen monitor: unparseable monitor line (first occurrence); ignoring further occurrences of this shape: %q", line)
	}
}

// loggedUnknownStatuses dedupes the one-time warning in
// sessionHealthFromObservation by status value, so a status mutagen
// keeps emitting (across many sessions, or many ticks) produces one
// log line total, not one per occurrence.
var loggedUnknownStatuses sync.Map

// sessionHealthFromObservation maps one session's observation (status
// + conflicts count rendered by mutagenMonitorTemplate) to the cache's
// MutagenSessionHealth tri-state. First match wins:
//
//  1. A stopped status (mutagen.Status.Stopped: disconnected or halted)
//     → MutagenDead with the status string itself as Reason. Any
//     Conflicts count is dropped: "dead" already fully explains why sync
//     isn't progressing; naming a secondary "and also has conflicts"
//     cause would be noise.
//  2. conflicts > 0 → MutagenDegraded with reason "conflicts" and the
//     count carried forward so the hint formatter and callers can
//     surface it.
//  3. A status mutagen.ParseStatusName does not know → MutagenDegraded
//     with reason "unknown-status", plus a one-time Warnf (an
//     expected-but-noteworthy event, not a failure — see daemonlog's
//     Warnf doc). An unknown status is an operator-visible signal that
//     mutagen's Status table has drifted; surfacing it as Degraded
//     rather than failing open to healthy makes the drift visible in
//     the aggregate, not just in a single warn line.
//  4. Otherwise → MutagenOK.
func sessionHealthFromObservation(ctx context.Context, status string, conflicts int) MutagenSessionHealth {
	parsed, err := mutagen.ParseStatusName(status)
	known := err == nil
	if known && parsed.Stopped() {
		return MutagenSessionHealth{State: wire.MutagenDead, Reason: status}
	}
	if conflicts > 0 {
		return MutagenSessionHealth{State: wire.MutagenDegraded, Reason: "conflicts", Conflicts: conflicts}
	}
	if !known {
		if _, seen := loggedUnknownStatuses.LoadOrStore(status, true); !seen {
			daemonlog.Warnf(ctx, "host: mutagen monitor: unrecognized session status %q, treating as degraded — add it to mutagen.Status if this is a real state", status)
		}
		return MutagenSessionHealth{State: wire.MutagenDegraded, Reason: "unknown-status"}
	}
	return MutagenSessionHealth{State: wire.MutagenOK}
}

package orchestrator

import (
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/mutagen/syncname"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/termsafe"
	"github.com/mdubb86/devm/internal/wire"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// StatusResult is what `devm status` produces. HasProject is false
// when there's no devm.yaml in cwd, or when there is one but the daemon
// is not running or is out of sync with this CLI (ProjectSkipped says
// which) — in those cases only Daemon fields are populated, and the
// sandbox/routing/DNS sections are skipped entirely at format time.
// This lets `devm status` be a useful "is the daemon happy?" probe
// outside a project directory, or when the daemon cannot answer for
// the project.
type StatusResult struct {
	HasProject bool
	// ProjectSkipped is why a project whose devm.yaml is in cwd has no
	// sections, when HasProject is false for that reason (the daemon is
	// not running, or is out of sync); nil when there is no devm.yaml.
	ProjectSkipped *string
	Daemon         DaemonStatus
	Sandbox        string
	State          string // "running" | "stopped" | "absent" | "unknown"
	// StateError is why the VM's state is "unknown": the host could
	// not list the VMs.
	StateError *string
	Sessions   []Session
	// SessionsError is why a running VM's sessions are unknown: the
	// host could not list them.
	SessionsError *string
	Drift         []DriftItem
	Routing       client.RoutingStatus

	// TLD is the daemon identity's top-level domain ("test" for prod,
	// "e2e.test" for the e2e slot). Needed by formatRouting to
	// recognize the reserved files.<project>.<tld> filestash and
	// preview.<project>.<tld> routes (route.IsReservedFilesHostname,
	// route.IsReservedPreviewHostname) so they're filtered out of
	// the routes table the same way the `_devm.` prefix family is.
	TLD string

	// Egress is the project's current egress policy state (restricted
	// vs. passthrough). Asked for only when the VM is running; nil
	// otherwise, or when the daemon could not answer, which EgressError
	// then says. Rendered under the Routing section.
	Egress      *hostv1.EgressStatusResponse
	EgressError *string

	// DNSHealthy is true when the system resolver can reach the daemon's
	// DNS server for *.test names. DNSError describes the failure when
	// DNSHealthy is false. Both populated by RunStatus.
	DNSHealthy bool
	DNSError   string

	// CATrusted is true when devm's browser CA root is installed in
	// the System Keychain. False means HTTPS will produce browser
	// warnings (devm install fixes this).
	CATrusted bool

	// ProxyHealthy is true when, for every running project, the host's
	// probe of its devm serve through softnet and the operator's check
	// of its browser :80/:443 pair both pass. True vacuously when no
	// project is running. ProxyError names the unhealthy projects, or
	// reports the daemon as unreachable, when false.
	ProxyHealthy bool
	ProxyError   string

	// MutagenHealth is this project's structured mutagen-sync verdict,
	// sourced from ProjectRow.MutagenHealth via /status/all — the same
	// call ProxyHealthy aggregates from. Nil when the daemon has never
	// recorded a verdict for this project (no sync sessions, or
	// /status/all was unreachable).
	MutagenHealth *wire.MutagenStatusJSON

	// LastStart is this project's most recent start, from the same
	// /status/all row as MutagenHealth. Nil when none was recorded or
	// /status/all was unreachable.
	LastStart *wire.LastStart

	// ProxyHealth is the daemon's per-project iron-proxy verdict (from
	// /handshake): missing, stale, or ok. Nil when the daemon was
	// unreachable — the format layer omits the line entirely rather
	// than claiming a status it doesn't have.
	ProxyHealth *wire.ProxyHealth

	// ApproveState is the daemon's approve-gate verdict for the project
	// (its approve review): whether devm.yaml, devm.me.yaml, devm.sh,
	// devm.me.sh or the git origin have diverged from the last-approved
	// snapshot. Nil when the review failed (ApproveError).
	ApproveState *hostv1.ApproveReviewResponse

	// ApproveError carries the approve review's failure (network error,
	// malformed response, etc.). The approve gate is informational
	// only, so `devm status` never fails because of it — this just lets
	// the format layer report the failure.
	ApproveError string

	// SoftnetDrift is the daemon's report that the running softnet
	// subprocess speaks an older contract than the current build (from
	// its VM status). Nil when there is no drift or the VM isn't running.
	SoftnetDrift *wire.SoftnetDriftInfo

	// Snapshots is each snapshot entry of the applied config with its
	// latest run, in declaration order, as the host read them. Empty
	// when the project declares no `snapshots:` block.
	Snapshots []*hostv1.SnapshotEntryStatus

	// SnapshotWarnings carries one operator-facing message per orphan
	// snapshot archive dir (a <projectID>/snapshots/<name>/ with no
	// matching `snapshots:` entry in the applied config), as the host
	// words them: the same wording reconcile emits. Nil when nothing is
	// orphaned; the format layer suppresses the whole block then.
	SnapshotWarnings []string
}

// DriftItem is one piece of mismatch between snapshot and live VM state.
type DriftItem struct {
	Kind   string
	Detail string
}

// UseColor gates ANSI escapes emitted by the formatters (currently
// only the "MISMATCH" fingerprint marker). The CLI sets this from
// stdout-is-tty + $NO_COLOR before calling FormatStatusText. Package-
// level rather than a parameter because "should output be colored"
// is a global property of the writing environment, not a per-call
// formatting decision — and it keeps existing test call sites
// untouched.
var UseColor bool

// FormatStatusText renders StatusResult for human terminals. The
// Daemon section renders unconditionally; project-dependent sections
// (sandbox, routing, DNS, CA, proxy) render only when HasProject.
func FormatStatusText(r StatusResult) string {
	var b strings.Builder
	b.WriteString(formatDaemonStatus(r.Daemon))
	if !r.HasProject {
		why := "no devm.yaml in cwd"
		if r.ProjectSkipped != nil {
			why = *r.ProjectSkipped
		}
		fmt.Fprintf(&b, "\n(%s — project sections skipped)\n", why)
		return b.String()
	}
	b.WriteString(formatSnapshotWarnings(r.SnapshotWarnings))
	fmt.Fprintf(&b, "\nSandbox: %s\n", r.Sandbox)
	if r.StateError != nil {
		fmt.Fprintf(&b, "State:   unknown: %s\n", termsafe.String(*r.StateError))
	} else {
		fmt.Fprintf(&b, "State:   %s\n", r.State)
	}
	b.WriteString(formatLastStart(r.LastStart))
	switch {
	case r.State == "running" && r.SessionsError != nil:
		fmt.Fprintf(&b, "\nActive sessions: unknown: %s\n", termsafe.String(*r.SessionsError))
	case r.State == "running":
		fmt.Fprintf(&b, "\nActive sessions (%d):\n", len(r.Sessions))
		for _, s := range r.Sessions {
			fmt.Fprintf(&b, "  %s: %s (PID %d, owner %s)\n", termsafe.String(s.TTY), termsafe.String(s.Comm), s.PID, termsafe.String(s.User))
		}
	}
	fmt.Fprintln(&b)
	b.WriteString(formatPendingChanges(r))
	for _, d := range r.Drift {
		fmt.Fprintf(&b, "Drift: %s — %s\n", d.Kind, d.Detail)
	}
	b.WriteString(formatMutagenHealth(r.MutagenHealth))
	b.WriteString(formatRouting(r.Routing, r.TLD))
	b.WriteString(formatEgress(r.Egress, r.EgressError))
	b.WriteString(formatDNSHealth(r))
	b.WriteString(formatCAHealth(r))
	b.WriteString(formatProxyHealth(r))
	b.WriteString(formatIronProxyHealth(r))
	b.WriteString(formatLANListener(r.Routing))
	b.WriteString(formatSnapshotsStatus(r.Snapshots))
	b.WriteString(formatApproveState(r))
	b.WriteString(formatSoftnetDriftInfo(r.SoftnetDrift))
	return b.String()
}

// formatLastStart renders a start in progress or the last start that
// did not succeed; a succeeded start, or none recorded, prints nothing.
// Stage and error come from the start's own output, so they are made
// terminal-safe.
func formatLastStart(ls *wire.LastStart) string {
	if ls == nil {
		return ""
	}
	switch ls.State {
	case "running":
		since := ls.StartedAt.Local().Format("15:04:05")
		if ls.Stage != nil {
			return fmt.Sprintf("start: running: %s (since %s)\n", termsafe.String(*ls.Stage), since)
		}
		return fmt.Sprintf("start: running (since %s)\n", since)
	case "cancelled":
		return "last start: cancelled\n"
	case "failed":
		line := "last start: failed"
		if ls.Stage != nil {
			line += " at " + termsafe.String(*ls.Stage)
		}
		if ls.Error != nil {
			line += ": " + termsafe.String(*ls.Error)
		}
		return line + "\n"
	case "succeeded":
		return ""
	}
	return "last start: " + unknownStartState(ls.State) + "\n"
}

// startMarker is the suffix `devm status --all` appends to a row's VM
// column while a start runs or after one failed.
func startMarker(ls *wire.LastStart) string {
	if ls == nil {
		return ""
	}
	switch ls.State {
	case "running":
		return " (starting)"
	case "failed":
		return " (start failed)"
	case "succeeded", "cancelled":
		return ""
	}
	return " (" + unknownStartState(ls.State) + ")"
}

// unknownStartState logs and names a start state this CLI does not
// know, so a daemon newer than the CLI shows it rather than hiding it.
func unknownStartState(state string) string {
	log.Printf("status: unknown start state %q", state)
	return "unknown start state " + termsafe.String(state)
}

// formatSnapshotsStatus renders the snapshots section of `devm
// status`'s text output: one indented line per entry in declaration
// order, showing the latest-run timestamp, outcome (ok / fail with exit
// code), duration + archive size (on success), and a recent-failures
// badge (⚠ N recent failures) when failures.log recorded any within the
// last 24 hours. An entry the host could not read shows its error on
// its own line, so the section never vanishes for one bad entry.
// Returns an empty string when there are no entries so the status
// output collapses naturally for projects that don't use snapshots.
func formatSnapshotsStatus(entries []*hostv1.SnapshotEntryStatus) string {
	if len(entries) == 0 {
		return ""
	}
	var maxName int
	for _, e := range entries {
		if n := utf8.RuneCountInString(e.GetName()); n > maxName {
			maxName = n
		}
	}
	// `<name> last:` — one space between the name column and `last:`,
	// so column width = longest name + 1.
	nameWidth := maxName + 1

	var b strings.Builder
	b.WriteString("\nsnapshots:\n")
	for _, e := range entries {
		fmt.Fprintf(&b, "  %-*s", nameWidth, e.GetName())
		switch {
		case e.Error != nil:
			fmt.Fprintf(&b, "error: %s\n", e.GetError())
			continue
		case e.LatestTs == nil:
			b.WriteString("last: <never>\n")
			continue
		case e.MetaError != nil:
			fmt.Fprintf(&b, "last: %s  error: %s\n", formatSnapshotTS(e.GetLatestTs()), e.GetMetaError())
			continue
		}

		meta := e.GetMeta()
		fmt.Fprintf(&b, "last: %s  ", formatSnapshotTS(e.GetLatestTs()))
		if meta.GetExitCode() == 0 {
			// Status column width = len("fail") = 4, so "ok" is padded
			// to the same width + one separator space before the
			// (duration, size) group aligns across rows.
			fmt.Fprintf(&b, "%s  (%s, %s)",
				green(fmt.Sprintf("%-4s", "ok")),
				formatDurationMs(meta.GetDurationMs()),
				formatBytes(meta.GetSizeBytes()))
		} else {
			// A failed hook's duration/size are not meaningful — the
			// archive was never written. The exit code is the useful
			// signal.
			b.WriteString(red(fmt.Sprintf("fail (exit %d)", meta.GetExitCode())))
		}

		switch {
		case e.RecentFailuresError != nil:
			fmt.Fprintf(&b, "  (recent-failures check failed: %s)", e.GetRecentFailuresError())
		case e.GetRecentFailures() > 0:
			fmt.Fprintf(&b, "  %s", red(fmt.Sprintf("⚠ %d recent failures", e.GetRecentFailures())))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// formatSnapshotTS renders a snapshot <ts> filename stamp
// ("2026-11-16T0300-00") as the human form "YYYY-MM-DD HH:MM". Falls
// back to the raw stamp when the layout does not parse — never a
// value worth hiding from the operator.
func formatSnapshotTS(ts string) string {
	t, err := time.Parse("2006-01-02T1504-05", ts)
	if err != nil {
		return ts
	}
	return t.Format("2006-01-02 15:04")
}

// formatDurationMs renders a millisecond duration using Go's
// time.Duration.String(), matching the shape cmd/devm's snapshot
// output uses (e.g. "2.4s", "150ms").
func formatDurationMs(ms int64) string {
	return (time.Duration(ms) * time.Millisecond).String()
}

// formatBytes renders bytes as a base-1024 string with one fractional
// digit, rolling up through KiB / MiB / GiB. Zero bytes prints as "0 B".
func formatBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	f := float64(bytes)
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	i := -1
	for f >= unit && i < len(units)-1 {
		f /= unit
		i++
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}

// formatSnapshotWarnings renders the orphan-archive warnings block,
// headed by "Snapshot warnings:" on its own line and one indented
// warning per line. Placed immediately below the daemon section so an
// operator who ignored the reconcile output still sees the pending
// `devm snapshot clear` remediation. Empty when nothing is orphaned so
// the block vanishes entirely.
func formatSnapshotWarnings(warnings []string) string {
	if len(warnings) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nSnapshot warnings:\n")
	for _, w := range warnings {
		fmt.Fprintf(&b, "  %s\n", w)
	}
	return b.String()
}

// formatSoftnetDriftInfo renders the daemon's multi-line drift message
// verbatim; returns "" when there is no drift (d is nil).
func formatSoftnetDriftInfo(d *wire.SoftnetDriftInfo) string {
	if d == nil {
		return ""
	}
	return "\n" + d.Message + "\n"
}

// formatPendingChanges renders what of the approval a running VM does
// not have yet, as the daemon counted it from the approved snapshot and
// the applied baseline (its approve review). Nothing is said
// when it was not counted (no baseline, an approval that does not
// parse, or no approve review).
func formatPendingChanges(r StatusResult) string {
	if r.State == "stopped" || r.State == "absent" {
		return "Sandbox stopped; config changes will apply on next `devm start`.\n"
	}
	if r.ApproveState == nil {
		return ""
	}
	switch p := r.ApproveState.PendingChanges; {
	case r.ApproveState.PendingError != nil:
		return fmt.Sprintf("Pending changes: could not be counted: %s\n", termsafe.String(r.ApproveState.GetPendingError()))
	case p == nil:
		return ""
	case p.GetLive() == 0 && p.GetRecreate() == 0:
		return "In sync.\n"
	default:
		return fmt.Sprintf("Pending changes (approved, not yet applied): %d live, %d require recreate\nRun `devm reconcile` to apply.\n", p.GetLive(), p.GetRecreate())
	}
}

// formatApproveState renders the approve-gate divergence line. Never
// blocks `devm status`: it reports the daemon's verdict or, failing
// that, that the check itself failed, and is silent when it has
// neither (no review was asked for).
func formatApproveState(r StatusResult) string {
	line := approveGateLine(r)
	if r.ApproveState != nil && r.ApproveState.ApprovedConfigError != nil {
		line += fmt.Sprintf("Approve gate: the approved devm.yaml does not parse, so `devm start` and `devm reconcile` refuse it: %s. Fix it and approve it again.\n",
			termsafe.String(r.ApproveState.GetApprovedConfigError()))
	}
	return line
}

// approveGateLine is the approve gate's verdict on the working copy.
func approveGateLine(r StatusResult) string {
	switch {
	case r.ApproveState != nil && r.ApproveState.GetDiverged() && r.ApproveState.ApprovedSince == nil:
		return "\nApprove gate: nothing approved yet — review and approve the config with `devm approve`.\n"
	case r.ApproveState != nil && r.ApproveState.GetDiverged():
		return fmt.Sprintf("\nApprove gate: %s changed since the last approval — review and approve with `devm approve`.\n",
			strings.Join(changedFiles(r.ApproveState), ", "))
	case r.ApproveState != nil:
		return "\nApprove gate: up to date.\n"
	case r.ApproveError != "":
		return fmt.Sprintf("\nApprove gate: check failed: %s\n", r.ApproveError)
	default:
		return ""
	}
}

// changedFiles names, in a fixed order, the config files whose hash in
// r differs from the approval's: what `devm approve` would show.
func changedFiles(r *hostv1.ApproveReviewResponse) []string {
	var changed []string
	for _, f := range []struct{ name, current, approved string }{
		{"devm.yaml", r.GetCurrentDevmSha(), r.GetApprovedDevmSha()},
		{"devm.me.yaml", r.GetCurrentMeSha(), r.GetApprovedMeSha()},
		{"devm.sh", r.GetCurrentScriptSha(), r.GetApprovedScriptSha()},
		{"devm.me.sh", r.GetCurrentMeScriptSha(), r.GetApprovedMeScriptSha()},
	} {
		if f.current != f.approved {
			changed = append(changed, f.name)
		}
	}
	return changed
}

// formatDaemonStatus renders the daemon section. Always fires — the
// "is the devm daemon happy?" question is meaningful outside a
// project directory too. Honors UseColor for the MISMATCH marker.
func formatDaemonStatus(d DaemonStatus) string {
	var b strings.Builder
	b.WriteString("Daemon:\n")
	switch {
	case d.Running:
		fmt.Fprintln(&b, "  state: running")
	case d.Installed:
		fmt.Fprintln(&b, "  state: installed but not running")
	default:
		fmt.Fprintln(&b, "  state: not installed")
	}
	if d.BinaryPath != "" {
		fmt.Fprintf(&b, "  binary: %s\n", d.BinaryPath)
	}
	if d.Fingerprint != "" {
		if d.FingerprintMatchesCLI {
			fmt.Fprintf(&b, "  fingerprint: %s (matches CLI)\n", d.Fingerprint)
		} else {
			marker := "(MISMATCH — CLI is different; run `devm install`)"
			if UseColor {
				marker = "\x1b[31m" + marker + "\x1b[0m"
			}
			fmt.Fprintf(&b, "  fingerprint: %s %s\n", d.Fingerprint, marker)
		}
	}
	if d.Error != "" {
		fmt.Fprintf(&b, "  error: %s\n", d.Error)
	}
	return b.String()
}

// formatEgress renders the egress policy line under Routing:
// RESTRICTED, or PASSTHROUGH with a countdown while a window is open,
// or why the policy is unknown (errText). Silent when neither is set
// (the VM is not running).
func formatEgress(eg *hostv1.EgressStatusResponse, errText *string) string {
	if errText != nil {
		return fmt.Sprintf("  egress:  unknown: %s\n", termsafe.String(*errText))
	}
	if eg == nil {
		return ""
	}
	if eg.GetPolicy() != "passthrough" || eg.PassthroughExpiresAt == nil {
		return "  egress:  RESTRICTED\n"
	}
	remaining := time.Until(eg.GetPassthroughExpiresAt().AsTime()).Round(time.Second)
	if remaining < 0 {
		remaining = 0
	}
	return fmt.Sprintf("  egress:  PASSTHROUGH — auto-restores in %s\n", remaining)
}

func formatRouting(r client.RoutingStatus, tld string) string {
	var b strings.Builder
	b.WriteString("\nRouting:\n")
	if !r.ProxyReachable {
		fmt.Fprintf(&b, "  proxy: %s (unreachable)\n", r.Proxy)
		return b.String()
	}
	fmt.Fprintf(&b, "  proxy:   %s\n", r.Proxy)
	if len(r.Routes) == 0 {
		b.WriteString("  routes:  (none)\n")
		return b.String()
	}
	b.WriteString("  routes:\n")
	// Collect each project's wildcard patterns up front. The render
	// loop uses this to tag the wildcard rows themselves, surface
	// reserved exacts that are normally hidden when a same-project
	// wildcard would otherwise cover them, and tag user-declared
	// exacts that fall under the same project's wildcard.
	wildcardsByProject := map[string]map[string]struct{}{}
	for _, route := range r.Routes {
		if strings.HasPrefix(route.Hostname, "*.") {
			if wildcardsByProject[route.Project] == nil {
				wildcardsByProject[route.Project] = map[string]struct{}{}
			}
			wildcardsByProject[route.Project][route.Hostname] = struct{}{}
		}
	}
	// coveringWildcard returns the same-project wildcard that
	// pattern-covers hostname, or "" when none does. Used both to
	// unhide a reserved route and to tag a user-declared exact.
	coveringWildcard := func(hostname, project string) string {
		wilds := wildcardsByProject[project]
		if len(wilds) == 0 {
			return ""
		}
		dot := strings.IndexByte(hostname, '.')
		if dot < 0 {
			return ""
		}
		candidate := "*." + hostname[dot+1:]
		if _, ok := wilds[candidate]; ok {
			return candidate
		}
		return ""
	}
	for _, entry := range r.Routes {
		// Reserved daemon-internal routes (the "_devm." health-probe
		// hostname, the files.<project>.<tld> filestash route, and the
		// preview.<project>.<tld> preview route) aren't something the
		// user declared and aren't actionable from this table —
		// printing them here would just be clutter. They still
		// round-trip through the JSON output. The exception: when a
		// same-project wildcard would otherwise cover the reserved
		// exact, surface the reserved row with a tag so the operator
		// can see the carve-out at a glance.
		isReserved := strings.HasPrefix(entry.Hostname, route.ReservedPrefix) ||
			route.IsReservedFilesHostname(entry.Hostname, entry.Project, tld) ||
			route.IsReservedPreviewHostname(entry.Hostname, entry.Project, tld)
		coverer := coveringWildcard(entry.Hostname, entry.Project)
		if isReserved && coverer == "" {
			continue
		}

		var kindTag string
		switch {
		case strings.HasPrefix(entry.Hostname, "*."):
			kindTag = "  WILDCARD"
		case isReserved && coverer != "":
			kindTag = fmt.Sprintf("  (reserved exact under %s)", coverer)
		case coverer != "":
			kindTag = fmt.Sprintf("  (exact under %s)", coverer)
		}
		fmt.Fprintf(&b, "    %-25s → %s%s\n",
			entry.Hostname, entry.Dial, kindTag)
	}
	return b.String()
}

func formatDNSHealth(r StatusResult) string {
	if r.DNSHealthy {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\ndns: NOT WORKING — %s\n", r.DNSError)
	b.WriteString("     Run `devm install` to set up the resolver file, or `devm restart`\n")
	b.WriteString("     if the daemon isn't responding.\n")
	return b.String()
}

func formatCAHealth(r StatusResult) string {
	if r.CATrusted {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nca: NOT TRUSTED\n")
	b.WriteString("     Run `devm install` to install the browser CA into your System Keychain.\n")
	return b.String()
}

func formatProxyHealth(r StatusResult) string {
	if r.ProxyHealthy {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\nproxy: UNHEALTHY — %s\n", r.ProxyError)
	b.WriteString("       Run `devm reconcile` to respawn the affected project's listeners,\n")
	b.WriteString("       or `devm restart` if the daemon isn't responding.\n")
	return b.String()
}

// formatIronProxyHealth renders the per-project iron-proxy verdict from
// /handshake. Silent when ProxyHealth is nil (daemon unreachable, or
// project mode wasn't queried) — same "don't claim a status we don't
// have" rule as the other health sections.
func formatIronProxyHealth(r StatusResult) string {
	if r.ProxyHealth == nil {
		return ""
	}
	var b strings.Builder
	switch r.ProxyHealth.Status {
	case wire.ProxyOK:
		b.WriteString("\niron-proxy: ok\n")
	case wire.ProxyMissing:
		if c := r.ProxyHealth.PortClash; c != nil {
			fmt.Fprintf(&b, "\niron-proxy: DOWN — %s is in use by another process\n", c)
			b.WriteString("  Recovery: `devm stop && devm start` (picks new ports)\n")
		} else {
			b.WriteString("\niron-proxy: MISSING (run 'devm reconcile')\n")
		}
	case wire.ProxyStale:
		b.WriteString("\niron-proxy: STALE (run 'devm reconcile')\n")
	default:
		fmt.Fprintf(&b, "\niron-proxy: unknown (%s)\n", r.ProxyHealth.Status)
	}
	if r.ProxyHealth.Rebind != nil && r.ProxyHealth.Rebind.State == wire.RebindFailed {
		fmt.Fprintf(&b, "\nproxy listeners: UNBOUND — %s\n",
			r.ProxyHealth.Rebind.LastError)
		b.WriteString("  Recovery: `devm stop && devm start` (from the project directory)\n")
	}
	return b.String()
}

// formatMutagenHealth renders the per-session sub-line under `devm
// status` when the aggregate is not OK; silent otherwise. Format:
//
//	mutagen: <aggregate> (<label>: <cause>; ...) — <hint>
//
// Each non-OK session contributes one `label: cause` entry. The
// config-sync session sorts first — an operator seeing a degraded
// verdict reads the config-yaml drift signal ahead of alphabetized
// repo/volume labels — and the remaining labels are alphabetical.
func formatMutagenHealth(h *wire.MutagenStatusJSON) string {
	if h == nil || h.State == wire.MutagenOK {
		return ""
	}
	labels := make([]string, 0, len(h.Sessions))
	for label, s := range h.Sessions {
		if s.State == wire.MutagenOK {
			continue
		}
		labels = append(labels, label)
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
	parts := make([]string, 0, len(labels))
	for _, label := range labels {
		parts = append(parts, fmt.Sprintf("%s: %s", label, mutagenSessionCause(h.Sessions[label])))
	}
	return fmt.Sprintf("\n  mutagen: %s (%s) — %s\n", h.State, strings.Join(parts, "; "), h.Hint)
}

// mutagenSessionCause renders the cause phrase for one non-OK session
// per spec: `N conflicts` for reason=="conflicts", `session missing`
// for reason=="missing", `made by an older devm, without labels` for
// MutagenReasonUnlabeled, otherwise the reason verbatim (so
// "unknown-status", "Disconnected", "monitor-down" etc. print as-is).
func mutagenSessionCause(s wire.MutagenSessionHealthJSON) string {
	switch s.Reason {
	case "conflicts":
		return fmt.Sprintf("%d conflicts", s.Conflicts)
	case "missing":
		return "session missing"
	case wire.MutagenReasonUnlabeled:
		return "made by an older devm, without labels"
	}
	return s.Reason
}

// formatLANListener renders the shared LAN dispatcher's bind state —
// daemon-scope, not per-project (see internal/host/lan.go): the
// listener binds once, for as long as any project has at least one
// ExposeHost route, so this is a single top-level row rather than one
// per project/route. r.Routing.LANExposedCount is a count across all
// projects (computed client-side in RoutingStatusFromDaemon from the
// /routes response), and reconcileLAN's own invariant — bound iff that
// count is > 0 — is what lets this render "bound"/"not bound" without
// a dedicated daemon endpoint.
func formatLANListener(r client.RoutingStatus) string {
	if r.LANExposedCount == 0 {
		return "\nLAN listener: not bound\n"
	}
	return fmt.Sprintf("\nLAN listener: bound on 0.0.0.0:%d (%d hostnames exposed)\n",
		route.LANDispatchPort, r.LANExposedCount)
}

// green wraps s in an ANSI green escape when UseColor is set.
func green(s string) string {
	if !UseColor {
		return s
	}
	return "\x1b[32m" + s + "\x1b[0m"
}

// red wraps s in an ANSI red escape when UseColor is set. Mirrors the
// inline pattern formatDaemonStatus uses for its MISMATCH marker.
func red(s string) string {
	if !UseColor {
		return s
	}
	return "\x1b[31m" + s + "\x1b[0m"
}

// FormatStatusAllText renders a cross-project status table for `devm
// status --all`: one row per project the daemon has a persisted
// snapshot for, showing VM state, iron-proxy health, and whether
// reconcile is required. The iron-proxy/reconcile columns show "—"
// for stopped VMs — proxy health isn't actionable until the VM is up
// (same reasoning as ExitReconcileRequired only firing for running
// VMs). IRON-PROXY always reflects the iron-proxy subsystem's own
// verdict (r.Proxy.Status) — a stuck startup rebind is a *different*
// subsystem (the daemon's ProxyServer listeners on :80/:443) and is
// never folded into that column, so a project with healthy iron-proxy
// but a failed rebind doesn't misleadingly read as iron-proxy being
// broken. Instead, failed rebinds are called out in a footer block
// below the table (mirroring formatIronProxyHealth's single-project
// "proxy listeners: UNBOUND" line), since the per-project error text
// and recovery command don't fit in a terse column value. Honors
// UseColor: green "ok", red "MISSING"/"STALE"/"DOWN" and the footer
// notes. A port clash reads DOWN, with its held address and recovery in
// a footer note.
func FormatStatusAllText(rows []wire.ProjectStatus) string {
	if len(rows) == 0 {
		return "No projects found.\n"
	}

	type line struct {
		project, vm, proxy, reconcile string
		colored                       string // "" | "ok" | "bad"
	}

	lines := make([]line, len(rows))
	widths := [4]int{
		utf8.RuneCountInString("PROJECT"),
		utf8.RuneCountInString("VM"),
		utf8.RuneCountInString("IRON-PROXY"),
		utf8.RuneCountInString("RECONCILE"),
	}
	orphaned := false
	for i, r := range rows {
		vmState := "stopped"
		if r.VMRunning {
			vmState = "running"
		}
		proxyCol, reconcileCol, colored := "—", "—", ""
		if r.Orphaned {
			// A running devm VM the daemon has no state for: no proxy
			// verdict is computable, and reconcile can't reach it.
			orphaned = true
			lines[i] = line{project: r.Name, vm: "ORPHANED", proxy: "—", reconcile: "—"}
			widths[0] = max(widths[0], utf8.RuneCountInString(r.Name))
			widths[1] = max(widths[1], utf8.RuneCountInString("ORPHANED"))
			continue
		}
		if r.VMRunning {
			switch r.Proxy.Status {
			case wire.ProxyOK:
				proxyCol, colored = "ok", "ok"
			case wire.ProxyMissing:
				if r.Proxy.PortClash != nil {
					// Reconcile respawns on the same ports, which another
					// process holds; only a fresh start recovers.
					proxyCol, colored = "DOWN", "bad"
				} else {
					proxyCol, reconcileCol, colored = "MISSING", "required", "bad"
				}
			case wire.ProxyStale:
				proxyCol, reconcileCol, colored = "STALE", "required", "bad"
			default:
				proxyCol = string(r.Proxy.Status)
			}
		}
		lines[i] = line{project: r.Name, vm: vmState + startMarker(r.LastStart), proxy: proxyCol, reconcile: reconcileCol, colored: colored}
		widths[0] = max(widths[0], utf8.RuneCountInString(lines[i].project))
		widths[1] = max(widths[1], utf8.RuneCountInString(lines[i].vm))
		widths[2] = max(widths[2], utf8.RuneCountInString(lines[i].proxy))
		widths[3] = max(widths[3], utf8.RuneCountInString(lines[i].reconcile))
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%-*s  %-*s  %-*s  %-*s\n",
		widths[0], "PROJECT", widths[1], "VM", widths[2], "IRON-PROXY", widths[3], "RECONCILE")
	for _, l := range lines {
		proxy := l.proxy
		switch l.colored {
		case "ok":
			proxy = green(l.proxy)
		case "bad":
			proxy = red(l.proxy)
		}
		pad := widths[2] - utf8.RuneCountInString(l.proxy)
		if pad < 0 {
			pad = 0
		}
		fmt.Fprintf(&b, "%-*s  %-*s  %s%s  %-*s\n",
			widths[0], l.project, widths[1], l.vm, proxy, strings.Repeat(" ", pad), widths[3], l.reconcile)
	}

	// Failed rebinds are a distinct subsystem from iron-proxy (see doc
	// comment above) — call them out per-project below the table
	// rather than overloading IRON-PROXY, mirroring the single-project
	// "proxy listeners: UNBOUND" line formatIronProxyHealth emits.
	notePrinted := false
	for _, r := range rows {
		if !r.VMRunning || r.Proxy.Rebind == nil || r.Proxy.Rebind.State != wire.RebindFailed {
			continue
		}
		if !notePrinted {
			fmt.Fprintln(&b)
			notePrinted = true
		}
		note := fmt.Sprintf("Note: project %s has proxy listeners UNBOUND — %s — Recovery: cd to project %s's directory, then `devm stop && devm start`",
			r.Name, r.Proxy.Rebind.LastError, r.Name)
		fmt.Fprintln(&b, red(note))
	}

	for _, r := range rows {
		if !r.VMRunning || r.Proxy.PortClash == nil {
			continue
		}
		fmt.Fprintln(&b)
		note := fmt.Sprintf("Note: project %s's iron-proxy is DOWN — %s is in use by another process — Recovery: cd to project %s's directory, then `devm stop && devm start`",
			r.Name, r.Proxy.PortClash, r.Name)
		fmt.Fprintln(&b, red(note))
	}

	if orphaned {
		fmt.Fprintln(&b)
		fmt.Fprintln(&b, red("Note: ORPHANED = running VM with devm artifacts but no daemon state; its softnet may be squatting pool IP binds. Recovery: `devm stop` (or `devm teardown`) from that project's directory."))
	}
	return b.String()
}

// FormatStatusAllJSON renders the []ProjectStatus from GET /status/all
// as JSON — the CLI's `devm status --all --json` output.
func FormatStatusAllJSON(rows []wire.ProjectStatus) string {
	if rows == nil {
		rows = []wire.ProjectStatus{}
	}
	out, _ := json.MarshalIndent(rows, "", "  ")
	return string(out)
}

// FormatStatusJSON renders StatusResult as JSON.
func FormatStatusJSON(r StatusResult) string {
	type sess struct {
		PID  int    `json:"pid"`
		TTY  string `json:"tty"`
		Comm string `json:"comm"`
		User string `json:"user"`
	}
	type drift struct {
		Kind   string `json:"kind"`
		Detail string `json:"detail"`
	}
	type daemon struct {
		Running               bool   `json:"running"`
		Installed             bool   `json:"installed"`
		BinaryPath            string `json:"binary_path,omitempty"`
		Fingerprint           string `json:"fingerprint,omitempty"`
		FingerprintMatchesCLI bool   `json:"fingerprint_matches_cli"`
		Error                 string `json:"error,omitempty"`
	}
	// health carries the global invariants `devm install` sets up:
	// the resolver file at /etc/resolver/test, the CA in the System
	// Keychain, launchd's :80/:443 socket handoff to the reverse
	// proxy. All are single-installation state — none are per-project.
	type health struct {
		DNSHealthy   bool   `json:"dns_healthy"`
		DNSError     string `json:"dns_error,omitempty"`
		CATrusted    bool   `json:"ca_trusted"`
		ProxyHealthy bool   `json:"proxy_healthy"`
		ProxyError   string `json:"proxy_error,omitempty"`
	}
	type ironProxy struct {
		Status       string                   `json:"status"`
		NeedsSecrets bool                     `json:"needs_secrets"`
		Rebind       *wire.RebindReport       `json:"rebind,omitempty"`
		PortClash    *wire.IronProxyPortClash `json:"port_clash,omitempty"`
	}
	type egress struct {
		Policy               string     `json:"policy"`
		PassthroughExpiresAt *time.Time `json:"passthrough_expires_at,omitempty"`
	}
	type pendingChanges struct {
		Live     int32 `json:"live"`
		Recreate int32 `json:"recreate"`
	}
	type approveState struct {
		Diverged            bool     `json:"diverged"`
		ApprovedSince       *string  `json:"approved_since"`
		ChangedFiles        []string `json:"changed_files"`
		ApprovedConfigError *string  `json:"approved_config_error"`
	}
	type project struct {
		Sandbox        string                  `json:"sandbox"`
		State          string                  `json:"state"`
		StateError     *string                 `json:"state_error,omitempty"`
		Sessions       []sess                  `json:"sessions"`
		SessionsError  *string                 `json:"sessions_error,omitempty"`
		PendingChanges *pendingChanges         `json:"pending_changes"`
		Drift          []drift                 `json:"drift"`
		Routing        client.RoutingStatus    `json:"routing"`
		Egress         *egress                 `json:"egress,omitempty"`
		EgressError    *string                 `json:"egress_error,omitempty"`
		IronProxy      *ironProxy              `json:"iron_proxy,omitempty"`
		MutagenHealth  *wire.MutagenStatusJSON `json:"mutagen_health,omitempty"`
		ApproveState   *approveState           `json:"approve_state"`
		SoftnetDrift   *wire.SoftnetDriftInfo  `json:"softnet_drift,omitempty"`
		LastStart      *wire.LastStart         `json:"last_start,omitempty"`
	}
	type body struct {
		Daemon  daemon   `json:"daemon"`
		Health  health   `json:"health"`
		Project *project `json:"project,omitempty"`
	}
	sessions := make([]sess, len(r.Sessions))
	for i, s := range r.Sessions {
		sessions[i] = sess{PID: s.PID, TTY: s.TTY, Comm: s.Comm, User: s.User}
	}
	drifts := make([]drift, len(r.Drift))
	for i, d := range r.Drift {
		drifts[i] = drift{Kind: d.Kind, Detail: d.Detail}
	}
	b := body{
		Daemon: daemon{
			Running:               r.Daemon.Running,
			Installed:             r.Daemon.Installed,
			BinaryPath:            r.Daemon.BinaryPath,
			Fingerprint:           r.Daemon.Fingerprint,
			FingerprintMatchesCLI: r.Daemon.FingerprintMatchesCLI,
			Error:                 r.Daemon.Error,
		},
		Health: health{
			DNSHealthy:   r.DNSHealthy,
			DNSError:     r.DNSError,
			CATrusted:    r.CATrusted,
			ProxyHealthy: r.ProxyHealthy,
			ProxyError:   r.ProxyError,
		},
	}
	if r.HasProject {
		if sessions == nil {
			sessions = []sess{}
		}
		if drifts == nil {
			drifts = []drift{}
		}
		b.Project = &project{
			Sandbox:       r.Sandbox,
			State:         r.State,
			StateError:    r.StateError,
			Sessions:      sessions,
			SessionsError: r.SessionsError,
			EgressError:   r.EgressError,
			Drift:         drifts,
			Routing:       r.Routing,
			MutagenHealth: r.MutagenHealth,
			SoftnetDrift:  r.SoftnetDrift,
			LastStart:     r.LastStart,
		}
		if r.Egress != nil {
			eg := &egress{Policy: r.Egress.GetPolicy()}
			if r.Egress.PassthroughExpiresAt != nil {
				expires := r.Egress.GetPassthroughExpiresAt().AsTime()
				eg.PassthroughExpiresAt = &expires
			}
			b.Project.Egress = eg
		}
		if r.ProxyHealth != nil {
			b.Project.IronProxy = &ironProxy{
				Status:       string(r.ProxyHealth.Status),
				NeedsSecrets: r.ProxyHealth.NeedsSecrets,
				Rebind:       r.ProxyHealth.Rebind,
				PortClash:    r.ProxyHealth.PortClash,
			}
		}
		if r.ApproveState != nil {
			changed := changedFiles(r.ApproveState)
			if changed == nil {
				changed = []string{}
			}
			b.Project.ApproveState = &approveState{
				Diverged:            r.ApproveState.GetDiverged(),
				ChangedFiles:        changed,
				ApprovedConfigError: r.ApproveState.ApprovedConfigError,
			}
			if r.ApproveState.ApprovedSince != nil {
				since := r.ApproveState.GetApprovedSince().AsTime().UTC().Format("2006-01-02T15:04:05Z")
				b.Project.ApproveState.ApprovedSince = &since
			}
			if p := r.ApproveState.PendingChanges; p != nil {
				b.Project.PendingChanges = &pendingChanges{Live: p.GetLive(), Recreate: p.GetRecreate()}
			}
		}
	}
	out, _ := json.MarshalIndent(b, "", "  ")
	return string(out)
}

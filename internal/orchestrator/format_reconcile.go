package orchestrator

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/wire"
)

// NextAction is what a reconcile leaves for its caller to do. It is
// `devm reconcile --json`'s next_action.
type NextAction string

const (
	// NextApplied: changes were applied to the running VM.
	NextApplied NextAction = "applied"
	// NextNothingToDo: nothing changed, or the VM is absent and its
	// next start provisions the approved config.
	NextNothingToDo NextAction = "nothing_to_do"
	// NextStartRequired: the VM is stopped and its next `devm start`
	// applies the pending changes.
	NextStartRequired NextAction = "start_required"
	// NextNeedsApproval: a restart or recreate waits for the user's
	// confirmation (or --yes).
	NextNeedsApproval NextAction = "needs_approval"
)

// ReconcileNextAction is what reconcile r leaves to do.
func ReconcileNextAction(r *hostv1.ReconcileProjectResponse) NextAction {
	switch {
	case r.RecreateReason != nil:
		return NextNeedsApproval
	case len(r.GetApplied()) > 0 || len(r.GetAppliedIronProxy()) > 0:
		return NextApplied
	case vmNotRunning(r) && len(r.GetPending()) > 0:
		return NextStartRequired
	default:
		return NextNothingToDo
	}
}

// vmNotRunning reports whether the reconcile found the project's VM
// stopped or absent, so it applied nothing.
func vmNotRunning(r *hostv1.ReconcileProjectResponse) bool {
	switch r.GetSandboxState() {
	case hostv1.SandboxState_SANDBOX_STATE_STOPPED, hostv1.SandboxState_SANDBOX_STATE_ABSENT:
		return true
	}
	return false
}

// sandboxStateName is the VM state as `devm reconcile --json` and
// `devm status` name it.
func sandboxStateName(s hostv1.SandboxState) string {
	switch s {
	case hostv1.SandboxState_SANDBOX_STATE_RUNNING:
		return "running"
	case hostv1.SandboxState_SANDBOX_STATE_STOPPED:
		return "stopped"
	case hostv1.SandboxState_SANDBOX_STATE_ABSENT:
		return "absent"
	}
	return s.String()
}

// softnetDriftInfo is the host's softnet drift d in the shape status
// and reconcile report it, nil when there is none.
func softnetDriftInfo(d *hostv1.SoftnetDrift) *wire.SoftnetDriftInfo {
	if d == nil {
		return nil
	}
	return &wire.SoftnetDriftInfo{LocalSHA: d.GetLocalSha(), RemoteSHA: d.GetRemoteSha(), Message: d.GetMessage()}
}

// FormatReconcileText renders the reconcile of project for human
// terminals.
func FormatReconcileText(project string, r *hostv1.ReconcileProjectResponse) string {
	var b strings.Builder
	restart, teardown := r.GetRestartRequired(), r.GetRecreateRequired()
	recreate := len(restart)+len(teardown) > 0
	switch {
	case vmNotRunning(r) && recreate:
		fmt.Fprintln(&b, "Sandbox stopped.")
		fmt.Fprintln(&b)
	case vmNotRunning(r):
		fmt.Fprintln(&b, "Sandbox stopped; config changes will apply on next `devm start`.")
		if len(r.GetPending()) > 0 {
			fmt.Fprintln(&b)
		}
	case len(r.GetApplied()) == 0 && len(r.GetAppliedIronProxy()) == 0 && !recreate && len(r.GetPending()) == 0:
		return "Sandbox converged; no changes.\n" + formatSoftnetDriftInfo(softnetDriftInfo(r.GetSoftnetDrift()))
	}
	if len(r.GetApplied()) > 0 {
		fmt.Fprintf(&b, "Applied %d live change(s):\n", len(r.GetApplied()))
		writeChangeSummaries(&b, r.GetApplied())
		if installsTemplate(r.GetApplied()) {
			fmt.Fprintln(&b, "Services that read a changed template may need a restart to pick it up.")
		}
		fmt.Fprintln(&b)
	}
	if len(r.GetPending()) > 0 {
		fmt.Fprintf(&b, "%d change(s) will apply on next `devm start`:\n", len(r.GetPending()))
		writeChangeSummaries(&b, r.GetPending())
		fmt.Fprintln(&b)
	}
	if len(r.GetAppliedIronProxy()) > 0 {
		fmt.Fprintf(&b, "Applied %d network egress change(s):\n", len(r.GetAppliedIronProxy()))
		writeChangeSummaries(&b, r.GetAppliedIronProxy())
		if r.GetIronProxyRevived() {
			fmt.Fprintf(&b, "\niron-proxy for %s was not running — respawned with new config\n", project)
		}
		fmt.Fprintln(&b)
	}
	// Both sections can share one pending recreate — print the
	// session-hangup warning once for the whole reconcile rather than
	// once per section.
	hangupPrinted := false
	sessions := len(r.GetSessions())
	if len(restart) > 0 {
		fmt.Fprintf(&b, "%d change(s) require restart:\n", len(restart))
		writeChangeSummaries(&b, restart)
		fmt.Fprintln(&b)
		if len(teardown) > 0 {
			fmt.Fprintln(&b, "Applied by the recreate below.")
		} else {
			fmt.Fprintln(&b, "Restart sandbox? On approval reconcile stops it and starts it again. No teardown, no data loss.")
		}
		if sessions > 0 && !hangupPrinted {
			fmt.Fprintf(&b, "Will hang up %d active session(s).\n", sessions)
			hangupPrinted = true
		}
		fmt.Fprintln(&b)
	}
	if len(teardown) > 0 {
		fmt.Fprintf(&b, "%d change(s) require recreate:\n", len(teardown))
		writeChangeSummaries(&b, teardown)
		fmt.Fprintln(&b)
		fmt.Fprintln(&b, "Teardown + recreate sandbox? On approval reconcile deletes the VM and starts a fresh one,")
		fmt.Fprintln(&b, "which WIPES installed packages and everything on its disk outside its repos and volumes, then re-runs install.")
		if sessions > 0 && !hangupPrinted {
			fmt.Fprintf(&b, "Will hang up %d active session(s).\n", sessions)
		}
	}
	b.WriteString(formatSoftnetDriftInfo(softnetDriftInfo(r.GetSoftnetDrift())))
	return b.String()
}

// installsTemplate reports whether changes install or update a
// template file in the running guest. A service already running keeps
// what it read at startup; a removed template's file stays in place.
func installsTemplate(changes []*hostv1.ReconcileChange) bool {
	for _, c := range changes {
		if c.GetKind() == "template_change" && c.New != nil {
			return true
		}
	}
	return false
}

func writeChangeSummaries(b *strings.Builder, changes []*hostv1.ReconcileChange) {
	for _, c := range changes {
		fmt.Fprintln(b, "  "+c.GetSummary())
	}
}

// FormatReconcileJSON renders reconcile r as JSON.
func FormatReconcileJSON(r *hostv1.ReconcileProjectResponse) string {
	type changeJSON struct {
		Kind    string `json:"kind"`
		Service string `json:"service,omitempty"`
		Key     string `json:"key,omitempty"`
		Old     string `json:"old,omitempty"`
		New     string `json:"new,omitempty"`
	}
	type sess struct {
		PID  int    `json:"pid"`
		TTY  string `json:"tty"`
		Comm string `json:"comm"`
		User string `json:"user"`
	}
	// changeSet is the shape of both the restart_required and
	// recreate_required blocks — same fields, different membership.
	type changeSet struct {
		Changes  []changeJSON `json:"changes"`
		Sessions []sess       `json:"sessions"`
	}
	type body struct {
		Rendered         bool                   `json:"rendered"`
		SandboxState     string                 `json:"sandbox_state"`
		Applied          []changeJSON           `json:"applied"`
		AppliedIronProxy []changeJSON           `json:"applied_iron_proxy,omitempty"`
		Pending          []changeJSON           `json:"pending,omitempty"`
		IronProxyRevived bool                   `json:"iron_proxy_revived,omitempty"`
		RestartRequired  *changeSet             `json:"restart_required,omitempty"`
		RecreateRequired *changeSet             `json:"recreate_required,omitempty"`
		NextAction       NextAction             `json:"next_action"`
		SoftnetDrift     *wire.SoftnetDriftInfo `json:"softnet_drift,omitempty"`
	}

	toJSON := func(changes []*hostv1.ReconcileChange) []changeJSON {
		out := make([]changeJSON, len(changes))
		for i, c := range changes {
			out[i] = changeJSON{Kind: c.GetKind(), Service: c.GetService(), Key: c.GetKey(), Old: c.GetOld(), New: c.GetNew()}
		}
		return out
	}

	out := body{
		Rendered:         true,
		SandboxState:     sandboxStateName(r.GetSandboxState()),
		Applied:          toJSON(r.GetApplied()),
		AppliedIronProxy: toJSON(r.GetAppliedIronProxy()),
		IronProxyRevived: r.GetIronProxyRevived(),
		NextAction:       ReconcileNextAction(r),
		SoftnetDrift:     softnetDriftInfo(r.GetSoftnetDrift()),
	}
	if len(r.GetPending()) > 0 {
		out.Pending = toJSON(r.GetPending())
	}

	sessions := make([]sess, len(r.GetSessions()))
	for i, s := range r.GetSessions() {
		sessions[i] = sess{PID: int(s.GetPid()), TTY: s.GetTty(), Comm: s.GetComm(), User: s.GetUser()}
	}
	if len(r.GetRestartRequired()) > 0 {
		out.RestartRequired = &changeSet{Changes: toJSON(r.GetRestartRequired()), Sessions: sessions}
	}
	if len(r.GetRecreateRequired()) > 0 {
		out.RecreateRequired = &changeSet{Changes: toJSON(r.GetRecreateRequired()), Sessions: sessions}
	}

	b, _ := json.MarshalIndent(out, "", "  ")
	return string(b)
}

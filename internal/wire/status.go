package wire

import "time"

// ProjectStatus is one row of GET /status/all — a cross-project
// summary combining VM running state with iron-proxy health for every
// project the daemon has a StateCache row for. Backs `devm status
// --all`.
type ProjectStatus struct {
	Name      string      `json:"name"`
	VMRunning bool        `json:"vm_running"`
	Proxy     ProxyHealth `json:"proxy"`
	MacCwd    string      `json:"mac_cwd,omitempty"`
	// ApproveState is nil when the cache has no approve-gate signal
	// tracked for the project yet.
	ApproveState *ApproveStateJSON `json:"approve_state,omitempty"`
	// ProxyListenerHealth is whether this project's listeners are up:
	// the host watchdog's probe of its devm serve through softnet
	// (ProjectRow.ProxyListenerHealth) and the operator's check of its
	// browser :80/:443 pair, both of which must hold. `devm status`
	// aggregates this across every running project into the top-level
	// proxy_healthy field.
	ProxyListenerHealth bool `json:"proxy_listener_health"`
	// MutagenHealth is the structured per-session verdict for this
	// project's mutagen sync sessions: the aggregate state (see
	// MutagenHealth.Aggregate), one entry per observed session, and a
	// one-line hint when the aggregate is not OK. Nil when the cache
	// has no MutagenHealth pointer for this project (no sync sessions
	// ever observed) — the whole field is omitted from the wire then.
	MutagenHealth *MutagenStatusJSON `json:"mutagen_health,omitempty"`
	// Orphaned marks a running VM that carries devm sidecar artifacts
	// but no state snapshot — devm-created, daemon lost track of it
	// (see detectOrphanVMs). Such rows have no meaningful Proxy or
	// ProxyListenerHealth value.
	Orphaned bool `json:"orphaned,omitempty"`
	// LastStart is the project's most recent start; a "running" state
	// means a start is in progress. Nil when the project never recorded
	// one, or when its record could not be read (logged as an error).
	LastStart *LastStart `json:"last_start,omitempty"`
}

// ApproveStateJSON is the subset of ApproveStateSummary exposed on the
// wire — v1 only needs the boolean; SHAs/since stay internal until a
// consumer needs them.
type ApproveStateJSON struct {
	Diverged bool `json:"diverged"`
}

// MutagenStatusJSON is the wire shape of one project's mutagen health:
// the aggregate verdict across every session, one entry per session,
// and a one-line recovery hint. Shared by /status/all and the
// single-project `devm status --json` surface so both reads of the
// cache produce identical structure.
type MutagenStatusJSON struct {
	State    MutagenState                        `json:"state"`
	Sessions map[string]MutagenSessionHealthJSON `json:"sessions"`
	// Hint is present only when State != MutagenOK.
	Hint string `json:"hint,omitempty"`
}

// MutagenSessionHealthJSON is one session's wire entry under
// MutagenStatusJSON.Sessions. Reason and Conflicts are omitted on the
// wire when their zero values would otherwise serialize — ok sessions
// carry only {"state":"ok"}.
type MutagenSessionHealthJSON struct {
	State     MutagenState `json:"state"`
	Reason    string       `json:"reason,omitempty"`
	Conflicts int          `json:"conflicts,omitempty"`
}

// MutagenState is one session's health verdict. The aggregate across
// every session of a project follows dead > degraded > ok precedence
// (see MutagenHealth.Aggregate).
type MutagenState string

const (
	MutagenOK       MutagenState = "ok"
	MutagenDegraded MutagenState = "degraded"
	MutagenDead     MutagenState = "dead"
)

// MutagenReasonUnlabeled is the reason of an expected session of a
// project whose sessions an older devm made, without labels: they sync,
// but devm finds sessions by label, so it cannot tell which is which
// until the next start ends them and creates them again with labels.
const MutagenReasonUnlabeled = "unlabeled"

// LastStart is the outcome of a project's most recent start, kept on
// disk so status can show it and a restarted daemon can tell a start
// that was cut off ("running" with no start in flight) from one that
// finished.
type LastStart struct {
	State      string     `json:"state"` // one of the host's lastStartStates (host/last_start.go)
	Stage      *string    `json:"stage,omitempty"`
	Error      *string    `json:"error,omitempty"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// SoftnetDriftInfo is the drift-report shape surfaced in VM status and
// in `devm reconcile` / `devm status` output. nil ⇒ no drift.
type SoftnetDriftInfo struct {
	LocalSHA  string `json:"local_sha"`
	RemoteSHA string `json:"remote_sha"`
	Message   string `json:"message"`
}

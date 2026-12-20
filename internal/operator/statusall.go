package operator

import (
	"encoding/json"
	"net/http"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/wire"
)

// handleStatusAll serves GET /status/all: the host's StatusAll as
// []ProjectStatus JSON, which the menu app reads.
func (s *Server) handleStatusAll(w http.ResponseWriter, r *http.Request) {
	const route = "status/all"
	resp, err := s.hostClient.StatusAll(r.Context(), &hostv1.StatusAllRequest{})
	if err != nil && r.Context().Err() != nil {
		daemonlog.Infof(r.Context(), "%s: the CLI went away (%v)", route, err)
		return
	}
	if err != nil {
		writeHostError(r.Context(), w, route, "", err)
		return
	}
	out := make([]wire.ProjectStatus, 0, len(resp.GetProjects()))
	for _, p := range resp.GetProjects() {
		st := projectStatusFromProto(p)
		if healthy, known := s.listeners.listenerHealth(st.Name); known {
			st.ProxyListenerHealth = st.ProxyListenerHealth && healthy
		}
		st.Proxy.Rebind = wire.MergeRebind(s.operatorRebind(st.Name), st.Proxy.Rebind)
		out = append(out, st)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// operatorRebind is the operator's rebind outcome for project's browser
// listeners; nil when none is recorded.
func (s *Server) operatorRebind(project string) *wire.RebindReport {
	st, ok := s.proxy.rebindStatus(project)
	if !ok {
		return nil
	}
	return &wire.RebindReport{State: st.State, Attempts: st.Attempts, LastError: st.LastError}
}

func projectStatusFromProto(p *hostv1.ProjectSummary) wire.ProjectStatus {
	out := wire.ProjectStatus{
		Name:                p.GetName(),
		VMRunning:           p.GetVmRunning(),
		Proxy:               proxyHealthFromProto(p.GetProxy()),
		MacCwd:              p.GetMacCwd(),
		ProxyListenerHealth: p.GetProxyListenerHealth(),
		MutagenHealth:       mutagenStatusFromProto(p.GetMutagenHealth()),
		Orphaned:            p.GetOrphaned(),
		LastStart:           lastStartFromProto(p.GetLastStart()),
	}
	if p.ApproveDiverged != nil {
		out.ApproveState = &wire.ApproveStateJSON{Diverged: p.GetApproveDiverged()}
	}
	return out
}

func proxyHealthFromProto(h *hostv1.ProxyHealth) wire.ProxyHealth {
	out := wire.ProxyHealth{Status: wire.ProxyStatus(h.GetStatus()), NeedsSecrets: h.GetNeedsSecrets()}
	if r := h.GetRebind(); r != nil {
		out.Rebind = &wire.RebindReport{State: wire.RebindState(r.GetState()), Attempts: int(r.GetAttempts()), LastError: r.GetLastError()}
	}
	if c := h.GetPortClash(); c != nil {
		// The daemon stamps a clash in local time, and the JSON carries
		// that offset; a Timestamp has none, so it is put back.
		out.PortClash = &wire.IronProxyPortClash{Listener: c.GetListener(), Proto: c.GetProto(), Addr: c.GetAddr(), SeenAt: c.GetSeenAt().AsTime().Local()}
	}
	return out
}

func mutagenStatusFromProto(m *hostv1.MutagenStatus) *wire.MutagenStatusJSON {
	if m == nil {
		return nil
	}
	sessions := make(map[string]wire.MutagenSessionHealthJSON, len(m.GetSessions()))
	for label, s := range m.GetSessions() {
		sessions[label] = wire.MutagenSessionHealthJSON{State: wire.MutagenState(s.GetState()), Reason: s.GetReason(), Conflicts: int(s.GetConflicts())}
	}
	return &wire.MutagenStatusJSON{State: wire.MutagenState(m.GetState()), Sessions: sessions, Hint: m.GetHint()}
}

// lastStartFromProto keeps a start's times in UTC: the daemon records
// them in UTC, and the JSON carries them so.
func lastStartFromProto(ls *hostv1.LastStart) *wire.LastStart {
	if ls == nil {
		return nil
	}
	out := &wire.LastStart{State: ls.GetState(), Stage: ls.Stage, Error: ls.Error, StartedAt: ls.GetStartedAt().AsTime()}
	if ls.FinishedAt != nil {
		finished := ls.GetFinishedAt().AsTime()
		out.FinishedAt = &finished
	}
	return out
}

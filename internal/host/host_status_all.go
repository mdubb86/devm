package host

import (
	"context"
	"sort"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/wire"
)

// StatusAll summarizes every project the host knows of, for `devm
// status --all` and the menu app.
func (s *hostService) StatusAll(ctx context.Context, _ *hostv1.StatusAllRequest) (*hostv1.StatusAllResponse, error) {
	projects, err := s.statusAll.read(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "status all: %v", err)
	}
	return &hostv1.StatusAllResponse{Projects: projects}, nil
}

// statusAllReader summarizes every project from the status cache, the
// last-start records and the VMs tart lists. It only reads.
type statusAllReader struct {
	ident identity.Config
	// vms is consulted only for orphans: a VM with no cache row.
	vms    TartLister
	cache  *StateCache
	starts *StartStopRegistry
}

// read is one summary per cache row and per start with no cache row
// yet, sorted by name, then the orphaned VMs.
func (sr *statusAllReader) read(ctx context.Context) ([]*hostv1.ProjectSummary, error) {
	rows := sr.cache.AllProjectRows()
	out := make([]*hostv1.ProjectSummary, 0, len(rows))
	for name, row := range rows {
		p := &hostv1.ProjectSummary{
			Name:                name,
			VmRunning:           row.VMState == VMRunning,
			Proxy:               proxyHealthProto(row.IronProxyHealth),
			ProxyListenerHealth: row.ProxyListenerHealth,
			MutagenHealth:       mutagenStatusProto(row.MutagenHealth, name),
			LastStart:           lastStartProto(sr.lastStart(ctx, name)),
		}
		if row.MacCwd != "" {
			p.MacCwd = proto.String(row.MacCwd)
		}
		// A zero ApproveState is one not tracked yet.
		if row.ApproveState != (ApproveStateSummary{}) {
			p.ApproveDiverged = proto.Bool(row.ApproveState.Diverged)
		}
		out = append(out, p)
	}
	// A start that has not reached VM boot yet has a last-start record
	// but no cache row; it still gets a row, so status and the commands
	// that check for a running start see it.
	recorded, err := lastStartProjects(sr.ident)
	if err != nil {
		return nil, err
	}
	for _, name := range recorded {
		if _, ok := rows[name]; ok {
			continue
		}
		if ls := sr.lastStart(ctx, name); ls != nil {
			out = append(out, &hostv1.ProjectSummary{Name: name, Proxy: &hostv1.ProxyHealth{}, LastStart: lastStartProto(ls)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetName() < out[j].GetName() })

	// Orphaned devm VMs — running, sidecar-evidenced, no cache row —
	// get their own rows so `devm status --all` surfaces them instead
	// of silently omitting a VM that's burning RAM and squatting pool
	// IP binds.
	orphans, err := detectOrphanVMs(ctx, sr.ident, sr.vms)
	if err != nil {
		return nil, err
	}
	listed := make(map[string]bool, len(out))
	for _, p := range out {
		listed[p.GetName()] = true
	}
	for _, name := range orphans {
		// A start's VM has no baseline until the start finishes; its
		// project already has a row.
		if listed[name] {
			continue
		}
		out = append(out, &hostv1.ProjectSummary{Name: name, VmRunning: true, Proxy: &hostv1.ProxyHealth{}, Orphaned: true})
	}
	return out, nil
}

// lastStart reads project's last-start record for its summary. An
// unreadable record is logged and left out of that one summary, so it
// never hides every other project's.
func (sr *statusAllReader) lastStart(ctx context.Context, project string) *wire.LastStart {
	ls, err := sr.starts.lastStart(sr.ident, project)
	if err != nil {
		daemonlog.Errorf(daemonlog.WithProject(ctx, project), "status: last start for %s: %v", project, err)
		return nil
	}
	return ls
}

func proxyHealthProto(h wire.ProxyHealth) *hostv1.ProxyHealth {
	out := &hostv1.ProxyHealth{NeedsSecrets: h.NeedsSecrets}
	if h.Status != "" {
		out.Status = proto.String(string(h.Status))
	}
	if r := h.Rebind; r != nil {
		out.Rebind = &hostv1.Rebind{State: string(r.State), Attempts: int32(r.Attempts)}
		if r.LastError != "" {
			out.Rebind.LastError = proto.String(r.LastError)
		}
	}
	if c := h.PortClash; c != nil {
		out.PortClash = &hostv1.PortClash{Listener: c.Listener, Proto: c.Proto, Addr: c.Addr, SeenAt: timestamppb.New(c.SeenAt)}
	}
	return out
}

// mutagenStatusProto is h's verdict for projectID, or nil when no sync
// session of it was ever observed.
func mutagenStatusProto(h *MutagenHealth, projectID string) *hostv1.MutagenStatus {
	if h == nil {
		return nil
	}
	out := &hostv1.MutagenStatus{
		State:    string(h.Aggregate()),
		Sessions: make(map[string]*hostv1.MutagenSessionHealth, len(h.Sessions)),
	}
	for label, s := range h.Sessions {
		sh := &hostv1.MutagenSessionHealth{State: string(s.State), Conflicts: int32(s.Conflicts)}
		if s.Reason != "" {
			sh.Reason = proto.String(s.Reason)
		}
		out.Sessions[label] = sh
	}
	if hint := h.Hint(projectID); hint != "" {
		out.Hint = proto.String(hint)
	}
	return out
}

func lastStartProto(ls *wire.LastStart) *hostv1.LastStart {
	if ls == nil {
		return nil
	}
	out := &hostv1.LastStart{State: ls.State, Stage: ls.Stage, Error: ls.Error, StartedAt: timestamppb.New(ls.StartedAt)}
	if ls.FinishedAt != nil {
		out.FinishedAt = timestamppb.New(*ls.FinishedAt)
	}
	return out
}

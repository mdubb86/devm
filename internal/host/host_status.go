package host

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectname"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/snapshot"
)

// ProjectStatus reports what the host knows of a project for `devm
// status` (statusReader.read).
func (s *hostService) ProjectStatus(ctx context.Context, req *hostv1.ProjectStatusRequest) (*hostv1.ProjectStatusResponse, error) {
	if err := projectname.ValidProjectName(req.GetProject()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	resp, err := s.status.read(ctx, req.GetProject())
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return resp, nil
}

// vmLister says whether a project's VM exists and runs.
type vmLister interface {
	vmListState(ctx context.Context, name string) (present, running bool, err error)
}

// statusReader reads a project's host state for `devm status`. It only
// reads: status never changes a project.
type statusReader struct {
	ident identity.Config
	vms   vmLister
	guest guestexec.GuestExec
}

// read reports name's VM state, a running VM's terminal sessions, the
// latest run of each snapshot entry of the applied config, and the
// snapshot directories no entry names. A baseline that does not parse
// fails it: start and reconcile refuse such a project, so status does
// not show it as one with nothing applied. A VM or session listing that
// fails is reported as that fact's error, never as an answer.
func (sr *statusReader) read(ctx context.Context, name string) (*hostv1.ProjectStatusResponse, error) {
	baseline, err := ReadStateSnapshot(sr.ident, name)
	if err != nil {
		return nil, err
	}
	resp := &hostv1.ProjectStatusResponse{SnapshotWarnings: sr.snapshotWarnings(ctx, name)}
	// The entries listed, and the directories read for them, are the
	// applied config's, never ones the working copy names.
	if baseline != nil {
		resp.Snapshots = snapshotEntryStatuses(sr.ident, name, baseline.Cfg)
	}

	present, running, err := sr.vms.vmListState(ctx, name)
	switch {
	case err != nil:
		// tart may not be installed yet; the rest of status still says
		// what it can, and the VM's state is reported unknown.
		daemonlog.Errorf(ctx, "status: %s: list the VMs (reporting the VM's state unknown): %v", name, err)
		resp.SandboxStateError = proto.String(err.Error())
	case !present:
		resp.SandboxState = hostv1.SandboxState_SANDBOX_STATE_ABSENT
	case running:
		resp.SandboxState = hostv1.SandboxState_SANDBOX_STATE_RUNNING
	default:
		resp.SandboxState = hostv1.SandboxState_SANDBOX_STATE_STOPPED
	}

	if resp.SandboxState == hostv1.SandboxState_SANDBOX_STATE_RUNNING {
		sessions, err := probeGuestSessions(ctx, sr.guest, name)
		if err != nil {
			daemonlog.Errorf(ctx, "status: %s: list the guest's sessions (reporting them unknown): %v", name, err)
			resp.SessionsError = proto.String(err.Error())
		}
		resp.Sessions = sessions
	}
	return resp, nil
}

// snapshotWarnings is one warning per snapshot directory of name that
// no entry of the applied config names, worded as reconcile words it.
// A failed scan leaves them out: the rest of status is still worth
// showing.
func (sr *statusReader) snapshotWarnings(ctx context.Context, name string) []string {
	orphans, err := discoverDeclaredOrphans(sr.ident, name)
	if err != nil {
		daemonlog.Errorf(ctx, "status: %s: snapshot orphan scan (continuing without it): %v", name, err)
		return nil
	}
	var out []string
	for _, m := range orphans {
		out = append(out, orphanWarning(sr.ident, name, m))
	}
	return out
}

// snapshotEntryStatuses is the latest run of each snapshot entry cfg
// declares, in its order. A missing latest run or meta is not an
// error (snapshot.LatestTS, snapshot.ReadMeta); a read that fails is
// reported on its entry, so one unreadable entry does not hide the
// others.
func snapshotEntryStatuses(ident identity.Config, project string, cfg schema.Config) []*hostv1.SnapshotEntryStatus {
	var out []*hostv1.SnapshotEntryStatus
	for _, name := range cfg.Snapshots.Order {
		entry := &hostv1.SnapshotEntryStatus{Name: name}
		out = append(out, entry)
		dir, err := snapshot.EntryDir(ident, project, name)
		if err != nil {
			entry.Error = proto.String(err.Error())
			continue
		}
		ts, err := snapshot.LatestTS(dir)
		if err != nil {
			entry.Error = proto.String(err.Error())
			continue
		}
		if ts == "" {
			continue
		}
		entry.LatestTs = &ts
		meta, err := snapshot.ReadMeta(dir, ts)
		if err != nil {
			entry.MetaError = proto.String(err.Error())
			continue
		}
		entry.Meta = snapshotMetaProto(meta)
		fails, err := snapshot.RecentFailures(dir, 24*time.Hour)
		if err != nil {
			entry.RecentFailuresError = proto.String(err.Error())
			continue
		}
		entry.RecentFailures = proto.Int32(int32(fails))
	}
	return out
}

package host

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectname"
)

// passthroughWindows opens and closes projects' egress passthrough
// windows, and answers their guests' pending requests for one.
type passthroughWindows struct {
	ident identity.Config
	locks *ProjectLocks
}

// PassthroughOpen opens project's passthrough window for the duration
// asked, or renews the one open. Reconcile does not close it; only its
// expiry, PassthroughClose or a stop do. Softnet and iron-proxy are
// untouched: the authority mode is the whole mechanism.
func (s *hostService) PassthroughOpen(ctx context.Context, req *hostv1.PassthroughOpenRequest) (*hostv1.PassthroughOpenResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidProjectName(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if req.GetDurationSeconds() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "duration_seconds required and must be positive — pass a duration to `devm passthrough open <duration>` (no default)")
	}
	unlock := s.passthrough.locks.Lock(project)
	defer unlock()
	if err := callerGone(ctx, "passthrough", project); err != nil {
		return nil, err
	}
	wasOpen, expires := openPassthroughWindow(project, int(req.GetDurationSeconds()))
	daemonlog.Infof(ctx, "passthrough: %s: %s for %s", project, windowVerb(wasOpen), time.Duration(expires)*time.Second)
	return &hostv1.PassthroughOpenResponse{WasOpen: wasOpen, ExpiresSeconds: int32(expires)}, nil
}

// PassthroughPending answers project's pending guest request, with the
// ID PassthroughApprove requires.
func (s *hostService) PassthroughPending(_ context.Context, req *hostv1.PassthroughPendingRequest) (*hostv1.PassthroughPendingResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidProjectName(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	pending, err := s.passthrough.pending(project)
	if err != nil {
		return nil, err
	}
	recorded, err := time.Parse(time.RFC3339, pending.Timestamp)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "pending passthrough request for %q: its timestamp: %v", project, err)
	}
	resp := &hostv1.PassthroughPendingResponse{
		RequestId:       pending.ID,
		Reason:          pending.Reason,
		DurationSeconds: int32(pending.DurationSeconds),
		Timestamp:       timestamppb.New(recorded),
	}
	if pending.Cwd != "" {
		resp.Cwd = proto.String(pending.Cwd)
	}
	if pending.Branch != "" {
		resp.Branch = proto.String(pending.Branch)
	}
	return resp, nil
}

// PassthroughApprove consumes project's pending guest request and opens
// the window for its duration. It approves only the request the user
// reviewed: one the guest replaced since is refused.
func (s *hostService) PassthroughApprove(ctx context.Context, req *hostv1.PassthroughApproveRequest) (*hostv1.PassthroughApproveResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidProjectName(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if req.GetRequestId() == "" {
		return nil, status.Error(codes.InvalidArgument, "request_id required — approve names the pending request it showed")
	}
	unlock := s.passthrough.locks.Lock(project)
	defer unlock()

	if err := callerGone(ctx, "passthrough", project); err != nil {
		return nil, err
	}
	pending, err := s.passthrough.pending(project)
	if err != nil {
		return nil, err
	}
	if pending.ID != req.GetRequestId() {
		return nil, status.Errorf(codes.FailedPrecondition,
			"the pending passthrough request for %q changed after it was shown — run `devm passthrough approve` again to review the new one", project)
	}
	// A record written before the cap existed can still be on disk.
	if err := checkGuestPassthroughDuration(pending.DurationSeconds); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "pending passthrough request for %q: %v", project, err)
	}

	wasOpen, expires := openPassthroughWindow(project, pending.DurationSeconds)
	daemonlog.Infof(ctx, "passthrough: %s: approved the guest's request, %s for %s", project, windowVerb(wasOpen), time.Duration(expires)*time.Second)
	if err := ClearPendingPassthrough(s.passthrough.ident, project); err != nil {
		daemonlog.Errorf(ctx, "host: clear pending-passthrough for %s after approve: %v", project, err)
	}
	return &hostv1.PassthroughApproveResponse{WasOpen: wasOpen, ExpiresSeconds: int32(expires), Reason: pending.Reason}, nil
}

// PassthroughDeny clears project's pending guest request without
// opening a window.
func (s *hostService) PassthroughDeny(ctx context.Context, req *hostv1.PassthroughDenyRequest) (*hostv1.PassthroughDenyResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidProjectName(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	unlock := s.passthrough.locks.Lock(project)
	defer unlock()

	pending, err := s.passthrough.pending(project)
	if err != nil {
		return nil, err
	}
	if err := ClearPendingPassthrough(s.passthrough.ident, project); err != nil {
		return nil, status.Errorf(codes.Internal, "clear pending: %v", err)
	}
	daemonlog.Infof(ctx, "passthrough: %s: denied the guest's request", project)
	return &hostv1.PassthroughDenyResponse{Reason: pending.Reason}, nil
}

// PassthroughClose closes project's passthrough window, restoring the
// restricted mode and cancelling its expiry. With no window open it
// changes nothing.
func (s *hostService) PassthroughClose(ctx context.Context, req *hostv1.PassthroughCloseRequest) (*hostv1.PassthroughCloseResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidProjectName(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	// Not the project lock: see egressWindowLocks.
	unlock := egressWindowLocks.Lock(project)
	defer unlock()

	if _, open := egressPassthroughState.get(project); !open {
		return &hostv1.PassthroughCloseResponse{WasOpen: false}, nil
	}
	policyAuthority.SetMode(project, ModeRestricted)
	egressPassthroughState.del(project)
	daemonlog.Infof(ctx, "passthrough: %s: closed", project)
	return &hostv1.PassthroughCloseResponse{WasOpen: true}, nil
}

// EgressStatus answers whether project's passthrough window is open,
// and until when.
func (s *hostService) EgressStatus(_ context.Context, req *hostv1.EgressStatusRequest) (*hostv1.EgressStatusResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidProjectName(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	entry, open := egressPassthroughState.get(project)
	if !open {
		return &hostv1.EgressStatusResponse{Policy: "restricted"}, nil
	}
	return &hostv1.EgressStatusResponse{Policy: "passthrough", PassthroughExpiresAt: timestamppb.New(entry.expiresAt)}, nil
}

// Denials answers the requests project's allow-list rejected, most
// rejected first. None is the usual state: nothing rejected yet, or the
// allow-list was just replaced.
func (s *hostService) Denials(_ context.Context, req *hostv1.DenialsRequest) (*hostv1.DenialsResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidProjectName(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	snap := policyAuthority.SnapshotDenials(project)
	out := make([]*hostv1.Denial, 0, len(snap))
	for _, d := range snap {
		out = append(out, &hostv1.Denial{
			Host:      d.Host,
			Path:      d.Path,
			Method:    d.Method,
			Count:     int64(d.Count),
			FirstSeen: timestamppb.New(d.FirstSeen),
			LastSeen:  timestamppb.New(d.LastSeen),
		})
	}
	return &hostv1.DenialsResponse{Denials: out}, nil
}

// windowVerb says whether an open created the window or renewed the one
// already open.
func windowVerb(wasOpen bool) string {
	if wasOpen {
		return "renewed"
	}
	return "opened"
}

// pending is project's pending guest request, or the refusal that it
// has none.
func (pw *passthroughWindows) pending(project string) (*PendingPassthroughRequest, error) {
	pending, ok, err := ReadPendingPassthrough(pw.ident, project)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read pending: %v", err)
	}
	if !ok {
		return nil, status.Errorf(codes.FailedPrecondition, "no pending passthrough request for %q", project)
	}
	return pending, nil
}

// openPassthroughWindow opens name's passthrough window for
// requestedSeconds, or renews the open one, for PassthroughOpen and
// PassthroughApprove. The caller must already hold locks.Lock(name).
//
// requestedSeconds must be positive — callers validate at their entry
// point and refuse the request there. A non-positive value here is a
// programmer error (a caller forgot the check), and panics: silently
// substituting a default the operator did not authorize would let a
// short surprise window fire — the class of bug this contract exists
// to prevent.
func openPassthroughWindow(name string, requestedSeconds int) (wasOpen bool, expiresSeconds int) {
	if requestedSeconds <= 0 {
		panic(fmt.Sprintf("openPassthroughWindow: requestedSeconds must be positive, got %d — caller failed to validate", requestedSeconds))
	}
	unlock := egressWindowLocks.Lock(name)
	defer unlock()
	_, wasOpen = egressPassthroughState.get(name)
	policyAuthority.SetMode(name, ModePassthrough)

	dur := time.Duration(requestedSeconds) * time.Second
	egressPassthroughState.put(name, time.Now().Add(dur))
	armPassthroughRestoreTimer(name, dur)
	return wasOpen, int(dur / time.Second)
}

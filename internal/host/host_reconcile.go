package host

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/projectname"
	"github.com/mdubb86/devm/internal/reconcile"
	"github.com/mdubb86/devm/internal/wire"
)

// applyLocked takes the project lock and, under it, reconciles name and
// respawns iron-proxy for the egress changes the reconcile applied, at
// projectIP, the operator's address for name. revived is whether that
// respawn found iron-proxy not running. The respawn's warnings join the
// reconcile's.
func (rc *reconciler) applyLocked(ctx context.Context, name, macCwd, projectIP string, keys projectSSHKeys) (res reconcileResult, revived bool, err error) {
	unlock, err := rc.lockForReconcile(name)
	if err != nil {
		return reconcileResult{}, false, err
	}
	defer unlock()
	res, err = rc.reconcileLocked(ctx, name, macCwd, keys)
	if err != nil || len(res.AppliedIronProxy) == 0 {
		return res, false, err
	}
	applied, err := rc.ironProxy.applyIronProxyLocked(ctx, applyIronProxyRequest{
		Name:         name,
		MacCwd:       macCwd,
		ProjectIP:    projectIP,
		RecordOrigin: appliedOrigin(res.AppliedIronProxy),
	})
	if err != nil {
		return reconcileResult{}, false, fmt.Errorf("apply iron-proxy: %w", err)
	}
	// The respawn installs the approved routes again, so a hostname
	// the reconcile's own install was refused is refused again, with
	// the same warning.
	for _, w := range applied.Warnings {
		if !slices.Contains(res.Warnings, w) {
			res.Warnings = append(res.Warnings, w)
		}
	}
	return res, applied.Revived, nil
}

// ReconcileProject applies the project's approved config to its VM and
// reports what it applied and what is left (reconciler.run). A refusal
// the user resolves is FailedPrecondition, with the text to show.
func (s *hostService) ReconcileProject(ctx context.Context, req *hostv1.ReconcileProjectRequest) (*hostv1.ReconcileProjectResponse, error) {
	// The name reaches mutagen session selectors (a live volume or repo
	// change), where a ',' or '=' would widen what they match.
	// Every answer carries the settle revision, read once the reconcile
	// has made its last write: each write publishes its record before
	// it returns (watchHub).
	if err := projectname.ValidSessionProject(req.GetProject()); err != nil {
		return nil, s.watch.settledStatus(status.Error(codes.InvalidArgument, err.Error()))
	}
	if err := checkMacCwd(req.GetMacCwd()); err != nil {
		return nil, s.watch.settledStatus(err)
	}
	if err := checkProjectIP(req.GetProjectIp()); err != nil {
		return nil, s.watch.settledStatus(err)
	}
	resp, err := s.reconciler.run(ctx, req.GetProject(), req.GetMacCwd(), req.GetProjectIp())
	if err != nil {
		return nil, s.watch.settledStatus(opStatus(err))
	}
	resp.SettledRevision = s.watch.revision()
	return resp, nil
}

// run reconciles name, whose Mac folder is macCwd and whose address is
// projectIP: it applies the live changes, respawns iron-proxy for the
// egress ones, and reports what only a restart or a recreate applies,
// with the guest's terminal sessions a recreate would hang up. The diff
// and the respawn share one hold of the project lock, so no stop or
// teardown comes between them.
func (rc *reconciler) run(ctx context.Context, name, macCwd, projectIP string) (*hostv1.ReconcileProjectResponse, error) {
	keys, err := ensureProjectSSHKeys(rc.cfg, name)
	if err != nil {
		return nil, err
	}
	res, revived, err := rc.applyLocked(ctx, name, macCwd, projectIP, keys)
	if err != nil {
		return nil, err
	}
	warnings := res.Warnings

	resp := &hostv1.ReconcileProjectResponse{
		Applied:           reconcileChanges(res.Applied, reconcile.Change.Summary),
		AppliedIronProxy:  reconcileChanges(res.AppliedIronProxy, reconcile.Change.EgressSummary),
		IronProxyRevived:  revived,
		Pending:           reconcileChanges(res.Pending, reconcile.Change.Summary),
		Warnings:          warnings,
		CrossWiredAddress: res.CrossWiredAddress,
	}
	switch res.SandboxState {
	case "running":
		resp.SandboxState = hostv1.SandboxState_SANDBOX_STATE_RUNNING
	case "stopped":
		resp.SandboxState = hostv1.SandboxState_SANDBOX_STATE_STOPPED
	case "absent":
		resp.SandboxState = hostv1.SandboxState_SANDBOX_STATE_ABSENT
	default:
		return nil, fmt.Errorf("reconcile of %s found the VM in unknown state %q", name, res.SandboxState)
	}

	var restart, teardown []reconcile.Change
	for _, c := range res.TeardownRequired {
		if c.Bucket() == reconcile.BucketRestartVM {
			restart = append(restart, c)
		} else {
			teardown = append(teardown, c)
		}
	}
	resp.RestartRequired = reconcileChanges(restart, reconcile.Change.Summary)
	resp.RecreateRequired = reconcileChanges(teardown, reconcile.Change.Summary)
	switch reconcile.RecreateFlavor(res.TeardownRequired) {
	case reconcile.FlavorRestartVM:
		resp.RecreateReason = hostv1.RecreateReason_RECREATE_REASON_RESTART.Enum()
	case reconcile.FlavorTeardownVM:
		resp.RecreateReason = hostv1.RecreateReason_RECREATE_REASON_TEARDOWN.Enum()
	}

	running := resp.SandboxState == hostv1.SandboxState_SANDBOX_STATE_RUNNING
	// The sessions are what the recreate prompt warns it hangs up; they
	// do not decide anything, so a failed listing leaves them out.
	if resp.RecreateReason != nil && running {
		sessions, err := probeGuestSessions(ctx, rc.guest, name)
		if err != nil {
			daemonlog.Errorf(ctx, "reconcile: %s: list the guest's sessions (continuing without them): %v", name, err)
		}
		resp.Sessions = sessions
	}
	if running {
		if sock, ok := softnetState.get(name); ok {
			resp.SoftnetDrift = softnetDriftProto(softnetDrift(name, sock, macCwd))
		}
	}

	daemonlog.Infof(ctx, "reconcile: %s: %s; %d applied, %d by iron-proxy, %d pending, %d need a restart, %d need a recreate",
		name, res.SandboxState, len(resp.Applied), len(resp.AppliedIronProxy), len(resp.Pending), len(resp.RestartRequired), len(resp.RecreateRequired))
	return resp, nil
}

// appliedOrigin is the origin the reconcile's live apply set the guest
// checkout to, which the iron-proxy respawn records once iron-proxy
// runs with it; nil when the reconcile applied no origin change.
func appliedOrigin(changes []reconcile.Change) *string {
	for _, c := range changes {
		if c.Kind == reconcile.KindOriginChange {
			return &c.New
		}
	}
	return nil
}

// reconcileChanges is changes as the reconcile report shows them, each
// described by summary.
func reconcileChanges(changes []reconcile.Change, summary func(reconcile.Change) string) []*hostv1.ReconcileChange {
	out := make([]*hostv1.ReconcileChange, 0, len(changes))
	for _, c := range changes {
		out = append(out, &hostv1.ReconcileChange{
			Kind:    c.Kind.Name(),
			Service: nonEmpty(c.Service),
			Key:     nonEmpty(c.Key),
			Old:     nonEmpty(c.Old),
			New:     nonEmpty(c.New),
			Summary: summary(c),
		})
	}
	return out
}

// nonEmpty is s, or nil when s is empty: a change leaves the fields
// its kind has no use for empty.
func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func softnetDriftProto(d *wire.SoftnetDriftInfo) *hostv1.SoftnetDrift {
	if d == nil {
		return nil
	}
	return &hostv1.SoftnetDrift{LocalSha: d.LocalSHA, RemoteSha: nonEmpty(d.RemoteSHA), Message: d.Message}
}

// opStatus is a project operation's error as a gRPC status: a refusal
// the user resolves (*ConflictError, *PreconditionError) is
// FailedPrecondition carrying the text to show, *BadRequestError is
// InvalidArgument, and anything else is Internal.
func opStatus(err error) error {
	var conflict *ConflictError
	var precondition *PreconditionError
	var badRequest *BadRequestError
	switch {
	case errors.Is(err, errApproveRequired):
		return status.Error(codes.FailedPrecondition, approveRequiredMessage(err))
	case errors.As(err, &conflict):
		return status.Error(codes.FailedPrecondition, conflict.Err.Error())
	case errors.As(err, &precondition):
		return status.Error(codes.FailedPrecondition, precondition.Err.Error())
	case errors.As(err, &badRequest):
		return status.Error(codes.InvalidArgument, badRequest.Err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}

// userRefusal reports whether err is one the user resolves: opStatus
// gives it a code other than Internal.
func userRefusal(err error) bool {
	return status.Code(opStatus(err)) != codes.Internal
}

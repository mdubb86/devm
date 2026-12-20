package host

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectname"
	"github.com/mdubb86/devm/internal/reconcile"
	"github.com/mdubb86/devm/internal/schema"
)

// approvals reviews and records the approval of projects' config files:
// devm.yaml, devm.me.yaml, devm.sh and devm.me.sh, with the folder's
// git origin. See docs/superpowers/specs/2026-08-31-devm-approve-gate-design.md.
type approvals struct {
	ident identity.Config
	// cache's approve state is updated with each approval.
	cache *StateCache
	locks *ProjectLocks
}

// ApproveReview is what `devm approve` shows of the project's config
// files in mac_cwd, the folder it runs in, against their approval.
func (s *hostService) ApproveReview(ctx context.Context, req *hostv1.ApproveReviewRequest) (*hostv1.ApproveReviewResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidID(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := checkMacCwd(req.GetMacCwd()); err != nil {
		return nil, err
	}
	return s.approvals.review(ctx, project, req.GetMacCwd())
}

// Approve approves the project's config files in mac_cwd as the user
// reviewed them: the request's hashes and origin are ApproveReview's
// current ones, and the host approves those bytes or nothing.
func (s *hostService) Approve(ctx context.Context, req *hostv1.ApproveRequest) (*hostv1.ApproveResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidID(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := checkMacCwd(req.GetMacCwd()); err != nil {
		return nil, err
	}
	if req.GetDevmSha() == "" || req.GetMeSha() == "" || req.GetScriptSha() == "" || req.GetMeScriptSha() == "" {
		return nil, status.Error(codes.InvalidArgument, "approve: body must carry the reviewed hashes of all four config files")
	}
	return s.approvals.approve(ctx, req)
}

// review is project's review in macCwd.
func (a *approvals) review(ctx context.Context, project, macCwd string) (*hostv1.ApproveReviewResponse, error) {
	if err := a.checkFolder("approve-state", project, macCwd); err != nil {
		return nil, err
	}
	current, err := readApproveFiles("approve-state", macCwd)
	if err != nil {
		return nil, err
	}
	snap, hasSnap, err := approve.NewStore(a.ident).Read(project)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "approve-state: read snapshot: %v", err)
	}
	// A name with no approval of its own in a folder whose project
	// was torn down (a rename) is reviewed against what was last
	// approved there. It stays diverged until approved under this
	// name.
	fromFolder := false
	if !hasSnap {
		if snap, fromFolder, err = FolderLastApproval(a.ident, macCwd); err != nil {
			return nil, status.Errorf(codes.Internal, "approve-state: folder's last approval: %v", err)
		}
	}
	currentOrigin, err := approvalOrigin(macCwd, current)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "approve-state: %v", err)
	}
	resp := &hostv1.ApproveReviewResponse{
		Project:             project,
		CurrentDevmSha:      approve.HashFile(current.DevmYAML),
		CurrentMeSha:        approve.HashFile(current.MeYAML),
		CurrentScriptSha:    approve.HashFile(current.DevmSH),
		CurrentMeScriptSha:  approve.HashFile(current.DevmMeSH),
		CurrentOrigin:       currentOrigin,
		ApprovedDevmSha:     "absent",
		ApprovedMeSha:       "absent",
		ApprovedScriptSha:   "absent",
		ApprovedMeScriptSha: "absent",
		Diverged:            true,
	}
	if hasSnap || fromFolder {
		resp.ApprovedDevmSha = approve.HashFile(snap.DevmYAML)
		resp.ApprovedMeSha = approve.HashFile(snap.MeYAML)
		resp.ApprovedScriptSha = approve.HashFile(snap.DevmSH)
		resp.ApprovedMeScriptSha = approve.HashFile(snap.DevmMeSH)
		resp.ApprovedOrigin = snap.Origin
	}
	// Nothing approved under this name yet is diverged whatever the
	// folder last approved.
	if hasSnap {
		resp.Diverged = resp.CurrentDevmSha != resp.ApprovedDevmSha ||
			resp.CurrentMeSha != resp.ApprovedMeSha ||
			resp.CurrentScriptSha != resp.ApprovedScriptSha ||
			resp.CurrentMeScriptSha != resp.ApprovedMeScriptSha ||
			!sameOrigin(currentOrigin, snap.Origin)
		resp.ApprovedSince = timestamppb.New(snap.Manifest.Timestamp)
		resp.ApprovedSource = proto.String(snap.Manifest.Source)
		reportApproval(a.ident, project, macCwd, snap, resp)
	}
	if resp.Diverged {
		// With nothing approved, every file is reviewed whole.
		var approved approve.Snapshot
		if hasSnap || fromFolder {
			approved = snap
		}
		resp.Sections, resp.Summary = approveReview([]reviewFile{
			{"devm.yaml", approved.DevmYAML, current.DevmYAML},
			{"devm.me.yaml", approved.MeYAML, current.MeYAML},
			{"devm.sh", approved.DevmSH, current.DevmSH},
			{"devm.me.sh", approved.DevmMeSH, current.DevmMeSH},
			// The folder's git origin is the URL a `repos:` entry
			// with no `url:` clones from and sends its secret to;
			// it is approved with the files. The guest can rewrite
			// it, so it is shown, and checked, as one of them.
			{"git origin (repos entry with no url:)", originLine(resp.ApprovedOrigin), originLine(currentOrigin)},
		})
	}
	if meta, ok, err := ReadLastProposal(a.ident, project); err != nil {
		daemonlog.Errorf(ctx, "approve-state: read last-proposal for %s: %v", project, err)
	} else if ok {
		if resp.Proposal, err = proposalMessage(meta); err != nil {
			daemonlog.Errorf(ctx, "approve-state: last-proposal for %s: %v", project, err)
		}
	}
	return resp, nil
}

// approve records the approval of req's files, as reviewed. A caller
// that gave up while it waited for the project lock (a start can hold
// it for minutes) approves nothing.
func (a *approvals) approve(ctx context.Context, req *hostv1.ApproveRequest) (*hostv1.ApproveResponse, error) {
	project, macCwd := req.GetProject(), req.GetMacCwd()
	// The project lock orders this write against every start,
	// reconcile and adopt, which read the store under the same lock,
	// so none of them sees half of one approval and half of another.
	unlock := a.locks.Lock(project)
	defer unlock()
	if err := callerGone(ctx, "approve", project); err != nil {
		return nil, err
	}

	// Approving a name the guest wrote into devm.yaml for a folder
	// that belongs to another project would hand that name the
	// folder's next start; approving from another checkout of a
	// project would approve that checkout's files for it.
	if err := a.checkFolder("approve", project, macCwd); err != nil {
		return nil, err
	}
	current, err := readApproveFiles("approve", macCwd)
	if err != nil {
		return nil, err
	}
	// The user approved what they were shown. A file rewritten since
	// (the guest can write all four through the config sync) is not
	// approved by that answer.
	origin, err := approvalOrigin(macCwd, current)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "approve: %v", err)
	}
	if approve.HashFile(current.DevmYAML) != req.GetDevmSha() ||
		approve.HashFile(current.MeYAML) != req.GetMeSha() ||
		approve.HashFile(current.DevmSH) != req.GetScriptSha() ||
		approve.HashFile(current.DevmMeSH) != req.GetMeScriptSha() ||
		!sameOrigin(origin, req.Origin) {
		return nil, status.Error(codes.FailedPrecondition, approveChangedMessage)
	}
	// The folder belongs to the name approved in it. Bound before the
	// approval is written, so a failed bind leaves nothing approved;
	// a bound folder with no approval only refuses to start.
	if err := BindFolder(a.ident, project, macCwd, DaemonFolderSkip); err != nil {
		return nil, status.Errorf(codes.Internal, "approve: bind the folder: %v", err)
	}
	if err := approve.NewStore(a.ident).Write(project, current.DevmYAML, current.MeYAML, current.DevmSH, current.DevmMeSH, origin, "user"); err != nil {
		return nil, status.Errorf(codes.Internal, "approve: write snapshot: %v", err)
	}

	if err := ClearLastProposal(a.ident, project); err != nil {
		daemonlog.Errorf(ctx, "approve: clear last-proposal for %s: %v", project, err)
	}

	// The row is filled the same way the watchdog's approve check
	// derives it (approveStateSummaryFromDisk), so its next pass finds
	// no drift. A project the daemon does not track has no row, so
	// this writes nothing; approve.Store holds the approval and the
	// next startVM fills the row from it.
	summary, err := approveStateSummaryFromDisk(a.ident, project, macCwd)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "approve: snapshot written, but reading it back for the status cache failed: %v", err)
	}
	a.cache.SetApproveState(project, summary)
	daemonlog.Infof(ctx, "approve: %s: approved the files in %s", project, macCwd)

	resp := &hostv1.ApproveResponse{}
	if _, err := config.Parse(macCwd, current); err != nil {
		resp.ApprovedConfigError = proto.String(err.Error())
	}
	return resp, nil
}

// checkFolder refuses macCwd when it belongs to another project, or
// project to another folder: the files reviewed and approved are the
// ones in the folder `devm approve` runs in.
func (a *approvals) checkFolder(route, project, macCwd string) error {
	var refusal folderRefusal
	if err := CheckFolderBinding(a.ident, project, macCwd, DaemonFolderSkip); errors.As(err, &refusal) {
		return status.Error(codes.FailedPrecondition, refusal.Error())
	} else if err != nil {
		return status.Errorf(codes.Internal, "%s: folder binding: %v", route, err)
	}
	return nil
}

// readApproveFiles reads the config files in macCwd. One devm will not
// read (config.ErrRefusedConfigFile) is the user's to fix.
func readApproveFiles(route, macCwd string) (schema.ConfigFiles, error) {
	current, err := config.ReadFiles(macCwd)
	if errors.Is(err, config.ErrRefusedConfigFile) {
		return schema.ConfigFiles{}, status.Error(codes.FailedPrecondition, err.Error())
	}
	if err != nil {
		return schema.ConfigFiles{}, status.Errorf(codes.Internal, "%s: %v", route, err)
	}
	return current, nil
}

// reportApproval sets on resp what the host says of project's approval
// snap, in macCwd, from the approved snapshot and the applied baseline;
// the working copy plays no part. ApprovedConfigError is set when the
// approved devm.yaml (with devm.me.yaml) does not parse. PendingChanges
// counts the approval's changes against the baseline, and is left unset
// without a baseline (nothing applied yet) or when the approval does
// not parse; PendingError is set when they could not be counted.
func reportApproval(cfg identity.Config, project, macCwd string, snap approve.Snapshot, resp *hostv1.ApproveReviewResponse) {
	approved, err := config.Parse(macCwd, snapshotFiles(snap))
	if err != nil {
		resp.ApprovedConfigError = proto.String(err.Error())
		return
	}
	baseline, err := ReadStateSnapshot(cfg, project)
	if err != nil {
		resp.PendingError = proto.String(fmt.Sprintf("read the applied baseline: %v", err))
		return
	}
	if baseline == nil {
		return
	}
	// Observing, not converging: no bundle fingerprint, so bundle drift
	// is not counted, and no secret values are resolved.
	changes, err := reconcile.ComputeAllChanges(baseline.Cfg, approved, macCwd, cfg.RuntimeDir(), baseline.TemplateContents, nil, nil, "", "")
	if err != nil {
		resp.PendingError = proto.String(err.Error())
		return
	}
	pending := &hostv1.PendingChanges{}
	for _, c := range changes {
		if c.Bucket() == reconcile.BucketLive {
			pending.Live++
		} else {
			pending.Recreate++
		}
	}
	resp.PendingChanges = pending
}

// proposalMessage is the guest's last proposal m as the review carries
// it.
func proposalMessage(m *ProposalMetadata) (*hostv1.ProposalMetadata, error) {
	recorded, err := time.Parse(time.RFC3339, m.Timestamp)
	if err != nil {
		return nil, fmt.Errorf("its timestamp: %w", err)
	}
	out := &hostv1.ProposalMetadata{Timestamp: timestamppb.New(recorded), Source: m.Source, Kinds: m.Kinds}
	if m.Cwd != "" {
		out.Cwd = proto.String(m.Cwd)
	}
	if m.Branch != "" {
		out.Branch = proto.String(m.Branch)
	}
	if m.Reason != "" {
		out.Reason = proto.String(m.Reason)
	}
	return out, nil
}

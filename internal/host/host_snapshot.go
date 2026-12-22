package host

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/projectname"
	"github.com/mdubb86/devm/internal/snapshot"
	"github.com/mdubb86/devm/internal/wire"
)

// SnapshotCreate captures the project's entry. The Mac's capture waits
// for another capture or restore of the entry to finish.
func (s *hostService) SnapshotCreate(ctx context.Context, req *hostv1.SnapshotCreateRequest) (*hostv1.SnapshotCreateResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidProjectName(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	meta, err := s.snapshots.create(ctx, project, req.GetEntry(), wire.SnapshotSource(req.GetSource()), false)
	if err != nil {
		return nil, snapshotStatus(err)
	}
	return &hostv1.SnapshotCreateResponse{Meta: snapshotMetaProto(meta)}, nil
}

// SnapshotRestore replays the project's entry from an archive, refused
// while a start of the project runs.
func (s *hostService) SnapshotRestore(ctx context.Context, req *hostv1.SnapshotRestoreRequest) (*hostv1.SnapshotRestoreResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidProjectName(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if s.reg.startActive(project) {
		return nil, status.Error(codes.FailedPrecondition, StartRunningRefusal(project))
	}
	restored, err := s.snapshots.restore(ctx, project, req.GetEntry(), req.GetTs(), req.GetForce(), false)
	if err != nil {
		return nil, snapshotStatus(err)
	}
	return &hostv1.SnapshotRestoreResponse{Restored: restored}, nil
}

// SnapshotList lists the project's archives.
func (s *hostService) SnapshotList(_ context.Context, req *hostv1.SnapshotListRequest) (*hostv1.SnapshotListResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidProjectName(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	// An empty entry to the shared call means every entry; one the
	// request sets must name one.
	if req.Entry != nil && req.GetEntry() == "" {
		return nil, status.Error(codes.InvalidArgument, "entry, when set, must name an entry")
	}
	metas, err := s.snapshots.list(project, req.GetEntry())
	if err != nil {
		return nil, snapshotStatus(err)
	}
	resp := &hostv1.SnapshotListResponse{Metas: make([]*hostv1.SnapshotMeta, 0, len(metas))}
	for _, m := range metas {
		resp.Metas = append(resp.Metas, snapshotMetaProto(m))
	}
	return resp, nil
}

// SnapshotPrune removes all but the newest archives of the project's
// entry.
func (s *hostService) SnapshotPrune(ctx context.Context, req *hostv1.SnapshotPruneRequest) (*hostv1.SnapshotPruneResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidProjectName(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	removed, err := s.snapshots.prune(ctx, project, req.GetEntry(), int(req.GetKeep()))
	if err != nil {
		return nil, snapshotStatus(err)
	}
	return &hostv1.SnapshotPruneResponse{Removed: removed}, nil
}

// SnapshotShow is the meta of one archive of the project's entry.
func (s *hostService) SnapshotShow(_ context.Context, req *hostv1.SnapshotShowRequest) (*hostv1.SnapshotShowResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidProjectName(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	meta, err := s.snapshots.show(project, req.GetEntry(), req.GetTs())
	if err != nil {
		return nil, snapshotStatus(err)
	}
	return &hostv1.SnapshotShowResponse{Meta: snapshotMetaProto(meta)}, nil
}

// SnapshotClear removes every archive of the project's entry.
func (s *hostService) SnapshotClear(ctx context.Context, req *hostv1.SnapshotClearRequest) (*hostv1.SnapshotClearResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidProjectName(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	removed, err := s.snapshots.clear(ctx, project, req.GetEntry())
	if err != nil {
		return nil, snapshotStatus(err)
	}
	return &hostv1.SnapshotClearResponse{Removed: int32(removed)}, nil
}

// snapshotStatus is the host's status for a snapshot call's failure: a
// refusal with its code, anything else Internal.
func snapshotStatus(err error) error {
	var refused *snapshotCallError
	if errors.As(err, &refused) {
		return status.Error(refused.hostCode, refused.text)
	}
	return status.Error(codes.Internal, err.Error())
}

// snapshotMetaProto is m on the wire. A path-mode meta records whether
// its captured path was a directory; a stream-mode one has neither.
func snapshotMetaProto(m snapshot.Meta) *hostv1.SnapshotMeta {
	out := &hostv1.SnapshotMeta{
		ExitCode:    int32(m.ExitCode),
		DurationMs:  m.DurationMs,
		SizeBytes:   m.SizeBytes,
		Ts:          m.TS,
		HookName:    m.HookName,
		ArchiveName: m.ArchiveName,
		Source:      string(m.Source),
		Mode:        nonEmpty(string(m.Mode)),
		Status:      nonEmpty(string(m.Status)),
		Orphan:      m.Orphan,
		InvalidName: m.InvalidName,
	}
	if m.CapturedPath != "" {
		out.CapturedPath = proto.String(m.CapturedPath)
		out.IsDir = proto.Bool(m.IsDir)
	}
	return out
}

package host

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectname"
)

// VolumeList reports a project's repos and volumes as its approved
// config declares them (volumeLister.list), saying first when it waits
// for the project's lock.
func (s *hostService) VolumeList(req *hostv1.VolumeListRequest, stream hostv1.HostService_VolumeListServer) error {
	if err := projectname.ValidID(req.GetProject()); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if err := checkMacCwd(req.GetMacCwd()); err != nil {
		return err
	}
	ctx := stream.Context()
	volumes, err := s.volumes.list(ctx, req.GetProject(), req.GetMacCwd(), func(text string) error {
		return stream.Send(&hostv1.VolumeListEvent{Event: &hostv1.VolumeListEvent_Waiting{Waiting: &hostv1.Waiting{Text: text}}})
	})
	if ctx.Err() != nil {
		return status.FromContextError(ctx.Err()).Err()
	}
	if err != nil {
		return opStatus(err)
	}
	return stream.Send(&hostv1.VolumeListEvent{Event: &hostv1.VolumeListEvent_Result{Result: &hostv1.VolumeListResponse{Volumes: volumes}}})
}

// volumeLister lists a project's repos and volumes with the size of
// each one's mirror on the host.
type volumeLister struct {
	ident identity.Config
	locks *ProjectLocks
}

// list reports name's repos and volumes, repos first, as the approved
// config at macCwd declares them: the labels, and so the mirrors, come
// from the approval, never the working copy, which is refused when it
// differs. It holds the project's lock, as every reader of the approve
// store does, only while it reads the approval: sizing a large mirror
// must not keep the project's start, stop or reconcile waiting.
func (vl *volumeLister) list(ctx context.Context, name, macCwd string, waiting func(text string) error) ([]*hostv1.Volume, error) {
	entities, err := vl.approvedEntities(name, macCwd, waiting)
	if err != nil {
		return nil, err
	}
	var out []*hostv1.Volume
	for _, e := range entities {
		v := &hostv1.Volume{Name: e.Name, Label: e.Label, Kind: hostv1.VolumeKind_VOLUME_KIND_VOLUME, GuestPath: e.GuestPath}
		if e.Repo {
			v.Kind = hostv1.VolumeKind_VOLUME_KIND_REPO
		}
		if e.Mirrored {
			dir := MirrorMacDir(vl.ident, name, e.Label)
			v.MacPath = proto.String(dir)
			if v.Bytes, v.SizeError, err = sizeOf(ctx, dir); err != nil {
				return nil, err
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// approvedEntities is name's repos and volumes as the approved config at
// macCwd declares them, read under the project's lock; waiting is told
// what holds it, when something does (ProjectLocks.LockWaiting).
func (vl *volumeLister) approvedEntities(name, macCwd string, waiting func(text string) error) ([]ConfigEntity, error) {
	unlock, err := vl.locks.LockWaiting(name, waiting)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := folderBindingError(CheckFolderBinding(vl.ident, name, macCwd, DaemonFolderSkip)); err != nil {
		return nil, err
	}
	approved, err := loadApprovedConfig(vl.ident, name, macCwd)
	if err := approvedConfigError(err); err != nil {
		return nil, err
	}
	return ConfigEntities(&approved, macCwd), nil
}

// sizeOf is dir's size, or, when it cannot be told, why (logged): a
// size short of a part that could not be read would understate what a
// purge deletes. err is only ctx ending, which ends the caller's call.
func sizeOf(ctx context.Context, dir string) (bytes *int64, sizeErr *string, err error) {
	n, err := dirSizeFn(ctx, dir)
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if err != nil {
		daemonlog.Errorf(ctx, "size: %s: %v (reporting the size unknown)", dir, err)
		return nil, proto.String(err.Error()), nil
	}
	return proto.Int64(n), nil, nil
}

// dirSizeFn is dirSize, held in a var so a test can run code while a
// size is taken.
var dirSizeFn = dirSize

// dirSize is the total byte count of the files under path, 0 when path
// does not exist (a mirror no start has made yet). Symlinks are not
// followed. A file or directory that goes away during the walk is
// left out: a running guest's sync changes the tree under it. Any
// other part that cannot be read fails it, as does ctx ending.
func dirSize(ctx context.Context, path string) (int64, error) {
	var total int64
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}

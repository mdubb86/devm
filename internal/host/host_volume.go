package host

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectname"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/volimage"
	"github.com/mdubb86/devm/internal/wire"
)

// VolumeList reports a project's repos and volumes as its approved
// config declares them, then its orphaned images (volumeLister.list),
// saying first when it waits for the project's lock.
func (s *hostService) VolumeList(req *hostv1.VolumeListRequest, stream hostv1.HostService_VolumeListServer) error {
	if err := projectname.ValidProjectName(req.GetProject()); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if err := checkMacCwd(req.GetMacCwd()); err != nil {
		return err
	}
	ctx := daemonlog.WithProject(stream.Context(), req.GetProject())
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

// VolumeRemove deletes one of a project's orphaned images
// (volumeLister.remove).
func (s *hostService) VolumeRemove(ctx context.Context, req *hostv1.VolumeRemoveRequest) (*hostv1.VolumeRemoveResponse, error) {
	if err := projectname.ValidProjectName(req.GetProject()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := checkMacCwd(req.GetMacCwd()); err != nil {
		return nil, err
	}
	if !schema.ValidVolumeName(req.GetName()) {
		return nil, status.Errorf(codes.InvalidArgument, "%q is not a valid repo or volume name", req.GetName())
	}
	ctx = daemonlog.WithProject(ctx, req.GetProject())
	freed, err := s.volumes.remove(ctx, req.GetProject(), req.GetMacCwd(), req.GetName())
	var missing *noVolumeImageError
	if errors.As(err, &missing) {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	if err != nil {
		return nil, opStatus(err)
	}
	return &hostv1.VolumeRemoveResponse{FreedBytes: freed}, nil
}

// noVolumeImageError is a remove of a name the project has no image
// of.
type noVolumeImageError struct{ Name string }

func (e *noVolumeImageError) Error() string {
	return fmt.Sprintf("volume %s has no image", e.Name)
}

// volumeLister lists a project's volume images against its config and
// removes the orphaned ones.
type volumeLister struct {
	ident identity.Config
	locks *ProjectLocks
}

// list reports name's repos and volumes as the approved config at
// macCwd declares them, repos first, each with its image's size and use
// (the declared size, and no use, before a start has made the image),
// then the images no entry declares, marked orphaned. Each is attached
// when the boot record says the VM has it (attachedNames). The declared entries come from
// the approval, never the working copy, which is refused when it
// differs. It holds the project's lock, as every reader of the approve
// store and the image store does.
func (vl *volumeLister) list(ctx context.Context, name, macCwd string, waiting func(text string) error) ([]*hostv1.Volume, error) {
	unlock, err := vl.locks.LockWaiting(name, waiting)
	if err != nil {
		return nil, err
	}
	defer unlock()
	approved, err := vl.approvedConfig(name, macCwd)
	if err != nil {
		return nil, err
	}
	images, err := vl.images(name)
	if err != nil {
		return nil, err
	}
	byName := map[string]volimage.Image{}
	for _, img := range images {
		byName[img.Name] = img
	}
	attached, err := vl.attachedNames(name)
	if err != nil {
		return nil, err
	}
	var out []*hostv1.Volume
	for _, e := range ConfigEntities(&approved, macCwd) {
		v := &hostv1.Volume{
			Name:      e.Name,
			Kind:      hostv1.VolumeKind_VOLUME_KIND_VOLUME,
			GuestPath: proto.String(e.GuestPath),
			CapBytes:  volumeCapBytes(approved, e.Name),
			Attached:  slices.Contains(attached, e.Name),
		}
		if e.Repo {
			v.Kind = hostv1.VolumeKind_VOLUME_KIND_REPO
		}
		if img, ok := byName[e.Name]; ok {
			v.CapBytes = img.CapBytes
			v.AllocatedBytes = proto.Int64(img.AllocatedBytes)
		}
		out = append(out, v)
	}
	declared := approved.VolumeNames()
	for _, img := range images {
		if slices.Contains(declared, img.Name) {
			continue
		}
		out = append(out, &hostv1.Volume{
			Name: img.Name, CapBytes: img.CapBytes, AllocatedBytes: proto.Int64(img.AllocatedBytes),
			Orphaned: true, Attached: slices.Contains(attached, img.Name),
		})
	}
	return out, nil
}

// remove deletes project's image called name and returns the disk space
// it took. It refuses a name the approved config at macCwd declares, a
// name with no image, and a name the VM was started with (attachedNames):
// the VM may have it attached until a stop clears the record.
func (vl *volumeLister) remove(ctx context.Context, project, macCwd, name string) (int64, error) {
	unlock := vl.locks.Lock(project)
	defer unlock()
	approved, err := vl.approvedConfig(project, macCwd)
	if err != nil {
		return 0, err
	}
	if slices.Contains(approved.VolumeNames(), name) {
		return 0, &PreconditionError{Err: fmt.Errorf("volume %s is still declared in devm.yaml; remove it there first", name)}
	}
	attached, err := vl.attachedNames(project)
	if err != nil {
		return 0, err
	}
	if slices.Contains(attached, name) {
		return 0, &PreconditionError{Err: errors.New(wire.VolumeAttachedRefusal(name))}
	}
	imgs, err := findVolumeImagesFn(vl.ident, project)
	if err != nil {
		return 0, err
	}
	if imgs == nil {
		return 0, &noVolumeImageError{Name: name}
	}
	img, ok, err := imgs.Get(name)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, &noVolumeImageError{Name: name}
	}
	if err := imgs.Remove(name); err != nil {
		return 0, err
	}
	daemonlog.Infof(ctx, "volumes: removed orphaned image %s (%d bytes freed)", name, img.AllocatedBytes)
	return img.AllocatedBytes, nil
}

// attachedNames is the repos and volumes project's VM may have
// attached: the disks the store recorded at its last `tart run`. The
// record is cleared only once a stop has brought the VM down, so it
// stands while the VM runs, and while the supervisor restarts one that
// crashed with the same disks; whether the VM runs right now is not
// asked. No record, or no images, means none: a VM devm did not start
// has none of its disks.
func (vl *volumeLister) attachedNames(project string) ([]string, error) {
	imgs, err := findVolumeImagesFn(vl.ident, project)
	if err != nil || imgs == nil {
		return nil, err
	}
	boot, _, err := imgs.Boot()
	if err != nil {
		return nil, fmt.Errorf("read the disks the VM was started with: %w", err)
	}
	names := make([]string, len(boot))
	for i, d := range boot {
		names[i] = d.Name
	}
	return names, nil
}

// approvedConfig is name's approved config, checked against the folder
// at macCwd. Its caller holds the project's lock.
func (vl *volumeLister) approvedConfig(name, macCwd string) (schema.Config, error) {
	if err := folderBindingError(CheckFolderBinding(vl.ident, name, macCwd, DaemonFolderSkip)); err != nil {
		return schema.Config{}, err
	}
	approved, err := loadApprovedConfig(vl.ident, name, macCwd)
	if err := approvedConfigError(err); err != nil {
		return schema.Config{}, err
	}
	return approved, nil
}

// images is name's volume images, none when no start has made its
// store yet.
func (vl *volumeLister) images(name string) ([]volimage.Image, error) {
	imgs, err := findVolumeImagesFn(vl.ident, name)
	if err != nil || imgs == nil {
		return nil, err
	}
	return imgs.List()
}

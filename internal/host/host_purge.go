package host

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectname"
	"github.com/mdubb86/devm/internal/schema"
)

// PurgePlan lists every project directory on the host, each one either
// to purge or kept with the reason (purger.plan).
func (s *hostService) PurgePlan(ctx context.Context, _ *hostv1.PurgePlanRequest) (*hostv1.PurgePlanResponse, error) {
	items, err := s.purger.plan(ctx)
	if ctx.Err() != nil {
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &hostv1.PurgePlanResponse{Items: items}, nil
}

// Purge deletes the named projects' directories, after checking each
// one may still be purged (purger.purge).
func (s *hostService) Purge(ctx context.Context, req *hostv1.PurgeRequest) (*hostv1.PurgeResponse, error) {
	projects := slices.Sorted(slices.Values(req.GetProjects()))
	if len(projects) == 0 {
		return nil, status.Error(codes.InvalidArgument, "projects required")
	}
	for i, p := range projects {
		if !isProjectDirName(p) {
			return nil, status.Errorf(codes.InvalidArgument, "%q is not a project directory", p)
		}
		if i > 0 && projects[i-1] == p {
			return nil, status.Errorf(codes.InvalidArgument, "%q is named twice", p)
		}
	}
	purged, err := s.purger.purge(ctx, projects)
	if err != nil {
		return nil, opStatus(err)
	}
	return &hostv1.PurgeResponse{Purged: purged}, nil
}

// vmNamer names the VMs on the host.
type vmNamer interface {
	vmNames(ctx context.Context) ([]string, error)
}

// purger finds and deletes the directories of projects that are gone:
// no VM, no baseline, and no start or stop running.
type purger struct {
	ident identity.Config
	reg   *StartStopRegistry
	locks *ProjectLocks
	vms   vmNamer
}

// isProjectDirName reports whether name, an entry directly under the
// runtime directory, can be a project's directory: devm's own
// directories there are the names no project may take.
func isProjectDirName(name string) bool {
	return projectname.ValidID(name) == nil && !strings.HasPrefix(name, ".") && !schema.ReservedProjectIDs[name]
}

// projectDirs lists, sorted, the project directories under the runtime
// directory.
func (p *purger) projectDirs() ([]string, error) {
	entries, err := os.ReadDir(p.ident.RuntimeDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the runtime directory: %w", err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && isProjectDirName(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// vmSet is the names of the host's VMs.
func (p *purger) vmSet(ctx context.Context) (map[string]bool, error) {
	names, err := p.vms.vmNames(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the VMs: %w", err)
	}
	set := map[string]bool{}
	for _, n := range names {
		set[n] = true
	}
	return set, nil
}

// keepReason says why project's directory is kept, or "" when it may be
// purged. A first start's directory has no VM or baseline until the
// start gets that far, so a running start or stop keeps it too.
func (p *purger) keepReason(project string, vms map[string]bool) (string, error) {
	reason, err := p.onDiskKeepReason(project, vms)
	if err != nil || reason != "" {
		return reason, err
	}
	return p.reg.busyReason(project), nil
}

// onDiskKeepReason is keepReason without the running starts and stops:
// the VM, or the state file.
func (p *purger) onDiskKeepReason(project string, vms map[string]bool) (string, error) {
	if vms[project] {
		return "VM still exists", nil
	}
	_, err := os.Stat(filepath.Join(StateDir(p.ident), project+".json"))
	if err == nil {
		return "state file exists", nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("check the state file of %s: %w", project, err)
	}
	return "", nil
}

// plan lists every project directory, sorted, each one to purge with
// its size or kept with the reason.
func (p *purger) plan(ctx context.Context) ([]*hostv1.PurgeItem, error) {
	projects, err := p.projectDirs()
	if err != nil || len(projects) == 0 {
		return nil, err
	}
	vms, err := p.vmSet(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]*hostv1.PurgeItem, 0, len(projects))
	for _, project := range projects {
		reason, err := p.keepReason(project, vms)
		if err != nil {
			return nil, err
		}
		item := &hostv1.PurgeItem{Project: project}
		if reason != "" {
			item.Reason = proto.String(reason)
		} else {
			if item.Bytes, item.SizeError, err = sizeOf(ctx, projectRuntimeDir(p.ident, project)); err != nil {
				return nil, err
			}
			item.Images, item.ImagesError = p.imagesOf(daemonlog.WithProject(ctx, project), project)
		}
		items = append(items, item)
	}
	return items, nil
}

// purge deletes the directories of projects, sorted and each named
// once, and returns them. It holds each project's lock and checks again
// that each may be purged: one that may not, or whose directory is
// gone, refuses the whole call and nothing is deleted. The check for a
// running start or stop and the purge's registration are one step
// (beginPurge), so no start begins, writing its record, in a directory
// being deleted. A deletion that fails fails the call after the others
// are done.
func (p *purger) purge(ctx context.Context, projects []string) ([]string, error) {
	for _, project := range projects {
		unlock := p.locks.Lock(project)
		defer unlock()
	}
	vms, err := p.vmSet(ctx)
	if err != nil {
		return nil, err
	}
	refusals := map[string]string{}
	for _, project := range projects {
		info, err := os.Stat(projectRuntimeDir(p.ident, project))
		switch {
		case errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir()):
			refusals[project] = fmt.Sprintf("'%s' has no directory", project)
			continue
		case err != nil:
			return nil, fmt.Errorf("check the directory of %s: %w", project, err)
		}
		reason, err := p.onDiskKeepReason(project, vms)
		if err != nil {
			return nil, err
		}
		if reason != "" {
			refusals[project] = fmt.Sprintf("'%s' is kept now: %s", project, reason)
		}
	}
	if len(refusals) == 0 {
		for project, reason := range p.reg.beginPurge(projects) {
			refusals[project] = fmt.Sprintf("'%s' is kept now: %s", project, reason)
		}
		if len(refusals) == 0 {
			defer p.reg.endPurge(projects)
		}
	} else {
		for _, project := range projects {
			if _, ok := refusals[project]; ok {
				continue
			}
			if reason := p.reg.busyReason(project); reason != "" {
				refusals[project] = fmt.Sprintf("'%s' is kept now: %s", project, reason)
			}
		}
	}
	if len(refusals) > 0 {
		var refused []string
		for _, project := range projects {
			if r, ok := refusals[project]; ok {
				refused = append(refused, r)
			}
		}
		return nil, &PreconditionError{Err: fmt.Errorf("nothing was purged: %s; run `devm purge` again", strings.Join(refused, "; "))}
	}
	var purged, failed []string
	for _, project := range projects {
		ctx := daemonlog.WithProject(ctx, project)
		if err := os.RemoveAll(projectRuntimeDir(p.ident, project)); err != nil {
			daemonlog.Errorf(ctx, "purge: delete %s: %v", project, err)
			failed = append(failed, fmt.Sprintf("%s: %v", project, err))
			continue
		}
		daemonlog.Infof(ctx, "purge: deleted %s", project)
		purged = append(purged, project)
	}
	if len(failed) > 0 {
		deleted := "none"
		if len(purged) > 0 {
			deleted = strings.Join(purged, ", ")
		}
		return nil, fmt.Errorf("could not delete %s (deleted: %s)", strings.Join(failed, "; "), deleted)
	}
	return purged, nil
}

// imagesOf lists the repo and volume images a purge of project deletes,
// by name, or, when they cannot be listed, why (logged): the prompt
// names what it deletes.
func (p *purger) imagesOf(ctx context.Context, project string) ([]*hostv1.PurgeImage, *string) {
	imgs, err := findVolumeImagesFn(p.ident, project)
	if err != nil || imgs == nil {
		return nil, imagesError(ctx, err)
	}
	list, err := imgs.List()
	if err != nil {
		return nil, imagesError(ctx, err)
	}
	out := make([]*hostv1.PurgeImage, len(list))
	for i, img := range list {
		out[i] = &hostv1.PurgeImage{Name: img.Name, AllocatedBytes: img.AllocatedBytes}
	}
	return out, nil
}

// imagesError is a failed image listing as the purge plan reports it,
// logged; nil for none.
func imagesError(ctx context.Context, err error) *string {
	if err == nil {
		return nil
	}
	daemonlog.Errorf(ctx, "purge: list the volume images: %v (reporting them unknown)", err)
	return proto.String(err.Error())
}

// sizeOf is the disk space dir takes, or, when it cannot be told, why
// (logged): a size short of a part that could not be read would
// understate what a purge frees. err is only ctx ending, which ends the
// caller's call.
func sizeOf(ctx context.Context, dir string) (bytes *int64, sizeErr *string, err error) {
	n, err := dirSize(ctx, dir)
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if err != nil {
		daemonlog.Errorf(ctx, "size: %s: %v (reporting the size unknown)", dir, err)
		return nil, proto.String(err.Error()), nil
	}
	return proto.Int64(n), nil, nil
}

// dirSize is the disk space the files under path take: their allocated
// blocks, so a sparse volume image counts what it holds, not its
// length. It is 0 when path does not exist. Symlinks are not followed.
// A file or directory that goes away during the walk is left out. Any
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
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("%s: no block count (%T)", p, info.Sys())
		}
		total += st.Blocks * 512
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}

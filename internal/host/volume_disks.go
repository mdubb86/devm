package host

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/render"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/volimage"
)

// volumeImages is a project's volume image store (*volimage.Store).
type volumeImages interface {
	Get(name string) (volimage.Image, bool, error)
	Ensure(name string, capBytes int64) (volimage.Image, error)
	MarkReady(name string) error
	List() ([]volimage.Image, error)
	Remove(name string) error
	ClaimFolder(f volimage.Folder, ownerGone volimage.OwnerGone) (*volimage.Folder, error)
	RecordBoot(disks []volimage.BootDisk) error
	Boot() ([]volimage.BootDisk, bool, error)
	ClearBoot() error
}

// openVolumeImagesFn opens a project's volume image store, creating it
// when it has none; tests swap in a fake.
var openVolumeImagesFn = func(ident identity.Config, project string) (volumeImages, error) {
	return volimage.Open(ident, project)
}

// findVolumeImagesFn opens a project's volume image store without
// creating it: nil when no start has made it yet. Tests swap in a fake.
var findVolumeImagesFn = func(ident identity.Config, project string) (volumeImages, error) {
	s, ok, err := volimage.OpenExisting(ident, project)
	if err != nil || !ok {
		return nil, err
	}
	return s, nil
}

// maxVolumeDisks is how many disks render.DeviceFor names: /dev/vdb
// through /dev/vdy.
const maxVolumeDisks = 24

// volumeDisks is the disks a start attaches. Disks[i] and Boot[i] are
// the same image, attached at position i, which is the guest's
// render.DeviceFor(i). imgs is the store they are in, nil when there
// are none.
type volumeDisks struct {
	Disks []string
	Boot  []volimage.BootDisk
	imgs  volumeImages
}

// ensureVolumeDisks makes every repo and volume of cfg an image of its
// declared size, in cfg.VolumeNames() order, the one order disks attach
// in, and returns how they attach. The images belong to the folder at
// macCwd: a store another folder claimed is refused with a
// *FolderImagesError inside a *ConflictError. A size below an image's
// is refused with a *volimage.ShrinkError inside a *BadRequestError.
// Its caller holds the project lock: the store has none of its own.
func ensureVolumeDisks(ctx context.Context, ident identity.Config, cfg schema.Config, macCwd string) (volumeDisks, error) {
	names := cfg.VolumeNames()
	if len(names) == 0 {
		return volumeDisks{}, nil
	}
	if len(names) > maxVolumeDisks {
		return volumeDisks{}, &BadRequestError{Err: fmt.Errorf("volumes: %d repos and volumes declared; a VM attaches at most %d", len(names), maxVolumeDisks)}
	}
	key, err := folderKey(macCwd)
	if err != nil {
		return volumeDisks{}, err
	}
	imgs, err := openVolumeImagesFn(ident, cfg.Project.Name)
	if err != nil {
		return volumeDisks{}, err
	}
	real, err := realFolderPath(macCwd)
	if err != nil {
		return volumeDisks{}, err
	}
	claimant := volimage.Folder{Key: key, Path: real}
	takenFrom, err := imgs.ClaimFolder(claimant, folderGone)
	if imagesErr := folderImagesError(cfg.Project.Name, macCwd, err); imagesErr != nil {
		return volumeDisks{}, &ConflictError{Err: imagesErr}
	}
	if err != nil {
		return volumeDisks{}, err
	}
	if takenFrom != nil {
		daemonlog.Infof(ctx, "volumes: the folder at %s (%s) took over the repo and volume images of the folder that was there (%s)",
			macCwd, claimant.Key, takenFrom.Key)
	}
	out := volumeDisks{imgs: imgs}
	for _, name := range names {
		img, err := ensureVolumeImage(ctx, imgs, name, volumeCapBytes(cfg, name))
		if err != nil {
			return volumeDisks{}, err
		}
		out.Disks = append(out.Disks, img.Path+":caching=cached")
		out.Boot = append(out.Boot, volimage.BootDisk{Name: name, Path: img.Path, UUID: img.UUID, CapBytes: img.CapBytes})
	}
	return out, nil
}

// refuseVolumeShrink refuses, as the next start's ensureVolumeDisks
// would, a cfg that declares a repo or volume smaller than its image: a
// reconcile checks it before it stops the VM for the restart, which
// would then fail. It makes nothing.
func refuseVolumeShrink(ident identity.Config, cfg schema.Config) error {
	imgs, err := findVolumeImagesFn(ident, cfg.Project.Name)
	if err != nil || imgs == nil {
		return err
	}
	for _, name := range cfg.VolumeNames() {
		img, ok, err := imgs.Get(name)
		if err != nil {
			return err
		}
		if want := volumeCapBytes(cfg, name); ok && want < img.CapBytes {
			return &BadRequestError{Err: &volimage.ShrinkError{Name: name, Have: img.CapBytes, Want: want}}
		}
	}
	return nil
}

// recordBootDisks records disks as the ones project's VM is started
// with, before it boots. A project with no disks and no store has
// nothing to record; one with a store records that it has none.
func recordBootDisks(ident identity.Config, project string, disks volumeDisks) error {
	imgs := disks.imgs
	if imgs == nil {
		found, err := findVolumeImagesFn(ident, project)
		if err != nil {
			return err
		}
		if found == nil {
			return nil
		}
		imgs = found
	}
	return imgs.RecordBoot(disks.Boot)
}

// clearBootDisks forgets the disks project's VM was started with, once
// it has stopped.
func clearBootDisks(ident identity.Config, project string) error {
	imgs, err := findVolumeImagesFn(ident, project)
	if err != nil || imgs == nil {
		return err
	}
	return imgs.ClearBoot()
}

// bootVolumeMounts returns how the guest mounts the disks the running
// VM was started with, as the store recorded them, each at cfg's guest
// path. The disks are never read from cfg: an approval since the VM
// started can add, remove or reorder entries, and a disk mounted by
// that list would be another volume's. A cfg that does not declare the
// same entries, in the same order and at the same sizes, needs a
// restart, as does an image that is not the one recorded. Its caller
// holds the project lock.
func bootVolumeMounts(ident identity.Config, cfg schema.Config, macCwd string) (volumeImages, []render.VolumeMount, error) {
	names := cfg.VolumeNames()
	imgs, err := findVolumeImagesFn(ident, cfg.Project.Name)
	if err != nil {
		return nil, nil, err
	}
	var boot []volimage.BootDisk
	recorded := false
	if imgs != nil {
		if boot, recorded, err = imgs.Boot(); err != nil {
			return nil, nil, err
		}
	}
	if !recorded {
		if len(names) == 0 {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("devm has no record of the disks this VM was started with, so it cannot tell which disk holds which volume; restart the project (devm stop, devm start) to attach %s",
			strings.Join(names, ", "))
	}
	if !bootMatches(cfg, boot) {
		return nil, nil, fmt.Errorf("the VM was started with %s; devm.yaml now declares %s; restart the project (devm stop, devm start) to apply the change",
			describeBoot(boot), describeDeclared(cfg))
	}
	var mounts []render.VolumeMount
	for i, d := range boot {
		img, ok, err := imgs.Get(d.Name)
		if err != nil {
			return nil, nil, err
		}
		if !ok || img.Path != d.Path || img.UUID != d.UUID || img.CapBytes != d.CapBytes {
			return nil, nil, fmt.Errorf("volume %s: its image is not the one the VM was started with; restart the project (devm stop, devm start)", d.Name)
		}
		mounts = append(mounts, render.VolumeMount{
			Name:      d.Name,
			Device:    render.DeviceFor(i),
			GuestPath: cfg.VolumeGuestPath(d.Name, macCwd),
			UUID:      img.UUID,
			Ready:     img.Ready,
		})
	}
	return imgs, mounts, nil
}

// bootMatches is whether cfg declares exactly the disks in boot: the
// same names, in attach order, at the same sizes.
func bootMatches(cfg schema.Config, boot []volimage.BootDisk) bool {
	names := cfg.VolumeNames()
	if len(names) != len(boot) {
		return false
	}
	for i, name := range names {
		if boot[i].Name != name || boot[i].CapBytes != volumeCapBytes(cfg, name) {
			return false
		}
	}
	return true
}

func describeBoot(boot []volimage.BootDisk) string {
	if len(boot) == 0 {
		return "no repos or volumes"
	}
	parts := make([]string, len(boot))
	for i, d := range boot {
		parts[i] = fmt.Sprintf("%s (%dG)", d.Name, d.CapBytes>>30)
	}
	return strings.Join(parts, ", ")
}

func describeDeclared(cfg schema.Config) string {
	names := cfg.VolumeNames()
	if len(names) == 0 {
		return "no repos or volumes"
	}
	parts := make([]string, len(names))
	for i, name := range names {
		parts[i] = fmt.Sprintf("%s (%dG)", name, volumeCapBytes(cfg, name)>>30)
	}
	return strings.Join(parts, ", ")
}

// ensureVolumeImage ensures name's image is capBytes long and logs a
// create or a grow.
func ensureVolumeImage(ctx context.Context, imgs volumeImages, name string, capBytes int64) (volimage.Image, error) {
	before, existed, err := imgs.Get(name)
	if err != nil {
		return volimage.Image{}, err
	}
	img, err := imgs.Ensure(name, capBytes)
	var shrink *volimage.ShrinkError
	if errors.As(err, &shrink) {
		return volimage.Image{}, &BadRequestError{Err: err}
	}
	if err != nil {
		return volimage.Image{}, err
	}
	switch {
	case !existed:
		daemonlog.Infof(ctx, "volumes: created image %s (%dG) at %s", name, img.CapBytes>>30, img.Path)
	case img.CapBytes != before.CapBytes:
		daemonlog.Infof(ctx, "volumes: grew image %s from %dG to %dG", name, before.CapBytes>>30, img.CapBytes>>30)
	}
	return img, nil
}

// volumeCapBytes is the declared size of the repo or volume called name.
func volumeCapBytes(cfg schema.Config, name string) int64 {
	if r, ok := cfg.Repos[name]; ok {
		return r.CapBytes()
	}
	return cfg.Volumes[name].CapBytes()
}

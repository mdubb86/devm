package host

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectdir"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/volimage"
)

// listVolumes asks the host for req's volumes: the listing, or the
// failure its stream ended with.
func listVolumes(t *testing.T, hc hostv1.HostServiceClient, req *hostv1.VolumeListRequest) ([]*hostv1.Volume, error) {
	t.Helper()
	stream, err := hc.VolumeList(t.Context(), req)
	if err != nil {
		return nil, err
	}
	res, err := hostStreamResult(t, stream.Recv, (*hostv1.VolumeListEvent).GetResult)
	return res.GetVolumes(), err
}

// approveVolumesProject writes yaml as p's devm.yaml in a new folder
// and approves it, returning the folder.
func approveVolumesProject(t *testing.T, yaml string) string {
	t.Helper()
	macCwd := filepath.Join(t.TempDir(), "myproj")
	require.NoError(t, os.MkdirAll(macCwd, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte(yaml), 0o644))
	require.NoError(t, approve.NewStore(identity.Prod).Write("p", []byte(yaml), nil, nil, nil, nil, "user"))
	return macCwd
}

// volumeHost serves a host whose cache is cache, every project's image
// store imgs. Its VM listing, which it reads for a project the cache has
// no row for, shows no VM running until the test says otherwise.
func volumeHost(t *testing.T, cache *StateCache, imgs *fakeVolumeImages) (hostv1.HostServiceClient, *StopOpsForTest) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, identity.Prod.EnsureRuntimeDir())
	useFakeVolumeImages(t, imgs)
	hc, ops := ServeTestHost(t, identity.Prod, cache, route.New(identity.Prod.TLD))
	ops.Running = false
	return hc, ops
}

// recordBootVolumes records names, in order, as the disks p's VM was
// started with.
func recordBootVolumes(t *testing.T, imgs *fakeVolumeImages, names ...string) {
	t.Helper()
	disks := []volimage.BootDisk{}
	for _, n := range names {
		disks = append(disks, volimage.BootDisk{Name: n, Path: "/imgs/" + n + ".img", UUID: "uuid-" + n, CapBytes: gib})
	}
	require.NoError(t, imgs.RecordBoot(disks))
}

// The listing is the approved config's repos then volumes, each by
// name, with its image's size and use, the declared size and no use
// before a start made the image, then each image no entry declares,
// marked orphaned.
func TestVolumeList_MarksOrphans(t *testing.T) {
	imgs := newFakeVolumeImages()
	imgs.images["app"] = volimage.Image{Name: "app", CapBytes: 3 * gib, AllocatedBytes: 1 << 20}
	imgs.images["data"] = volimage.Image{Name: "data", CapBytes: 2 * gib, AllocatedBytes: 5 << 20}
	imgs.images["old"] = volimage.Image{Name: "old", CapBytes: 4 * gib, AllocatedBytes: 7 << 20}
	hc, _ := volumeHost(t, NewStateCache(), imgs)
	macCwd := approveVolumesProject(t, "project:\n  name: p\n"+
		"repos:\n  app: {primary: true, size: 3G}\n"+
		"volumes:\n  zeta: {path: /var/lib/zeta, size: 6G}\n  data: {path: /var/lib/data, size: 2G}\n")

	got, err := listVolumes(t, hc, &hostv1.VolumeListRequest{Project: "p", MacCwd: macCwd})
	require.NoError(t, err)

	type row struct {
		name, kind string
		guest      *string
		capBytes   int64
		allocated  *int64
		orphaned   bool
	}
	var rows []row
	for _, v := range got {
		rows = append(rows, row{v.GetName(), v.GetKind().String(), v.GuestPath, v.GetCapBytes(), v.AllocatedBytes, v.GetOrphaned()})
	}
	assert.Equal(t, []row{
		{"app", "VOLUME_KIND_REPO", proto.String("/home/devm/myproj"), 3 * gib, proto.Int64(1 << 20), false},
		{"data", "VOLUME_KIND_VOLUME", proto.String("/var/lib/data"), 2 * gib, proto.Int64(5 << 20), false},
		{"zeta", "VOLUME_KIND_VOLUME", proto.String("/var/lib/zeta"), 6 * gib, nil, false},
		{"old", "VOLUME_KIND_UNSPECIFIED", nil, 4 * gib, proto.Int64(7 << 20), true},
	}, rows)
}

// A project no start has made images for lists its declared entries,
// and the listing creates no image store.
func TestVolumeList_NoImagesYet(t *testing.T) {
	hc := freshHost(t)
	macCwd := approveVolumesProject(t, "project:\n  name: p\nvolumes:\n  data: {path: /var/lib/data}\n")

	got, err := listVolumes(t, hc, &hostv1.VolumeListRequest{Project: "p", MacCwd: macCwd})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, int64(schema.DefaultVolumeSizeGiB)<<30, got[0].GetCapBytes())
	assert.Nil(t, got[0].AllocatedBytes)
	assert.False(t, got[0].GetOrphaned())
	_, err = os.Stat(filepath.Join(identity.Prod.RuntimeDir(), "p", projectdir.Volumes))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

// A working copy that differs from the approval is refused with the
// text every other command gives, and lists nothing.
func TestVolumeList_RefusesADivergedWorkingCopy(t *testing.T) {
	hc := freshHost(t)
	macCwd := approveVolumesProject(t, "project:\n  name: p\nvolumes:\n  data: {path: /var/lib/data}\n")
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte("project:\n  name: p\nvolumes:\n  evil: {path: /x}\n"), 0o644))

	got, err := listVolumes(t, hc, &hostv1.VolumeListRequest{Project: "p", MacCwd: macCwd})
	requireStatus(t, err, codes.FailedPrecondition, approveRefusalMessage)
	assert.Empty(t, got)
}

func TestVolumeList_RejectsABadRequest(t *testing.T) {
	hc := freshHost(t)
	for name, req := range map[string]*hostv1.VolumeListRequest{
		"bad project":  {Project: "../p", MacCwd: "/x"},
		"no cwd":       {Project: "p"},
		"relative cwd": {Project: "p", MacCwd: "proj"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := listVolumes(t, hc, req)
			assert.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
		})
	}
}

// A name the approved config declares is refused, and its image kept.
func TestVolumeRemove_RefusesDeclared(t *testing.T) {
	imgs := newFakeVolumeImages()
	imgs.images["data"] = volimage.Image{Name: "data", CapBytes: gib}
	hc, _ := volumeHost(t, NewStateCache(), imgs)
	macCwd := approveVolumesProject(t, "project:\n  name: p\nvolumes:\n  data: {path: /var/lib/data}\n")

	_, err := hc.VolumeRemove(t.Context(), &hostv1.VolumeRemoveRequest{Project: "p", MacCwd: macCwd, Name: "data"})
	requireStatus(t, err, codes.FailedPrecondition, "volume data is still declared in devm.yaml; remove it there first")
	assert.Empty(t, imgs.removed)
	assert.Contains(t, imgs.images, "data")
}

const attachedOld = "volume old is attached to the project's VM, or was when it last ran; run `devm stop` to detach it, then remove it"

// A name gone from devm.yaml but one the VM was started with may still
// be attached, and is refused; once a stop clears the record the same
// name is removed.
func TestVolumeRemove_RefusesADiskTheVMWasStartedWith(t *testing.T) {
	imgs := newFakeVolumeImages()
	imgs.images["old"] = volimage.Image{Name: "old", CapBytes: gib, AllocatedBytes: 3 << 20}
	hc, _ := volumeHost(t, NewStateCache(), imgs)
	macCwd := approveVolumesProject(t, "project:\n  name: p\n")
	recordBootVolumes(t, imgs, "old")

	_, err := hc.VolumeRemove(t.Context(), &hostv1.VolumeRemoveRequest{Project: "p", MacCwd: macCwd, Name: "old"})
	requireStatus(t, err, codes.FailedPrecondition, attachedOld)
	assert.Empty(t, imgs.removed)

	require.NoError(t, imgs.ClearBoot())
	res, err := hc.VolumeRemove(t.Context(), &hostv1.VolumeRemoveRequest{Project: "p", MacCwd: macCwd, Name: "old"})
	require.NoError(t, err)
	assert.Equal(t, int64(3<<20), res.GetFreedBytes())
	assert.Equal(t, []string{"old"}, imgs.removed)
}

// A VM that crashed is stopped as far as the cache and tart can tell,
// while the supervisor restarts it with the same disks. Its record
// stands, so the image is still refused, and listed attached.
func TestVolumeRemove_RefusesWhileACrashedVMRestarts(t *testing.T) {
	imgs := newFakeVolumeImages()
	imgs.images["old"] = volimage.Image{Name: "old", CapBytes: gib, AllocatedBytes: 3 << 20}
	cache := NewStateCache()
	hc, ops := volumeHost(t, cache, imgs)
	macCwd := approveVolumesProject(t, "project:\n  name: p\n")
	recordBootVolumes(t, imgs, "old")
	cache.AddProject("p")
	vmCrashCallback(cache, "p")()
	ops.Running = false

	_, err := hc.VolumeRemove(t.Context(), &hostv1.VolumeRemoveRequest{Project: "p", MacCwd: macCwd, Name: "old"})
	requireStatus(t, err, codes.FailedPrecondition, attachedOld)
	assert.Empty(t, imgs.removed)
	got, err := listVolumes(t, hc, &hostv1.VolumeListRequest{Project: "p", MacCwd: macCwd})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.True(t, got[0].GetAttached())
}

// With no record, no disk is attached: a VM devm did not start has none.
func TestVolumeRemove_NoBootRecordAttachesNothing(t *testing.T) {
	imgs := newFakeVolumeImages()
	imgs.images["old"] = volimage.Image{Name: "old", CapBytes: gib}
	cache := NewStateCache()
	hc, _ := volumeHost(t, cache, imgs)
	macCwd := approveVolumesProject(t, "project:\n  name: p\n")
	cache.AddProject("p")
	cache.SetVMState("p", VMRunning)

	_, err := hc.VolumeRemove(t.Context(), &hostv1.VolumeRemoveRequest{Project: "p", MacCwd: macCwd, Name: "old"})
	require.NoError(t, err)
	assert.Equal(t, []string{"old"}, imgs.removed)
}

// A volume added, started with, then dropped by an approval before the
// start recorded its config: the baseline still has the config from
// before the start, which never declared it, but the VM has its image
// open. The boot record says so, and the remove is refused.
func TestVolumeRemove_RefusesADiskTheStartAttachedBeforeItsBaseline(t *testing.T) {
	imgs := newFakeVolumeImages()
	imgs.images["new"] = volimage.Image{Name: "new", CapBytes: gib, AllocatedBytes: 1 << 20}
	hc, _ := volumeHost(t, NewStateCache(), imgs)
	macCwd := approveVolumesProject(t, "project:\n  name: p\n")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: schema.Config{Project: schema.Project{Name: "p"}}}))
	recordBootVolumes(t, imgs, "new")

	_, err := hc.VolumeRemove(t.Context(), &hostv1.VolumeRemoveRequest{Project: "p", MacCwd: macCwd, Name: "new"})
	requireStatus(t, err, codes.FailedPrecondition, "volume new is attached to the project's VM, or was when it last ran; run `devm stop` to detach it, then remove it")
	assert.Empty(t, imgs.removed)
}

// Every entry, declared or orphaned, is attached exactly when the boot
// record names it: a declared entry waiting for its restart is not, and
// nothing is once a stop clears the record.
func TestVolumeList_MarksAttachedEntries(t *testing.T) {
	imgs := newFakeVolumeImages()
	imgs.images["data"] = volimage.Image{Name: "data", CapBytes: gib, AllocatedBytes: 1 << 20}
	imgs.images["old"] = volimage.Image{Name: "old", CapBytes: gib, AllocatedBytes: 1 << 20}
	imgs.images["gone"] = volimage.Image{Name: "gone", CapBytes: gib, AllocatedBytes: 1 << 20}
	hc, _ := volumeHost(t, NewStateCache(), imgs)
	macCwd := approveVolumesProject(t, "project:\n  name: p\nvolumes:\n  data: {path: /var/lib/data}\n  fresh: {path: /var/lib/fresh}\n")
	recordBootVolumes(t, imgs, "data", "old")

	attached := func() map[string]bool {
		got, err := listVolumes(t, hc, &hostv1.VolumeListRequest{Project: "p", MacCwd: macCwd})
		require.NoError(t, err)
		out := map[string]bool{}
		for _, v := range got {
			out[v.GetName()] = v.GetAttached()
		}
		return out
	}
	assert.Equal(t, map[string]bool{"data": true, "fresh": false, "gone": false, "old": true}, attached())
	require.NoError(t, imgs.ClearBoot())
	assert.Equal(t, map[string]bool{"data": false, "fresh": false, "gone": false, "old": false}, attached())
}

// An orphan is deleted, its use returned as freed, and the removal
// logged; the other images are kept.
func TestVolumeRemove_DeletesOrphan(t *testing.T) {
	imgs := newFakeVolumeImages()
	imgs.images["data"] = volimage.Image{Name: "data", CapBytes: gib}
	imgs.images["old"] = volimage.Image{Name: "old", CapBytes: 2 * gib, AllocatedBytes: 9 << 20}
	hc, _ := volumeHost(t, NewStateCache(), imgs)
	macCwd := approveVolumesProject(t, "project:\n  name: p\nvolumes:\n  data: {path: /var/lib/data}\n")
	logs := captureLog(t)

	res, err := hc.VolumeRemove(t.Context(), &hostv1.VolumeRemoveRequest{Project: "p", MacCwd: macCwd, Name: "old"})
	require.NoError(t, err)
	assert.Equal(t, int64(9<<20), res.GetFreedBytes())
	assert.Equal(t, []string{"old"}, imgs.removed)
	assert.Contains(t, imgs.images, "data")
	assert.Contains(t, logs.String(), "volumes: removed orphaned image old")
}

// A name with no image is not found; a project no start has made a
// store for has none.
func TestVolumeRemove_NoImage(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, identity.Prod.EnsureRuntimeDir())
	hc, ops := ServeTestHost(t, identity.Prod, NewStateCache(), route.New(identity.Prod.TLD))
	ops.Running = false
	macCwd := approveVolumesProject(t, "project:\n  name: p\n")

	_, err := hc.VolumeRemove(t.Context(), &hostv1.VolumeRemoveRequest{Project: "p", MacCwd: macCwd, Name: "old"})
	requireStatus(t, err, codes.NotFound, "volume old has no image")
}

func TestVolumeRemove_RejectsABadRequest(t *testing.T) {
	hc := freshHost(t)
	for name, req := range map[string]*hostv1.VolumeRemoveRequest{
		"bad project":  {Project: "../p", MacCwd: "/x", Name: "old"},
		"no cwd":       {Project: "p", Name: "old"},
		"relative cwd": {Project: "p", MacCwd: "proj", Name: "old"},
		"bad name":     {Project: "p", MacCwd: "/x", Name: "../old"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := hc.VolumeRemove(t.Context(), req)
			assert.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
		})
	}
}

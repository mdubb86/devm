package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/render"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/mdubb86/devm/internal/volimage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeVolumeImages is a volume image store in memory. It records every
// Ensure and MarkReady.
type fakeVolumeImages struct {
	mu     sync.Mutex
	images map[string]volimage.Image
	// shrink names the images whose Ensure is refused as a shrink.
	shrink   map[string]bool
	ensured  []string
	caps     []int64
	marked   []string
	removed  []string
	markErr  error
	projects []string
	// boot is the recorded boot disks; nil with no record.
	boot    *[]volimage.BootDisk
	bootErr error
	// folder is the claimed folder; nil before a claim.
	folder *volimage.Folder
}

// ClaimFolder refuses a claimant with another key outright: the
// takeover rule is volimage's, tested there and through a real store.
func (f *fakeVolumeImages) ClaimFolder(folder volimage.Folder, _ volimage.OwnerGone) (*volimage.Folder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.folder != nil && f.folder.Key != folder.Key {
		return nil, &volimage.FolderError{Owner: *f.folder, Claimant: folder}
	}
	f.folder = &folder
	return nil, nil
}

func (f *fakeVolumeImages) RecordBoot(disks []volimage.BootDisk) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.bootErr != nil {
		return f.bootErr
	}
	rec := append([]volimage.BootDisk{}, disks...)
	f.boot = &rec
	return nil
}

func (f *fakeVolumeImages) Boot() ([]volimage.BootDisk, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.boot == nil {
		return nil, false, nil
	}
	return append([]volimage.BootDisk{}, (*f.boot)...), true, nil
}

func (f *fakeVolumeImages) ClearBoot() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.boot = nil
	return nil
}

func newFakeVolumeImages() *fakeVolumeImages {
	return &fakeVolumeImages{images: map[string]volimage.Image{}, shrink: map[string]bool{}}
}

func (f *fakeVolumeImages) Get(name string) (volimage.Image, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	img, ok := f.images[name]
	return img, ok, nil
}

func (f *fakeVolumeImages) Ensure(name string, capBytes int64) (volimage.Image, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensured = append(f.ensured, name)
	f.caps = append(f.caps, capBytes)
	if f.shrink[name] {
		return volimage.Image{}, &volimage.ShrinkError{Name: name, Have: capBytes * 2, Want: capBytes}
	}
	img, ok := f.images[name]
	if !ok {
		img = volimage.Image{Name: name, Path: "/imgs/" + name + ".img", UUID: "uuid-" + name}
	}
	img.CapBytes = capBytes
	f.images[name] = img
	return img, nil
}

func (f *fakeVolumeImages) MarkReady(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.marked = append(f.marked, name)
	if f.markErr != nil {
		return f.markErr
	}
	img := f.images[name]
	img.Ready = true
	f.images[name] = img
	return nil
}

func (f *fakeVolumeImages) List() ([]volimage.Image, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []volimage.Image
	for _, name := range sortedKeys(f.images) {
		out = append(out, f.images[name])
	}
	return out, nil
}

func (f *fakeVolumeImages) Remove(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, name)
	if _, ok := f.images[name]; !ok {
		return fmt.Errorf("volume %s: %w", name, fs.ErrNotExist)
	}
	delete(f.images, name)
	return nil
}

// useFakeVolumeImages makes every project's image store f, whether a
// call creates the store or only finds it.
func useFakeVolumeImages(t *testing.T, f *fakeVolumeImages) {
	t.Helper()
	orig, origFind := openVolumeImagesFn, findVolumeImagesFn
	openVolumeImagesFn = func(_ identity.Config, project string) (volumeImages, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.projects = append(f.projects, project)
		return f, nil
	}
	findVolumeImagesFn = func(_ identity.Config, project string) (volumeImages, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.projects = append(f.projects, project)
		return f, nil
	}
	t.Cleanup(func() { openVolumeImagesFn, findVolumeImagesFn = orig, origFind })
}

const gib = int64(1) << 30

// volumesYAML declares a repo and two volumes whose names sort apart
// from their kinds, so attachment order is by name alone.
const volumesYAML = `project:
  name: %s
repos:
  mid:
    url: https://example.com/mid.git
    primary: true
    size: 3G
volumes:
  zeta: /var/lib/zeta
  alpha:
    path: /srv/alpha
    size: 2G
`

// startVM makes every image, in name order and at its declared size,
// before the VM boots, and attaches them to the VM in that order.
func TestStartVM_EnsuresImagesInNameOrder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "proj-disks"
	macCwd, _ := approvedProject(t, project, fmt.Sprintf(volumesYAML, project))
	imgs := newFakeVolumeImages()
	useFakeVolumeImages(t, imgs)
	tartLog := filepath.Join(t.TempDir(), "tart.log")
	t.Setenv("TART_LOG", tartLog)

	runVMStartForTest(t, project, macCwd, NewStateCache())

	assert.Equal(t, []string{"alpha", "mid", "zeta"}, imgs.ensured)
	assert.Equal(t, []int64{2 * gib, 3 * gib, 10 * gib}, imgs.caps)
	assert.Equal(t, []string{project, project}, imgs.projects, "the start forgets the last record, then opens the store for its images")
	assert.Contains(t, tartRunLines(t, tartLog), "run --no-graphics --net-softnet"+
		" --disk /imgs/alpha.img:caching=cached --disk /imgs/mid.img:caching=cached --disk /imgs/zeta.img:caching=cached "+project)
	require.NotNil(t, imgs.folder, "the start claims the images for its folder")
	realCwd, err := realFolderPath(macCwd)
	require.NoError(t, err)
	assert.Equal(t, realCwd, imgs.folder.Path, "the claim holds the folder's real path")
	boot, recorded, err := imgs.Boot()
	require.NoError(t, err)
	require.True(t, recorded, "the start records the disks the VM boots with")
	assert.Equal(t, []volimage.BootDisk{
		{Name: "alpha", Path: "/imgs/alpha.img", UUID: "uuid-alpha", CapBytes: 2 * gib},
		{Name: "mid", Path: "/imgs/mid.img", UUID: "uuid-mid", CapBytes: 3 * gib},
		{Name: "zeta", Path: "/imgs/zeta.img", UUID: "uuid-zeta", CapBytes: 10 * gib},
	}, boot)
}

// The disks are recorded before the VM boots: a record that cannot be
// written fails the start, and the VM never runs.
func TestStartVM_BootRecordFailureFailsBeforeBoot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "proj-boot-fail"
	macCwd, _ := approvedProject(t, project, fmt.Sprintf(volumesYAML, project))
	imgs := newFakeVolumeImages()
	// A record a VM that crashed, or a Mac restart, left behind.
	require.NoError(t, imgs.RecordBoot([]volimage.BootDisk{{Name: "old", Path: "/imgs/old.img", UUID: "uuid-old", CapBytes: gib}}))
	imgs.bootErr = errors.New("disk full")
	useFakeVolumeImages(t, imgs)
	tartLog := filepath.Join(t.TempDir(), "tart.log")
	t.Setenv("TART_LOG", tartLog)

	_, err := startVMForTest(t, project, macCwd, NewStateCache())

	require.EqualError(t, err, "record the disks the VM starts with: disk full")
	assert.Empty(t, tartRunLines(t, tartLog), "the VM never boots")
	_, recorded, err := imgs.Boot()
	require.NoError(t, err)
	assert.False(t, recorded, "the start forgot the stale record before it failed")
}

// A start with no repos or volumes, of a project whose store an earlier
// start made, records that the VM has no disks.
func TestStartVM_NoVolumesRecordsNoDisks(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "proj-no-disks"
	macCwd, _ := approvedProject(t, project, "project:\n  name: "+project+"\n")
	imgs := newFakeVolumeImages()
	require.NoError(t, imgs.RecordBoot([]volimage.BootDisk{{Name: "old", Path: "/imgs/old.img", UUID: "uuid-old", CapBytes: gib}}))
	useFakeVolumeImages(t, imgs)

	runVMStartForTest(t, project, macCwd, NewStateCache())

	boot, recorded, err := imgs.Boot()
	require.NoError(t, err)
	assert.True(t, recorded)
	assert.Empty(t, boot)
}

// A size below an image's fails the start before the VM boots, with
// the store's refusal.
func TestStartVM_ShrinkFailsBeforeBoot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const project = "proj-shrink"
	macCwd, _ := approvedProject(t, project, fmt.Sprintf(volumesYAML, project))
	imgs := newFakeVolumeImages()
	imgs.shrink["mid"] = true
	useFakeVolumeImages(t, imgs)
	tartLog := filepath.Join(t.TempDir(), "tart.log")
	t.Setenv("TART_LOG", tartLog)

	_, err := startVMForTest(t, project, macCwd, NewStateCache())

	require.Error(t, err)
	assert.Equal(t, "volume mid: size 3G is below the image's 6G; volumes can't shrink", err.Error())
	var bad *BadRequestError
	assert.ErrorAs(t, err, &bad, "a shrink is the user's to fix")
	assert.Empty(t, tartRunLines(t, tartLog), "the VM never boots")
}

// tartRunLines returns the `tart run` invocations the fake tart logged.
func tartRunLines(t *testing.T, tartLog string) []string {
	t.Helper()
	b, err := os.ReadFile(tartLog)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	var runs []string
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "run ") {
			runs = append(runs, line)
		}
	}
	return runs
}

// Disk i and boot record i are the same image, in name order.
func TestEnsureVolumeDisks_BootMatchesDisks(t *testing.T) {
	cfg := parseTestConfig(t, fmt.Sprintf(volumesYAML, "proj"))
	imgs := newFakeVolumeImages()
	imgs.images["mid"] = volimage.Image{Name: "mid", Path: "/imgs/mid.img", UUID: "uuid-mid", CapBytes: 3 * gib, Ready: true}
	useFakeVolumeImages(t, imgs)

	disks, err := ensureVolumeDisks(t.Context(), identity.Prod, cfg, t.TempDir())
	require.NoError(t, err)

	names := cfg.VolumeNames()
	require.Len(t, disks.Disks, len(names))
	require.Len(t, disks.Boot, len(names))
	for i, name := range names {
		img := imgs.images[name]
		assert.Equal(t, img.Path+":caching=cached", disks.Disks[i])
		assert.Equal(t, volimage.BootDisk{Name: name, Path: img.Path, UUID: img.UUID, CapBytes: img.CapBytes}, disks.Boot[i])
	}
}

// The volumes stage mounts disk i of the boot record at the guest's name
// for position i, at the entry's guest path, with its image's UUID and
// readiness.
func TestBootVolumeMounts_FollowTheBootRecord(t *testing.T) {
	cfg := parseTestConfig(t, fmt.Sprintf(volumesYAML, "proj"))
	imgs := newFakeVolumeImages()
	imgs.images["mid"] = volimage.Image{Name: "mid", Path: "/imgs/mid.img", UUID: "uuid-mid", CapBytes: 3 * gib, Ready: true}
	useFakeVolumeImages(t, imgs)
	disks, err := ensureVolumeDisks(t.Context(), identity.Prod, cfg, t.TempDir())
	require.NoError(t, err)
	require.NoError(t, recordBootDisks(identity.Prod, "proj", disks))

	_, mounts, err := bootVolumeMounts(identity.Prod, cfg, "/Users/me/proj")
	require.NoError(t, err)

	require.Len(t, mounts, len(disks.Boot))
	for i, d := range disks.Boot {
		img := imgs.images[d.Name]
		assert.Equal(t, render.VolumeMount{
			Name:      d.Name,
			Device:    render.DeviceFor(i),
			GuestPath: cfg.VolumeGuestPath(d.Name, "/Users/me/proj"),
			UUID:      img.UUID,
			Ready:     img.Ready,
		}, mounts[i])
	}
	assert.True(t, mounts[1].Ready)
	assert.Equal(t, "/home/devm/mid", mounts[1].GuestPath)
}

// A VM started with no disks and a config with none mount nothing,
// whether or not a record exists; a config that declares some, with no
// record, needs a restart.
func TestBootVolumeMounts_NoRecord(t *testing.T) {
	imgs := newFakeVolumeImages()
	useFakeVolumeImages(t, imgs)

	_, mounts, err := bootVolumeMounts(identity.Prod, parseTestConfig(t, "project:\n  name: proj\n"), "/Users/me/proj")
	require.NoError(t, err)
	assert.Empty(t, mounts)

	_, _, err = bootVolumeMounts(identity.Prod, parseTestConfig(t, fmt.Sprintf(volumesYAML, "proj")), "/Users/me/proj")
	require.EqualError(t, err, "devm has no record of the disks this VM was started with, so it cannot tell which disk holds which volume; restart the project (devm stop, devm start) to attach alpha, mid, zeta")
}

// Images another folder claimed are refused before any is made or
// grown, as the folder check words it.
func TestEnsureVolumeDisks_RefusesImagesOfAnotherFolder(t *testing.T) {
	cfg := parseTestConfig(t, fmt.Sprintf(volumesYAML, "proj"))
	imgs := newFakeVolumeImages()
	imgs.folder = &volimage.Folder{Key: "0-0", Path: "/Users/me/old"}
	useFakeVolumeImages(t, imgs)
	macCwd := t.TempDir()

	_, err := ensureVolumeDisks(t.Context(), identity.Prod, cfg, macCwd)

	var conflict *ConflictError
	require.ErrorAs(t, err, &conflict)
	var images *FolderImagesError
	require.ErrorAs(t, err, &images)
	assert.Equal(t, FolderImagesError{Folder: macCwd, Requested: "proj", Owner: "/Users/me/old"}, *images)
	assert.Empty(t, imgs.ensured)
}

// A project with no repos or volumes has no store to open.
func TestEnsureVolumeDisks_NoneOpensNothing(t *testing.T) {
	imgs := newFakeVolumeImages()
	useFakeVolumeImages(t, imgs)

	disks, err := ensureVolumeDisks(t.Context(), identity.Prod, parseTestConfig(t, "project:\n  name: proj\n"), t.TempDir())
	require.NoError(t, err)
	assert.Empty(t, disks.Disks)
	assert.Empty(t, imgs.projects)
}

// More disks than the guest has device names for is refused.
func TestEnsureVolumeDisks_RefusesMoreThanTheGuestCanName(t *testing.T) {
	var b strings.Builder
	b.WriteString("project:\n  name: proj\nvolumes:\n")
	for i := range maxVolumeDisks + 1 {
		fmt.Fprintf(&b, "  v%02d: /srv/v%02d\n", i, i)
	}
	imgs := newFakeVolumeImages()
	useFakeVolumeImages(t, imgs)

	_, err := ensureVolumeDisks(t.Context(), identity.Prod, parseTestConfig(t, b.String()), t.TempDir())

	var bad *BadRequestError
	require.ErrorAs(t, err, &bad)
	assert.Equal(t, "volumes: 25 repos and volumes declared; a VM attaches at most 24", err.Error())
	assert.Empty(t, imgs.ensured)
}

// Creating and growing an image are logged; an image already the
// declared size is not.
func TestEnsureVolumeDisks_LogsCreateAndGrow(t *testing.T) {
	logs := captureLog(t)
	cfg := parseTestConfig(t, fmt.Sprintf(volumesYAML, "proj"))
	imgs := newFakeVolumeImages()
	imgs.images["alpha"] = volimage.Image{Name: "alpha", Path: "/imgs/alpha.img", UUID: "uuid-alpha", CapBytes: gib}
	imgs.images["mid"] = volimage.Image{Name: "mid", Path: "/imgs/mid.img", UUID: "uuid-mid", CapBytes: 3 * gib}
	useFakeVolumeImages(t, imgs)

	_, err := ensureVolumeDisks(t.Context(), identity.Prod, cfg, t.TempDir())
	require.NoError(t, err)

	out := logs.String()
	assert.Contains(t, out, "volumes: grew image alpha from 1G to 2G")
	assert.Contains(t, out, "volumes: created image zeta (10G) at /imgs/zeta.img")
	assert.NotContains(t, out, "image mid")
}

// fakeScriptGuest answers every guest script from answer and records
// each one.
type fakeScriptGuest struct {
	mu      sync.Mutex
	scripts []string
	users   []string
	answer  func(script string) (stdout, stderr string, code int)
}

func (g *fakeScriptGuest) Run(_ context.Context, _ string, c guestexec.Command) (int, error) {
	if strings.Join(c.Argv, " ") != "bash -s" {
		return -1, fmt.Errorf("fake guest: unexpected command %q", c.Argv)
	}
	b, err := io.ReadAll(c.Stdin)
	if err != nil {
		return -1, err
	}
	script := string(b)
	g.mu.Lock()
	g.scripts = append(g.scripts, script)
	user := ""
	if c.User != nil {
		user = *c.User
	}
	g.users = append(g.users, user)
	g.mu.Unlock()
	stdout, stderr, code := g.answer(script)
	if _, err := io.WriteString(c.Stdout, stdout); err != nil {
		return -1, err
	}
	if _, err := io.WriteString(c.Stderr, stderr); err != nil {
		return -1, err
	}
	return code, nil
}

// volumeOpsForTest returns project operations whose guest is g, with
// project started from devmYAML.
func volumeOpsForTest(t *testing.T, project, devmYAML string, g guestexec.GuestExec) (*ProjectOps, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	macCwd, cfg := approvedProject(t, project, devmYAML)
	require.NoError(t, WriteApplyingConfig(identity.Prod, project, cfg))
	ops := NewProjectOps(identity.Prod, supervisor.New(), nil, 0, NewProjectLocks(), nil, nil, NewStateCache(), nil)
	ops.guest = g
	return ops, macCwd
}

// volumesStartedForTest makes imgs hold project's images and boot
// record as startVM leaves them, then forgets those Ensure calls. It
// returns the mounts that boot means, at macCwd.
func volumesStartedForTest(t *testing.T, imgs *fakeVolumeImages, project, macCwd string) []render.VolumeMount {
	t.Helper()
	cfg := parseTestConfig(t, fmt.Sprintf(volumesYAML, project))
	disks, err := ensureVolumeDisks(t.Context(), identity.Prod, cfg, macCwd)
	require.NoError(t, err)
	require.NoError(t, recordBootDisks(identity.Prod, project, disks))
	imgs.ensured, imgs.caps = nil, nil
	var mounts []render.VolumeMount
	for i, d := range disks.Boot {
		mounts = append(mounts, render.VolumeMount{
			Name: d.Name, Device: render.DeviceFor(i), GuestPath: cfg.VolumeGuestPath(d.Name, macCwd),
			UUID: d.UUID, Ready: imgs.images[d.Name].Ready,
		})
	}
	return mounts
}

// The volumes stage runs the mount script as root, then records every
// volume it set up for the first time as ready.
func TestMountVolumes_RunsTheScriptThenMarksNewVolumesReady(t *testing.T) {
	logs := captureLog(t)
	imgs := newFakeVolumeImages()
	imgs.images["mid"] = volimage.Image{Name: "mid", Path: "/imgs/mid.img", UUID: "uuid-mid", CapBytes: 3 * gib, Ready: true}
	useFakeVolumeImages(t, imgs)
	g := &fakeScriptGuest{answer: func(string) (string, string, int) {
		return "volume alpha: formatted\nvolume mid: mounted\nvolume zeta: formatted\n", "", 0
	}}
	ops, macCwd := volumeOpsForTest(t, "proj-mount", fmt.Sprintf(volumesYAML, "proj-mount"), g)
	mounts := volumesStartedForTest(t, imgs, "proj-mount", macCwd)

	require.NoError(t, ops.mountVolumes(t.Context(), "proj-mount", macCwd))

	require.Len(t, g.scripts, 1)
	assert.Equal(t, []string{"root"}, g.users)
	assert.Equal(t, render.VolumeMountScript(mounts), g.scripts[0])
	assert.Equal(t, []string{"alpha", "zeta"}, imgs.marked)
	assert.Empty(t, imgs.ensured, "the volumes stage changes no image")
	assert.Contains(t, logs.String(), "volumes: volume alpha: formatted")
	assert.Contains(t, logs.String(), "volumes: volume mid: mounted")
}

// A mount script that fails fails the stage with its stderr, and no
// volume is recorded as set up.
func TestMountVolumes_FailureCarriesStderrAndMarksNothing(t *testing.T) {
	imgs := newFakeVolumeImages()
	useFakeVolumeImages(t, imgs)
	g := &fakeScriptGuest{answer: func(string) (string, string, int) {
		return "", "volume alpha: disk /dev/vdb is missing\n", 1
	}}
	ops, macCwd := volumeOpsForTest(t, "proj-mount-fail", fmt.Sprintf(volumesYAML, "proj-mount-fail"), g)
	volumesStartedForTest(t, imgs, "proj-mount-fail", macCwd)

	err := ops.mountVolumes(t.Context(), "proj-mount-fail", macCwd)

	require.EqualError(t, err, "volumes: mount script exit 1: volume alpha: disk /dev/vdb is missing")
	assert.Empty(t, imgs.marked)
}

// A volume that cannot be recorded as set up fails the start: the next
// start would otherwise set it up again over what was written since.
func TestMountVolumes_MarkReadyFailureFails(t *testing.T) {
	imgs := newFakeVolumeImages()
	imgs.markErr = errors.New("disk full")
	useFakeVolumeImages(t, imgs)
	g := &fakeScriptGuest{answer: func(string) (string, string, int) { return "", "", 0 }}
	ops, macCwd := volumeOpsForTest(t, "proj-mark-fail", fmt.Sprintf(volumesYAML, "proj-mark-fail"), g)
	volumesStartedForTest(t, imgs, "proj-mark-fail", macCwd)

	err := ops.mountVolumes(t.Context(), "proj-mark-fail", macCwd)

	require.EqualError(t, err, "volumes: record volume alpha as set up: disk full")
}

// A project with no repos or volumes runs nothing in the guest.
func TestMountVolumes_NoneRunsNothing(t *testing.T) {
	g := &fakeScriptGuest{answer: func(string) (string, string, int) { return "", "", 0 }}
	ops, macCwd := volumeOpsForTest(t, "proj-no-vols", "project:\n  name: proj-no-vols\n", g)

	require.NoError(t, ops.mountVolumes(t.Context(), "proj-no-vols", macCwd))
	assert.Empty(t, g.scripts)
}

// The volumes stage mounts the images the VM booted with: an image that
// is gone or changed since, a VM devm did not record starting, or a
// config declaring other entries or sizes than it started with, fails
// it, and no image is made or grown.
func TestMountVolumes_RefusesImagesTheVMDidNotBootWith(t *testing.T) {
	const restart = "restart the project (devm stop, devm start)"
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, imgs *fakeVolumeImages, project string)
		want  string
	}{
		{"missing", func(_ *testing.T, imgs *fakeVolumeImages, _ string) { delete(imgs.images, "zeta") },
			"volume zeta: its image is not the one the VM was started with; " + restart},
		{"resized", func(_ *testing.T, imgs *fakeVolumeImages, _ string) {
			img := imgs.images["mid"]
			img.CapBytes = 2 * gib
			imgs.images["mid"] = img
		}, "volume mid: its image is not the one the VM was started with; " + restart},
		{"new uuid", func(_ *testing.T, imgs *fakeVolumeImages, _ string) {
			img := imgs.images["mid"]
			img.UUID = "uuid-other"
			imgs.images["mid"] = img
		}, "volume mid: its image is not the one the VM was started with; " + restart},
		{"no record", func(_ *testing.T, imgs *fakeVolumeImages, _ string) { imgs.boot = nil },
			"devm has no record of the disks this VM was started with, so it cannot tell which disk holds which volume; " + restart + " to attach alpha, mid, zeta"},
		{"added", func(t *testing.T, _ *fakeVolumeImages, project string) {
			cfg := parseTestConfig(t, fmt.Sprintf(volumesYAML, project)+"  beta: /srv/beta\n")
			require.NoError(t, WriteApplyingConfig(identity.Prod, project, cfg))
		}, "the VM was started with alpha (2G), mid (3G), zeta (10G); devm.yaml now declares alpha (2G), beta (10G), mid (3G), zeta (10G); " + restart + " to apply the change"},
		{"size changed", func(t *testing.T, _ *fakeVolumeImages, project string) {
			cfg := parseTestConfig(t, strings.Replace(fmt.Sprintf(volumesYAML, project), "size: 3G", "size: 4G", 1))
			require.NoError(t, WriteApplyingConfig(identity.Prod, project, cfg))
		}, "the VM was started with alpha (2G), mid (3G), zeta (10G); devm.yaml now declares alpha (2G), mid (4G), zeta (10G); " + restart + " to apply the change"},
		{"all removed", func(t *testing.T, _ *fakeVolumeImages, project string) {
			cfg := parseTestConfig(t, "project:\n  name: "+project+"\n")
			require.NoError(t, WriteApplyingConfig(identity.Prod, project, cfg))
		}, "the VM was started with alpha (2G), mid (3G), zeta (10G); devm.yaml now declares no repos or volumes; " + restart + " to apply the change"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			imgs := newFakeVolumeImages()
			useFakeVolumeImages(t, imgs)
			g := &fakeScriptGuest{answer: func(string) (string, string, int) { return "", "", 0 }}
			ops, macCwd := volumeOpsForTest(t, "proj-resized", fmt.Sprintf(volumesYAML, "proj-resized"), g)
			volumesStartedForTest(t, imgs, "proj-resized", macCwd)
			tc.setup(t, imgs, "proj-resized")

			err := ops.mountVolumes(t.Context(), "proj-resized", macCwd)

			require.EqualError(t, err, "volumes: "+tc.want)
			assert.Empty(t, imgs.ensured)
			assert.Empty(t, g.scripts)
			assert.Empty(t, imgs.marked)
		})
	}
}

// A volume removed from devm.yaml and approved while the VM runs, then
// an adopt in place (the guest rebooted): the VM still has every disk it
// started with, so mounting by the new list would put the next volume's
// path on the removed one's disk. The stage refuses, and the guest runs
// nothing.
func TestMountVolumes_AdoptAfterARemovalRefuses(t *testing.T) {
	imgs := newFakeVolumeImages()
	useFakeVolumeImages(t, imgs)
	g := &fakeScriptGuest{answer: func(string) (string, string, int) { return "", "", 0 }}
	const project = "proj-adopt-rm"
	ops, macCwd := volumeOpsForTest(t, project, fmt.Sprintf(volumesYAML, project), g)
	volumesStartedForTest(t, imgs, project, macCwd)

	// Approved without mid, no restart: the adopt provisions it.
	withoutMid := parseTestConfig(t, fmt.Sprintf("project:\n  name: %s\nvolumes:\n  zeta: /var/lib/zeta\n  alpha:\n    path: /srv/alpha\n    size: 2G\n", project))
	require.NoError(t, WriteApplyingConfig(identity.Prod, project, withoutMid))

	err := ops.mountVolumes(t.Context(), project, macCwd)

	require.EqualError(t, err, "volumes: the VM was started with alpha (2G), mid (3G), zeta (10G); devm.yaml now declares alpha (2G), zeta (10G); restart the project (devm stop, devm start) to apply the change")
	assert.Empty(t, g.scripts)
	assert.Empty(t, imgs.marked)
}

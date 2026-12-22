package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectdir"
	"github.com/mdubb86/devm/internal/volimage"
)

func TestRenderVolumes_EmptyPrintsHeaderOnly(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, renderVolumes(nil, &buf))
	assert.Equal(t, "NAME  KIND  GUEST PATH  SIZE  USED  STATE\n", buf.String())
}

// A kind this CLI does not know is a failure, never a blank column.
func TestRenderVolumes_UnknownKindFails(t *testing.T) {
	var buf bytes.Buffer
	err := renderVolumes([]*hostv1.Volume{{Name: "x", GuestPath: proto.String("/x")}}, &buf)
	require.EqualError(t, err, "volume ls: x has unknown kind VOLUME_KIND_UNSPECIFIED")
}

// A declared entry with no guest path is a failure, never a blank
// column.
func TestRenderVolumes_MissingGuestPathFails(t *testing.T) {
	var buf bytes.Buffer
	err := renderVolumes([]*hostv1.Volume{{Name: "x", Kind: hostv1.VolumeKind_VOLUME_KIND_VOLUME}}, &buf)
	require.EqualError(t, err, "volume ls: the daemon reported no guest path for x")
}

// Each row is the host's answer: the size and the space used in du
// units, "-" for the use of an entry with no image yet, and an orphan
// with no kind or guest path.
func TestRenderVolumes_Rows(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, renderVolumes([]*hostv1.Volume{
		{Name: "app", Kind: hostv1.VolumeKind_VOLUME_KIND_REPO, GuestPath: proto.String("/home/devm/myapp"), CapBytes: 10 << 30, AllocatedBytes: proto.Int64(3 << 20), Attached: true},
		{Name: "pg", Kind: hostv1.VolumeKind_VOLUME_KIND_VOLUME, GuestPath: proto.String("/var/lib/pg"), CapBytes: 20 << 30},
		{Name: "old", CapBytes: 5 << 30, AllocatedBytes: proto.Int64(2 << 30), Orphaned: true},
		{Name: "held", CapBytes: 1 << 30, AllocatedBytes: proto.Int64(1 << 20), Orphaned: true, Attached: true},
	}, &buf))
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	require.Len(t, lines, 5)
	assert.Equal(t, []string{"app", "repo", "/home/devm/myapp", "10.0G", "3.0M", "attached"}, strings.Fields(lines[1]))
	assert.Equal(t, []string{"pg", "volume", "/var/lib/pg", "20.0G", "-", "declared"}, strings.Fields(lines[2]))
	assert.Equal(t, []string{"old", "-", "-", "5.0G", "2.0G", "orphaned"}, strings.Fields(lines[3]))
	assert.True(t, strings.HasSuffix(lines[4], "orphaned (attached until stop)"), lines[4])
}

// volumeProject writes yaml as p's devm.yaml in a new project folder,
// approves it and makes `devm` resolve to it, returning the folder.
func volumeProject(t *testing.T, yaml string) string {
	t.Helper()
	projectRoot := filepath.Join(t.TempDir(), "proj")
	require.NoError(t, os.MkdirAll(projectRoot, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, "devm.yaml"), []byte(yaml), 0o644))
	require.NoError(t, approve.NewStore(cfg).Write("p", []byte(yaml), nil, nil, nil, nil, "user"))
	stubResolveProjectFn(t, "p", projectRoot)
	return projectRoot
}

// bootVolumes records names as the disks p's VM was started with, as a
// start would.
func bootVolumes(t *testing.T, names ...string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(identity.Prod.RuntimeDir(), "p", projectdir.Volumes), 0o700))
	store, err := volimage.Open(identity.Prod, "p")
	require.NoError(t, err)
	disks := []volimage.BootDisk{}
	for _, n := range names {
		disks = append(disks, volimage.BootDisk{Name: n, Path: "/imgs/" + n + ".img", UUID: "0f8fad5b-d9cb-469f-a165-70867728950e", CapBytes: 1 << 30})
	}
	require.NoError(t, store.RecordBoot(disks))
}

// volumeImage makes p's image called name, as a start would. The
// store's directory is made first, so opening it runs no tmutil.
func volumeImage(t *testing.T, name string) volimage.Image {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(identity.Prod.RuntimeDir(), "p", projectdir.Volumes), 0o700))
	store, err := volimage.Open(identity.Prod, "p")
	require.NoError(t, err)
	img, err := store.Ensure(name, 1<<30)
	require.NoError(t, err)
	return img
}

// `devm volume ls` invoked from a subdirectory of the project names the
// URL-nil primary repo after the discovered project root
// (LocalProject.MacCwd), never the raw os.Getwd() subdir, and shows an
// orphaned image.
func TestVolumeLs_UsesResolvedCwdNotSubdirGetwd(t *testing.T) {
	startResolveDaemon(t).Running = false
	projectRoot := volumeProject(t, "project:\n  name: p\nrepos:\n  app: {}\n")
	volumeImage(t, "old")
	subdir := filepath.Join(projectRoot, "sub", "deeper")
	require.NoError(t, os.MkdirAll(subdir, 0o755))
	t.Chdir(subdir)

	var runErr error
	out := captureStdout(t, func() { runErr = runE(volumeLsCmd, nil) })
	require.NoError(t, runErr)

	assert.Regexp(t, `app\s+repo\s+/home/devm/proj\s+10\.0G\s+-\s+declared`, out, "label must come from the resolved project root (MacCwd), not the raw os.Getwd() subdir")
	assert.Regexp(t, `old\s+-\s+-\s+1\.0G\s+\S+\s+orphaned`, out)
	assert.NotContains(t, out, "deeper")
}

// `devm volume ls` while another command on the project holds its lock
// says what it is waiting for, then lists once the lock is free.
func TestVolumeLs_SaysWhatItIsWaitingFor(t *testing.T) {
	locks := startResolveDaemon(t).Locks
	volumeProject(t, "project:\n  name: p\nvolumes:\n  data: {path: /var/lib/data}\n")
	out := captureWaiting(t)
	unlock := locks.Lock("p")

	done := make(chan error, 1)
	var listed string
	go func() {
		var err error
		listed = captureStdout(t, func() { err = runE(volumeLsCmd, nil) })
		done <- err
	}()
	awaitWaiting(t, out, unlock)
	assert.Equal(t, "waiting: p is busy: another devm command on p is running\n", out.String())
	unlock()
	require.NoError(t, <-done)
	assert.Contains(t, listed, "data")
}

// A refusal after the wait is shown as the daemon words it, every line.
func TestVolumeLs_RefusalAfterWaiting(t *testing.T) {
	locks := startResolveDaemon(t).Locks
	projectRoot := filepath.Join(t.TempDir(), "proj")
	require.NoError(t, os.MkdirAll(projectRoot, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, "devm.yaml"), []byte("project:\n  name: p\nenv:\n  A: guest\n"), 0o644))
	require.NoError(t, approve.NewStore(cfg).Write("p", []byte("project:\n  name: p\n"), nil, nil, nil, nil, "user"))
	stubResolveProjectFn(t, "p", projectRoot)
	out := captureWaiting(t)
	unlock := locks.Lock("p")

	done := make(chan error, 1)
	go func() { done <- runE(volumeLsCmd, nil) }()
	awaitWaiting(t, out, unlock)
	unlock()
	err := <-done
	require.Error(t, err)
	assert.Equal(t, approveRefusalText, err.Error())
}

// runVolumeRmCmd runs `devm volume rm` with args, --yes when yes.
func runVolumeRmCmd(t *testing.T, yes bool, args ...string) (string, error) {
	t.Helper()
	volumeRmYes = yes
	t.Cleanup(func() { volumeRmYes = false })
	var err error
	out := captureStdout(t, func() { err = runE(volumeRmCmd, args) })
	return out, err
}

// Without --yes, removing an orphan asks first, and with stdin not a
// terminal it is refused and the image kept; with --yes it is deleted.
func TestVolumeRm_NeedsYesWhenNotATTY(t *testing.T) {
	startResolveDaemon(t).Running = false
	volumeProject(t, "project:\n  name: p\n")
	img := volumeImage(t, "old")

	_, err := runVolumeRmCmd(t, false, "old")
	require.Error(t, err)
	assert.Equal(t, "stdin is not a terminal; pass --yes to run non-interactively", err.Error())
	assert.FileExists(t, img.Path)

	out, err := runVolumeRmCmd(t, true, "old")
	require.NoError(t, err)
	assert.Regexp(t, `^deleted volume old \(\S+ freed\)\n$`, out)
	assert.NoFileExists(t, img.Path)
}

// A name the listing does not show is still asked about: without --yes
// from a non-terminal it is refused before the daemon is asked.
func TestVolumeRm_AsksForANameNotListed(t *testing.T) {
	startResolveDaemon(t).Running = false
	volumeProject(t, "project:\n  name: p\n")

	_, err := runVolumeRmCmd(t, false, "nope")
	require.Error(t, err)
	assert.Equal(t, "stdin is not a terminal; pass --yes to run non-interactively", err.Error())
}

// An orphan the running VM still has attached is refused before the
// question, as the daemon words it, and its image kept.
func TestVolumeRm_AttachedIsRefusedBeforeAsking(t *testing.T) {
	startResolveDaemon(t).Running = true
	volumeProject(t, "project:\n  name: p\n")
	img := volumeImage(t, "old")
	bootVolumes(t, "old")

	_, err := runVolumeRmCmd(t, false, "old")
	require.Error(t, err)
	assert.Equal(t, "volume old is attached to the project's VM, or was when it last ran; run `devm stop` to detach it, then remove it", err.Error())
	assert.FileExists(t, img.Path)
}

// A declared name is refused as the daemon words it, and its image
// kept.
func TestVolumeRm_DeclaredIsRefused(t *testing.T) {
	startResolveDaemon(t).Running = false
	volumeProject(t, "project:\n  name: p\nvolumes:\n  data: {path: /var/lib/data}\n")
	img := volumeImage(t, "data")

	_, err := runVolumeRmCmd(t, true, "data")
	require.Error(t, err)
	assert.Equal(t, "volume data is still declared in devm.yaml; remove it there first", err.Error())
	assert.FileExists(t, img.Path)
}

// The volume and purge commands reach the host only through the daemon:
// neither file lists the VMs, reads under the host's runtime directory,
// opens the volume images or reads the applied config.
func TestVolumePurgeFiles_LeaveTheHostToTheDaemon(t *testing.T) {
	for _, file := range []string{"volume.go", "volume_transfer.go", "purge.go"} {
		for _, use := range hostOnlyUses(t, file, []string{"tart", "volimage"}, []string{"RuntimeDir", "GuestFacingConfig", "ConfigEntities", "RoutesForConfig"}) {
			t.Errorf("%s uses %s", file, use)
		}
	}
}

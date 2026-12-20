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
	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
)

func TestRenderVolumes_EmptyPrintsHeaderOnly(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, renderVolumes(nil, &buf))
	assert.Equal(t, "NAME  LABEL  KIND  GUEST PATH  MAC PATH  SIZE\n", buf.String())
}

// A kind this CLI does not know is a failure, never a blank column.
func TestRenderVolumes_UnknownKindFails(t *testing.T) {
	var buf bytes.Buffer
	err := renderVolumes([]*hostv1.Volume{{Name: "x", Label: "x", GuestPath: "/x"}}, &buf)
	require.EqualError(t, err, "volume ls: x has unknown kind VOLUME_KIND_UNSPECIFIED")
}

// Each row is the host's answer: a mirror's path and its size in du
// units, and a repo with no mirror with no Mac path and size "-".
func TestRenderVolumes_Rows(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, renderVolumes([]*hostv1.Volume{
		{Name: "app", Label: "myapp", Kind: hostv1.VolumeKind_VOLUME_KIND_REPO, GuestPath: "/home/devm/myapp", MacPath: proto.String("/mac/p/myapp"), Bytes: proto.Int64(3 * 1024 * 1024)},
		{Name: "extra", Label: "secondary", Kind: hostv1.VolumeKind_VOLUME_KIND_REPO, GuestPath: "/home/devm/secondary"},
		{Name: "pg", Label: "pg", Kind: hostv1.VolumeKind_VOLUME_KIND_VOLUME, GuestPath: "/var/lib/pg", MacPath: proto.String("/mac/p/pg"), Bytes: proto.Int64(2)},
		{Name: "logs", Label: "logs", Kind: hostv1.VolumeKind_VOLUME_KIND_VOLUME, GuestPath: "/var/log", MacPath: proto.String("/mac/p/logs"), SizeError: proto.String("open /mac/p/logs/x: permission denied\x1b[2J")},
	}, &buf))
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	require.Len(t, lines, 5)
	assert.True(t, strings.HasSuffix(lines[4], "unknown: open /mac/p/logs/x: permission denied\\x1b[2J"), lines[4])
	assert.Equal(t, []string{"app", "myapp", "repo", "/home/devm/myapp", "/mac/p/myapp", "3.0M"}, strings.Fields(lines[1]))
	// MAC PATH is blank and collapses out of the fields.
	assert.Equal(t, []string{"extra", "secondary", "repo", "/home/devm/secondary", "-"}, strings.Fields(lines[2]))
	assert.Equal(t, []string{"pg", "pg", "volume", "/var/lib/pg", "/mac/p/pg", "2B"}, strings.Fields(lines[3]))
}

// `devm volume ls` invoked from a subdirectory of the project names the
// URL-nil primary repo after the discovered project root
// (LocalProject.MacCwd), never the raw os.Getwd() subdir, and shows the
// host's mirror and its size.
func TestVolumeLs_UsesResolvedCwdNotSubdirGetwd(t *testing.T) {
	startResolveDaemon(t)

	projectRoot := filepath.Join(t.TempDir(), "proj")
	subdir := filepath.Join(projectRoot, "sub", "deeper")
	require.NoError(t, os.MkdirAll(subdir, 0o755))
	yaml := "project:\n  name: p\nrepos:\n  app: {}\n"
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, "devm.yaml"), []byte(yaml), 0o644))
	require.NoError(t, approve.NewStore(cfg).Write("p", []byte(yaml), nil, nil, nil, nil, "user"))
	mirror := host.MirrorMacDir(identity.Prod, "p", "proj")
	require.NoError(t, os.MkdirAll(mirror, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(mirror, "f"), []byte("12"), 0o644))

	stubResolveProjectFn(t, "p", projectRoot)
	t.Chdir(subdir)

	r, w, err := os.Pipe()
	require.NoError(t, err)
	origStdout := os.Stdout
	os.Stdout = w
	t.Cleanup(func() { os.Stdout = origStdout })

	runErr := runE(volumeLsCmd, nil)
	require.NoError(t, w.Close())
	os.Stdout = origStdout
	require.NoError(t, runErr)

	var buf bytes.Buffer
	_, err = buf.ReadFrom(r)
	require.NoError(t, err)
	out := buf.String()

	assert.Contains(t, out, "/home/devm/proj", "label must come from the resolved project root (MacCwd), not the raw os.Getwd() subdir")
	assert.Contains(t, out, mirror)
	assert.Regexp(t, `app\s+proj\s+repo.+2B`, out)
	assert.NotContains(t, out, "deeper")
}

// `devm volume ls` while another command on the project holds its lock
// says what it is waiting for, then lists once the lock is free.
func TestVolumeLs_SaysWhatItIsWaitingFor(t *testing.T) {
	locks := startResolveDaemon(t).Locks
	projectRoot := filepath.Join(t.TempDir(), "proj")
	require.NoError(t, os.MkdirAll(projectRoot, 0o755))
	yaml := "project:\n  name: p\nvolumes:\n  data: {path: /var/lib/data}\n"
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, "devm.yaml"), []byte(yaml), 0o644))
	require.NoError(t, approve.NewStore(cfg).Write("p", []byte(yaml), nil, nil, nil, nil, "user"))
	stubResolveProjectFn(t, "p", projectRoot)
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

// The volume and purge commands reach the host only through the daemon:
// neither file lists the VMs, reads under the host's runtime directory
// or reads the applied config.
func TestVolumePurgeFiles_LeaveTheHostToTheDaemon(t *testing.T) {
	for _, file := range []string{"volume.go", "purge.go"} {
		for _, use := range hostOnlyUses(t, file, []string{"tart"}, []string{"RuntimeDir", "GuestFacingConfig", "MirrorMacDir", "ConfigEntities", "RoutesForConfig"}) {
			t.Errorf("%s uses %s", file, use)
		}
	}
}

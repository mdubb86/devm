package host

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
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

// The host lists the approved config's repos and volumes, repos first
// then by name, each mirror with its path and the size of what is in
// it: a dotfile volume's sanitized label, a mirror no start has made
// yet as 0, and a repo with no mirror with neither.
func TestVolumeList_Sizes(t *testing.T) {
	hc := freshHost(t)
	macCwd := approveVolumesProject(t, "project:\n  name: p\n"+
		"repos:\n  app: {primary: true}\n  extra: {url: 'git@github.com:acme/secondary.git'}\n"+
		"volumes:\n  zeta: {path: /var/lib/zeta}\n  claude: {path: /home/devm/.claude}\n  data: {path: /var/lib/data}\n")
	data := MirrorMacDir(identity.Prod, "p", "data")
	require.NoError(t, os.MkdirAll(filepath.Join(data, "sub"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(data, "a"), []byte("12345"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(data, "sub", "b"), []byte("123"), 0o644))
	claude := MirrorMacDir(identity.Prod, "p", "claude")
	require.NoError(t, os.MkdirAll(claude, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(claude, "s.json"), []byte("{}"), 0o644))

	got, err := listVolumes(t, hc, &hostv1.VolumeListRequest{Project: "p", MacCwd: macCwd})
	require.NoError(t, err)

	type row struct {
		name, label, kind, guest string
		macPath                  *string
		bytes                    *int64
	}
	var rows []row
	for _, v := range got {
		rows = append(rows, row{v.GetName(), v.GetLabel(), v.GetKind().String(), v.GetGuestPath(), v.MacPath, v.Bytes})
	}
	path := func(label string) *string { p := MirrorMacDir(identity.Prod, "p", label); return &p }
	size := func(n int64) *int64 { return &n }
	assert.Equal(t, []row{
		{"app", "myproj", "VOLUME_KIND_REPO", "/home/devm/myproj", path("myproj"), size(0)},
		{"extra", "secondary", "VOLUME_KIND_REPO", "/home/devm/secondary", nil, nil},
		{"claude", "claude", "VOLUME_KIND_VOLUME", "/home/devm/.claude", path("claude"), size(2)},
		{"data", "data", "VOLUME_KIND_VOLUME", "/var/lib/data", path("data"), size(8)},
		{"zeta", "zeta", "VOLUME_KIND_VOLUME", "/var/lib/zeta", path("zeta"), size(0)},
	}, rows)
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

// lockedDir makes a directory under parent that cannot be read, and
// makes it readable again when the test ends.
func lockedDir(t *testing.T, parent string) string {
	t.Helper()
	dir := filepath.Join(parent, "locked")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "f"), []byte("123"), 0o644))
	require.NoError(t, os.Chmod(dir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	return dir
}

// A mirror with a part that cannot be read has an unknown size, with
// why, never the size of the rest; the other mirrors are sized.
func TestVolumeList_UnreadableMirrorSizeIsUnknown(t *testing.T) {
	hc := freshHost(t)
	macCwd := approveVolumesProject(t, "project:\n  name: p\nvolumes:\n  data: {path: /var/lib/data}\n  logs: {path: /var/lib/logs}\n")
	data := MirrorMacDir(identity.Prod, "p", "data")
	require.NoError(t, os.MkdirAll(data, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(data, "a"), []byte("12345"), 0o644))
	locked := lockedDir(t, data)
	errs := captureDaemonErrors(t)

	got, err := listVolumes(t, hc, &hostv1.VolumeListRequest{Project: "p", MacCwd: macCwd})
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Nil(t, got[0].Bytes)
	require.NotNil(t, got[0].SizeError)
	assert.Contains(t, got[0].GetSizeError(), locked)
	assert.Contains(t, got[0].GetSizeError(), "permission denied")
	assert.Contains(t, errs.String(), "size: "+data)
	assert.Equal(t, int64(0), got[1].GetBytes())
	assert.Nil(t, got[1].SizeError)
}

// The project's lock is free while the mirrors are sized: a large
// mirror does not keep the project's start, stop or reconcile waiting.
func TestVolumeList_LockFreeWhileSizing(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	macCwd := approveVolumesProject(t, "project:\n  name: p\nvolumes:\n  data: {path: /var/lib/data}\n")
	vl := &volumeLister{ident: identity.Prod, locks: NewProjectLocks()}
	var sized, free int
	orig := dirSizeFn
	dirSizeFn = func(context.Context, string) (int64, error) {
		sized++
		if unlock, ok := vl.locks.TryLock("p"); ok {
			free++
			unlock()
		}
		return 0, nil
	}
	t.Cleanup(func() { dirSizeFn = orig })

	_, err := vl.list(context.Background(), "p", macCwd, noWaitErr(t))
	require.NoError(t, err)
	assert.Equal(t, 1, sized)
	assert.Equal(t, 1, free, "the project's lock was held while a mirror was sized")
}

// Sizing stops when the caller goes away, and the listing fails with
// the context's error rather than reporting the size unknown.
func TestVolumeList_StopsWhenTheCallerGoesAway(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	macCwd := approveVolumesProject(t, "project:\n  name: p\nvolumes:\n  data: {path: /var/lib/data}\n")
	data := MirrorMacDir(identity.Prod, "p", "data")
	require.NoError(t, os.MkdirAll(data, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(data, "a"), []byte("1"), 0o644))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := dirSize(ctx, data)
	assert.ErrorIs(t, err, context.Canceled)
	_, err = (&volumeLister{ident: identity.Prod, locks: NewProjectLocks()}).list(ctx, "p", macCwd, noWaitErr(t))
	assert.ErrorIs(t, err, context.Canceled)
}

// noWaitErr is a waiting callback for a call on a project nothing
// holds: it fails the test if the call waits.
func noWaitErr(t *testing.T) func(string) error {
	return func(text string) error {
		t.Errorf("waited on a free project: %s", text)
		return nil
	}
}

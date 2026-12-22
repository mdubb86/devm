package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/schema"
)

// fakeVMNames is the host's VM listing: names, or the listing failing
// with err.
type fakeVMNames struct {
	names []string
	err   error
}

func (f *fakeVMNames) vmNames(context.Context) ([]string, error) { return f.names, f.err }

// purgeHost serves a host whose purges run with reg and vms, under a
// fresh HOME, and returns its client.
func purgeHost(t *testing.T, reg *StartStopRegistry, vms *fakeVMNames) hostv1.HostServiceClient {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, identity.Prod.EnsureRuntimeDir())
	hc, closeHost, err := Dial(&hostService{
		reg:    reg,
		purger: &purger{ident: identity.Prod, reg: reg, locks: NewProjectLocks(), vms: vms},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHost()) })
	return hc
}

// purgePlan is the host's purge plan.
func purgePlan(t *testing.T, hc hostv1.HostServiceClient) ([]*hostv1.PurgeItem, error) {
	t.Helper()
	resp, err := hc.PurgePlan(t.Context(), &hostv1.PurgePlanRequest{})
	return resp.GetItems(), err
}

// purge asks the host to purge projects, and returns the ones it did.
func purge(t *testing.T, hc hostv1.HostServiceClient, projects ...string) ([]string, error) {
	t.Helper()
	resp, err := hc.Purge(t.Context(), &hostv1.PurgeRequest{Projects: projects})
	return resp.GetPurged(), err
}

// projectDir makes project's directory under the runtime directory
// holding a file of size bytes.
func projectDir(t *testing.T, project string, size int) string {
	t.Helper()
	dir := filepath.Join(identity.Prod.RuntimeDir(), project)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "data"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "data", "f"), make([]byte, size), 0o644))
	return dir
}

// allocatedBytes is the disk space the file at path takes.
func allocatedBytes(t *testing.T, path string) int64 {
	t.Helper()
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(path, &st))
	return st.Blocks * 512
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

// writePurgeBaseline gives project a state file.
func writePurgeBaseline(t *testing.T, project string) {
	t.Helper()
	require.NoError(t, WriteStateSnapshot(identity.Prod, project, StateSnapshot{Cfg: schema.Config{Project: schema.Project{Name: project}}}))
}

type planRow struct {
	project string
	bytes   *int64
	reason  *string
}

func planRows(items []*hostv1.PurgeItem) []planRow {
	var rows []planRow
	for _, it := range items {
		rows = append(rows, planRow{it.GetProject(), it.Bytes, it.Reason})
	}
	return rows
}

func i64(n int64) *int64   { return &n }
func str(s string) *string { return &s }

// The plan lists every project directory, sorted: one with a VM, a
// state file, a running start or a running stop is kept with the
// reason; the rest are to purge, with their size. devm's own
// directories and dot directories are not projects.
func TestPurgePlan_SkipsLiveAndStarting(t *testing.T) {
	reg := &StartStopRegistry{}
	hc := purgeHost(t, reg, &fakeVMNames{names: []string{"live", "unrelated-vm"}})
	for _, p := range []string{"live", "baseline", "starting", "stopping", "orphan"} {
		projectDir(t, p, 5)
	}
	writePurgeBaseline(t, "baseline")
	require.NoError(t, reg.beginStart("starting", func() {}, func() error { return nil }))
	_, err := reg.beginStop("stopping", func() {})
	require.NoError(t, err)
	for reserved := range schema.ReservedProjectIDs {
		require.NoError(t, os.MkdirAll(filepath.Join(identity.Prod.RuntimeDir(), reserved, "x"), 0o700))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(identity.Prod.RuntimeDir(), ".hidden"), 0o700))

	items, err := purgePlan(t, hc)
	require.NoError(t, err)
	assert.Equal(t, []planRow{
		{"baseline", nil, str("state file exists")},
		{"live", nil, str("VM still exists")},
		{"orphan", i64(allocatedBytes(t, filepath.Join(identity.Prod.RuntimeDir(), "orphan", "data", "f"))), nil},
		{"starting", nil, str("a start is running")},
		{"stopping", nil, str("a stop is running")},
	}, planRows(items))
}

// With no project directory there is nothing in the plan, and the VMs
// are not listed.
func TestPurgePlan_Empty(t *testing.T) {
	hc := purgeHost(t, &StartStopRegistry{}, &fakeVMNames{err: errors.New("tart missing")})
	items, err := purgePlan(t, hc)
	require.NoError(t, err)
	assert.Empty(t, items)
}

// A VM listing that fails fails the plan: purge cannot tell a live
// project from a gone one.
func TestPurgePlan_VMListFails(t *testing.T) {
	hc := purgeHost(t, &StartStopRegistry{}, &fakeVMNames{err: errors.New("tart missing")})
	projectDir(t, "orphan", 1)
	_, err := purgePlan(t, hc)
	assert.Equal(t, codes.Internal, status.Code(err), "%v", err)
	assert.Contains(t, status.Convert(err).Message(), "tart missing")
}

func TestPurge_DeletesTheNamed(t *testing.T) {
	reg := &StartStopRegistry{}
	hc := purgeHost(t, reg, &fakeVMNames{})
	a := projectDir(t, "a", 1)
	b := projectDir(t, "b", 1)
	other := projectDir(t, "other", 1)

	purged, err := purge(t, hc, "b", "a")
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, purged)
	assert.NoDirExists(t, a)
	assert.NoDirExists(t, b)
	assert.DirExists(t, other)
	require.NoError(t, reg.beginStart("a", func() {}, func() error { return nil }), "a done purge lets a start begin")
}

// Each project's purge records carry that project; a purge is about
// several at once.
func TestPurge_RecordsCarryEachProject(t *testing.T) {
	hc := purgeHost(t, &StartStopRegistry{}, &fakeVMNames{})
	a := projectDir(t, "a", 1)
	projectDir(t, "b", 1)
	require.NoError(t, os.Chmod(filepath.Join(a, "data"), 0o500))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(a, "data"), 0o700) })
	records := captureRecords(t)

	_, err := purge(t, hc, "a", "b")
	require.Error(t, err)

	recs := records()
	assert.Equal(t, []string{"a"}, projectsOf(t, recs, "purge: delete a"))
	assert.Equal(t, []string{"b"}, projectsOf(t, recs, "purge: deleted b"))
}

// A project that was a candidate when the plan was made but is not one
// any more refuses the purge, with why, and nothing is deleted: not the
// changed one, nor the others asked for.
func TestPurge_RecheckRefusesChangedItem(t *testing.T) {
	for name, change := range map[string]struct {
		apply func(t *testing.T, reg *StartStopRegistry, vms *fakeVMNames)
		text  string
	}{
		"vm made": {func(_ *testing.T, _ *StartStopRegistry, vms *fakeVMNames) { vms.names = []string{"b"} },
			"nothing was purged: 'b' is kept now: VM still exists; run `devm purge` again"},
		"started": {func(t *testing.T, reg *StartStopRegistry, _ *fakeVMNames) {
			require.NoError(t, reg.beginStart("b", func() {}, func() error { return nil }))
		}, "nothing was purged: 'b' is kept now: a start is running; run `devm purge` again"},
		"stopping": {func(t *testing.T, reg *StartStopRegistry, _ *fakeVMNames) {
			_, err := reg.beginStop("b", func() {})
			require.NoError(t, err)
		}, "nothing was purged: 'b' is kept now: a stop is running; run `devm purge` again"},
		"baseline written": {func(t *testing.T, _ *StartStopRegistry, _ *fakeVMNames) { writePurgeBaseline(t, "b") },
			"nothing was purged: 'b' is kept now: state file exists; run `devm purge` again"},
		"dir gone": {func(t *testing.T, _ *StartStopRegistry, _ *fakeVMNames) {
			require.NoError(t, os.RemoveAll(filepath.Join(identity.Prod.RuntimeDir(), "b")))
		}, "nothing was purged: 'b' has no directory; run `devm purge` again"},
	} {
		t.Run(name, func(t *testing.T) {
			reg := &StartStopRegistry{}
			vms := &fakeVMNames{}
			hc := purgeHost(t, reg, vms)
			a := projectDir(t, "a", 1)
			projectDir(t, "b", 1)
			items, err := purgePlan(t, hc)
			require.NoError(t, err)
			require.Len(t, items, 2)

			change.apply(t, reg, vms)
			purged, err := purge(t, hc, "a", "b")
			requireStatus(t, err, codes.FailedPrecondition, change.text)
			assert.Empty(t, purged)
			assert.DirExists(t, a)
		})
	}
}

// Purge deletes only project directories, each named once: never one
// of devm's own, a dot directory, or a path outside the runtime
// directory.
func TestPurge_RejectsABadRequest(t *testing.T) {
	hc := purgeHost(t, &StartStopRegistry{}, &fakeVMNames{})
	for reserved := range schema.ReservedProjectIDs {
		require.NoError(t, os.MkdirAll(filepath.Join(identity.Prod.RuntimeDir(), reserved), 0o700))
	}
	projectDir(t, "a", 1)
	for name, projects := range map[string][]string{
		"none":     nil,
		"state":    {"state"},
		"secrets":  {"a", "secrets"},
		"dot":      {".hidden"},
		"escape":   {"../x"},
		"nested":   {"a/b"},
		"empty":    {""},
		"repeated": {"a", "a"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := purge(t, hc, projects...)
			assert.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
		})
	}
	for reserved := range schema.ReservedProjectIDs {
		assert.DirExists(t, filepath.Join(identity.Prod.RuntimeDir(), reserved))
	}
	assert.DirExists(t, filepath.Join(identity.Prod.RuntimeDir(), "a"))
}

// A candidate's size is the disk space it takes: a sparse volume image
// counts what it holds, not its length.
func TestPurgePlan_SizesSparseImagesByUse(t *testing.T) {
	hc := purgeHost(t, &StartStopRegistry{}, &fakeVMNames{})
	dir := projectDir(t, "orphan", 0)
	img := filepath.Join(dir, "volumes", "data.img")
	require.NoError(t, os.MkdirAll(filepath.Dir(img), 0o700))
	f, err := os.Create(img)
	require.NoError(t, err)
	_, err = f.Write(make([]byte, 1<<20))
	require.NoError(t, err)
	require.NoError(t, f.Truncate(10<<30))
	require.NoError(t, f.Close())

	items, err := purgePlan(t, hc)
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.NotNil(t, items[0].Bytes)
	assert.Equal(t, allocatedBytes(t, img), items[0].GetBytes())
	assert.GreaterOrEqual(t, items[0].GetBytes(), int64(1<<20))
	assert.Less(t, items[0].GetBytes(), int64(1<<30))
}

// A candidate lists the repo and volume images the purge deletes, by
// name, each with the space it uses; a kept project lists none.
func TestPurgePlan_ListsEachImage(t *testing.T) {
	hc := purgeHost(t, &StartStopRegistry{}, &fakeVMNames{names: []string{"live"}})
	projectDir(t, "live", 0)
	imagesMadeIn(t, "live", t.TempDir(), "app")
	projectDir(t, "orphan", 0)
	folder := t.TempDir()
	imagesMadeIn(t, "orphan", folder, "app")
	imagesMadeIn(t, "orphan", folder, "data")

	items, err := purgePlan(t, hc)
	require.NoError(t, err)
	require.Len(t, items, 2)
	assert.Empty(t, items[0].GetImages(), "a kept project lists nothing")
	var got []string
	for _, img := range items[1].GetImages() {
		got = append(got, img.GetName())
		assert.Equal(t, allocatedBytes(t, filepath.Join(identity.Prod.RuntimeDir(), "orphan", "volumes", img.GetName()+".img")), img.GetAllocatedBytes())
	}
	assert.Equal(t, []string{"app", "data"}, got)
	assert.Nil(t, items[1].ImagesError)
}

// Images that cannot be listed are reported unknown, with why, and
// logged; the plan still answers.
func TestPurgePlan_UnlistableImagesAreUnknown(t *testing.T) {
	hc := purgeHost(t, &StartStopRegistry{}, &fakeVMNames{})
	dir := projectDir(t, "orphan", 0)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "volumes"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "volumes", "data.img"), nil, 0o600))
	errs := captureDaemonErrors(t)

	items, err := purgePlan(t, hc)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Empty(t, items[0].GetImages())
	assert.Contains(t, items[0].GetImagesError(), "data.img has no entry in")
	assert.Contains(t, errs.String(), "purge: list the volume images")
}

// Sizing stops when the caller goes away.
func TestDirSize_StopsWhenTheCallerGoesAway(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := projectDir(t, "p", 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := dirSize(ctx, dir)
	assert.ErrorIs(t, err, context.Canceled)
}

// A candidate with a part that cannot be read has an unknown size,
// with why.
func TestPurgePlan_UnreadableSizeIsUnknown(t *testing.T) {
	hc := purgeHost(t, &StartStopRegistry{}, &fakeVMNames{})
	dir := projectDir(t, "orphan", 5)
	locked := lockedDir(t, dir)
	captureDaemonErrors(t)

	items, err := purgePlan(t, hc)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Nil(t, items[0].Bytes)
	assert.Contains(t, items[0].GetSizeError(), locked)
}

// A deletion that fails fails the purge, naming the project and what
// was deleted; the others are still deleted.
func TestPurge_FailedDeleteFailsAndNamesIt(t *testing.T) {
	hc := purgeHost(t, &StartStopRegistry{}, &fakeVMNames{})
	a := projectDir(t, "a", 1)
	b := projectDir(t, "b", 1)
	// a's data cannot be emptied: its directory is not writable.
	require.NoError(t, os.Chmod(filepath.Join(a, "data"), 0o500))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(a, "data"), 0o700) })
	errs := captureDaemonErrors(t)

	purged, err := purge(t, hc, "a", "b")
	require.Equal(t, codes.Internal, status.Code(err), "%v", err)
	msg := status.Convert(err).Message()
	assert.Contains(t, msg, "could not delete a: ")
	assert.Contains(t, msg, "permission denied")
	assert.Contains(t, msg, "(deleted: b)")
	assert.Empty(t, purged)
	assert.Contains(t, errs.String(), "purge: delete a")
	assert.DirExists(t, a)
	assert.NoDirExists(t, b)
}

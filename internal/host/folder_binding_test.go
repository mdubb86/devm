package host

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBindFolder_FirstBindThenSameNameOK(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	require.NoError(t, BindFolder(identity.Prod, "a", dir, failOnFolderSkip(t)))
	require.NoError(t, BindFolder(identity.Prod, "a", dir, failOnFolderSkip(t)))
	var bound *FolderBoundError
	err := BindFolder(identity.Prod, "b", dir, failOnFolderSkip(t))
	require.True(t, errors.As(err, &bound), "got %v", err)
	assert.Equal(t, "a", bound.Bound)
	assert.Equal(t, "b", bound.Requested)
}

// The folder is identified by what it is on disk, so a symlink to it,
// or another spelling the filesystem treats as the same folder, cannot
// pass it off as an unbound one.
func TestBindFolder_SymlinkAndCaseNameTheSameFolder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	parent := t.TempDir()
	dir := filepath.Join(parent, "proj")
	require.NoError(t, os.Mkdir(dir, 0o755))
	err := BindFolder(identity.Prod, "a", dir, failOnFolderSkip(t))
	require.NoError(t, err)

	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(dir, link))
	err = BindFolder(identity.Prod, "b", link, failOnFolderSkip(t))
	assert.Error(t, err)

	upper := filepath.Join(parent, strings.ToUpper("proj"))
	if _, err := os.Stat(upper); err == nil {
		err := BindFolder(identity.Prod, "b", upper, failOnFolderSkip(t))
		assert.Error(t, err, "a case-insensitive volume names one folder in any case")
	}
}

// A folder with no binding yet that a baseline already records under
// another project (started before folders were bound) belongs to that
// project.
func TestBindFolder_BaselineOfAnotherProjectOwnsTheFolder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	require.NoError(t, WriteStateSnapshot(identity.Prod, "a", StateSnapshot{MacCwd: dir}))
	var bound *FolderBoundError
	err := BindFolder(identity.Prod, "b", dir, failOnFolderSkip(t))
	require.True(t, errors.As(err, &bound))
	assert.Equal(t, "a", bound.Bound)
	require.NoError(t, BindFolder(identity.Prod, "a", dir, failOnFolderSkip(t)))
}

// TestReleaseProjectFolders_FolderStaysSeen pins the rename path after
// teardown: the folder is released for a new name, and its record keeps
// the torn-down project's last approval for `devm approve` to diff
// against.
func TestReleaseProjectFolders_FolderStaysSeen(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	err := BindFolder(identity.Prod, "a", dir, failOnFolderSkip(t))
	require.NoError(t, err)
	require.NoError(t, approve.NewStore(identity.Prod).Write("a", []byte("project:\n  name: a\n"), nil, []byte("install() { true; }\n"), nil, nil, "user"))

	require.NoError(t, ReleaseProjectFolders(identity.Prod, "a"))

	last, ok, err := FolderLastApproval(identity.Prod, dir)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "project:\n  name: a\n", string(last.DevmYAML))
	assert.Equal(t, "install() { true; }\n", string(last.DevmSH))
	require.NoError(t, BindFolder(identity.Prod, "b", dir, failOnFolderSkip(t)), "a released folder takes a new name")
}

// TestBindFolder_InsideRuntimeDirIsRefused pins that devm refuses a
// project folder inside its own data directory: the Mac mirrors of the
// guest's repos and volumes live there, and the guest writes them.
func TestBindFolder_InsideRuntimeDirIsRefused(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mirror := filepath.Join(identity.Prod.RuntimeDir(), "p", "app", "sub")
	require.NoError(t, os.MkdirAll(mirror, 0o755))
	var refused *FolderRefusedError
	err := BindFolder(identity.Prod, "evil", mirror, failOnFolderSkip(t))
	require.True(t, errors.As(err, &refused), "got %v", err)
	assert.Contains(t, err.Error(), "devm's own data")

	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(mirror, link))
	err = BindFolder(identity.Prod, "evil", link, failOnFolderSkip(t))
	require.True(t, errors.As(err, &refused), "a symlink into the data directory is refused too; got %v", err)
	require.True(t, errors.As(CheckFolderBinding(identity.Prod, "evil", mirror, failOnFolderSkip(t)), &refused))
}

// TestBindFolder_ProjectBoundToAnotherFolderIsRefused pins the other
// direction: a project bound to one folder is not started from another
// while that folder still exists.
func TestBindFolder_ProjectBoundToAnotherFolderIsRefused(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	home, other := t.TempDir(), t.TempDir()
	err := BindFolder(identity.Prod, "a", home, failOnFolderSkip(t))
	require.NoError(t, err)
	var bound *FolderBoundError
	err = BindFolder(identity.Prod, "a", other, failOnFolderSkip(t))
	require.True(t, errors.As(err, &bound), "got %v", err)
	assert.Contains(t, err.Error(), home)

	require.NoError(t, os.RemoveAll(home))
	err = BindFolder(identity.Prod, "a", other, failOnFolderSkip(t))
	require.NoError(t, err, "a binding whose folder is gone does not hold the project")
}

// TestBindFolder_UpgradeFallbackSkipsUnreadableBaselines pins that
// another project's broken baseline neither fails an unrelated start
// nor gets renamed without that project's lock.
func TestBindFolder_UpgradeFallbackSkipsUnreadableBaselines(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, os.MkdirAll(StateDir(identity.Prod), 0o700))
	corrupt := filepath.Join(StateDir(identity.Prod), "other.json")
	require.NoError(t, os.WriteFile(corrupt, []byte("{not json"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(StateDir(identity.Prod), "dir.json"), 0o700))

	var skipped []error
	err := BindFolder(identity.Prod, "a", t.TempDir(), func(err error) { skipped = append(skipped, err) })
	require.NoError(t, err)
	_, err = os.Stat(corrupt)
	assert.NoError(t, err, "another project's baseline must not be renamed")
	require.Len(t, skipped, 1, "the skipped baseline goes to the caller's reporter")
	assert.Contains(t, skipped[0].Error(), "baseline of other")
}

// TestBindFolder_UncheckableFolderFailsClosed pins that only a folder
// that is gone is passed over: one that cannot be checked (here, no
// permission) fails the folder check instead of releasing a binding or
// hiding a baseline's claim.
func TestBindFolder_UncheckableFolderFailsClosed(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	locked := t.TempDir()
	behind := filepath.Join(locked, "proj")
	require.NoError(t, os.Mkdir(behind, 0o755))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	t.Run("a baseline's folder", func(t *testing.T) {
		require.NoError(t, WriteStateSnapshot(identity.Prod, "other", StateSnapshot{MacCwd: behind}))
		t.Cleanup(func() { _ = RemoveStateCfg(identity.Prod, "other") })
		require.NoError(t, os.Chmod(locked, 0o000))
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		err := BindFolder(identity.Prod, "a", t.TempDir(), failOnFolderSkip(t))
		var refusal folderRefusal
		require.Error(t, err)
		assert.False(t, errors.As(err, &refusal), "a folder that cannot be checked is a failure, not a refusal")
		assert.ErrorIs(t, err, os.ErrPermission)
	})

	t.Run("the folder a project is bound to", func(t *testing.T) {
		err := BindFolder(identity.Prod, "b", behind, failOnFolderSkip(t))
		require.NoError(t, err)
		require.NoError(t, os.Chmod(locked, 0o000))
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		err = BindFolder(identity.Prod, "b", t.TempDir(), failOnFolderSkip(t))
		assert.ErrorIs(t, err, os.ErrPermission, "b keeps its folder while that folder cannot be checked")
	})
}

// TestFolderRecords_LockedAgainstOtherProcesses pins that record writes
// wait for the records' flock, which the CLI and the daemon both take:
// a holder on its own file descriptor, as another process would be,
// keeps a release from writing until it lets go.
func TestFolderRecords_LockedAgainstOtherProcesses(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	err := BindFolder(identity.Prod, "a", dir, failOnFolderSkip(t))
	require.NoError(t, err)
	require.NoError(t, approve.NewStore(identity.Prod).Write("a", []byte("project:\n  name: a\n"), nil, nil, nil, nil, "user"))

	f, err := os.OpenFile(filepath.Join(FolderRecordsDir(identity.Prod), ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, syscall.Flock(int(f.Fd()), syscall.LOCK_EX))

	done := make(chan error, 1)
	go func() { done <- ReleaseProjectFolders(identity.Prod, "a") }()
	select {
	case err := <-done:
		t.Fatalf("the release wrote while another process held the lock (err=%v)", err)
	case <-time.After(200 * time.Millisecond):
	}

	require.NoError(t, syscall.Flock(int(f.Fd()), syscall.LOCK_UN))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the release did not finish once the lock was free")
	}
	_, ok, err := FolderLastApproval(identity.Prod, dir)
	require.NoError(t, err)
	assert.True(t, ok)
}

// failOnFolderSkip is a SkipReporter for tests that expect the folder
// check to pass nothing over.
func failOnFolderSkip(t *testing.T) SkipReporter {
	t.Helper()
	return func(err error) { t.Errorf("folder check skipped: %v", err) }
}

// TestBindFolder_TwoBaselinesClaimingTheFolderRefuse pins that when two
// projects' baselines both record the folder, devm refuses and names
// both rather than guess.
func TestBindFolder_TwoBaselinesClaimingTheFolderRefuse(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	require.NoError(t, WriteStateSnapshot(identity.Prod, "a", StateSnapshot{MacCwd: dir}))
	require.NoError(t, WriteStateSnapshot(identity.Prod, "b", StateSnapshot{MacCwd: dir}))
	err := BindFolder(identity.Prod, "c", dir, failOnFolderSkip(t))
	var claimed *FolderClaimedTwiceError
	require.True(t, errors.As(err, &claimed), "got %v", err)
	assert.Contains(t, err.Error(), "a")
	assert.Contains(t, err.Error(), "b")
}

// folderProject names the project a command run in a folder acts on:
// the one the folder's record holds, bound or released by teardown. A
// working copy naming another is refused; a folder devm has never seen
// has had no guest write to it, so its devm.yaml's name stands.
func TestFolderProject(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	bound, released, unseen := t.TempDir(), t.TempDir(), t.TempDir()
	require.NoError(t, BindFolder(identity.Prod, "a", bound, failOnFolderSkip(t)))
	require.NoError(t, BindFolder(identity.Prod, "r", released, failOnFolderSkip(t)))
	require.NoError(t, ReleaseProjectFolders(identity.Prod, "r"))

	for _, tc := range []struct {
		name, folder, named, want, err string
	}{
		{"bound, same name", bound, "a", "a", ""},
		{"bound, renamed", bound, "b", "", "belongs to project a"},
		{"released, same name", released, "r", "r", ""},
		{"released, renamed", released, "s", "", "last held project r"},
		{"unseen", unseen, "n", "n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := folderProject(identity.Prod, tc.named, tc.folder, failOnFolderSkip(t))
			if tc.err != "" {
				var refusal folderRefusal
				require.True(t, errors.As(err, &refusal), "got %v", err)
				assert.Contains(t, err.Error(), tc.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

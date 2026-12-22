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
	"github.com/mdubb86/devm/internal/volimage"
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
// project folder inside its own data directory, which holds its state
// and the projects' volume images.
func TestBindFolder_InsideRuntimeDirIsRefused(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	inside := filepath.Join(identity.Prod.RuntimeDir(), "p", "app", "sub")
	require.NoError(t, os.MkdirAll(inside, 0o755))
	var refused *FolderRefusedError
	err := BindFolder(identity.Prod, "evil", inside, failOnFolderSkip(t))
	require.True(t, errors.As(err, &refused), "got %v", err)
	assert.Contains(t, err.Error(), "devm's own data")

	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(inside, link))
	err = BindFolder(identity.Prod, "evil", link, failOnFolderSkip(t))
	require.True(t, errors.As(err, &refused), "a symlink into the data directory is refused too; got %v", err)
	require.True(t, errors.As(CheckFolderBinding(identity.Prod, "evil", inside, failOnFolderSkip(t)), &refused))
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

// imagesMadeIn makes project's image called name as a start in folder
// would, claiming the store for that folder. The store's directory is
// made first, so opening it runs no tmutil.
func imagesMadeIn(t *testing.T, project, folder, name string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(identity.Prod.RuntimeDir(), project, "volumes"), 0o700))
	store, err := volimage.Open(identity.Prod, project)
	require.NoError(t, err)
	key, err := folderKey(folder)
	require.NoError(t, err)
	real, err := realFolderPath(folder)
	require.NoError(t, err)
	_, err = store.ClaimFolder(volimage.Folder{Key: key, Path: real}, folderGone)
	require.NoError(t, err)
	_, err = store.Ensure(name, 1<<30)
	require.NoError(t, err)
}

// A project torn down in one folder keeps its images; another folder
// that takes the name is refused, as approve, start and every other
// command check the folder, naming the old folder and how to free the
// name. The old folder still passes, and so does the new one once the
// images are gone.
func TestBindFolder_ImagesOfAnotherFolderRefuse(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	old, other := t.TempDir(), t.TempDir()
	require.NoError(t, BindFolder(identity.Prod, "a", old, failOnFolderSkip(t)))
	imagesMadeIn(t, "a", old, "app")
	require.NoError(t, ReleaseProjectFolders(identity.Prod, "a"))

	oldReal, err := realFolderPath(old)
	require.NoError(t, err)
	want := "project a's repos and volumes belong to the folder " + oldReal + "; run devm there, not in " + other + ". " +
		"A folder that replaces it at that same path (a re-clone, a restore, a new Mac) takes them over. " +
		"To free the name, delete them: `devm purge` once that project is torn down, or `devm volume rm <name>` for each one, run in that folder once its devm.yaml no longer declares it."
	for name, err := range map[string]error{
		"bind":  BindFolder(identity.Prod, "a", other, failOnFolderSkip(t)),
		"check": CheckFolderBinding(identity.Prod, "a", other, failOnFolderSkip(t)),
	} {
		var images *FolderImagesError
		require.True(t, errors.As(err, &images), "%s: got %v", name, err)
		assert.Equal(t, want, err.Error(), name)
		var conflict *ConflictError
		assert.ErrorAs(t, folderBindingError(err), &conflict, "%s: the user's to resolve", name)
	}

	require.NoError(t, BindFolder(identity.Prod, "a", old, failOnFolderSkip(t)), "the folder that made them keeps them")
	require.NoError(t, ReleaseProjectFolders(identity.Prod, "a"))
	require.NoError(t, os.RemoveAll(filepath.Join(identity.Prod.RuntimeDir(), "a")))
	require.NoError(t, BindFolder(identity.Prod, "a", other, failOnFolderSkip(t)), "purged images free the name")
}

// The project's folder deleted and made again at the same path (a
// re-clone, a restore, a new Mac: a new device and inode) is the
// project's folder: the folder check and approve let it through, and the
// start's claim takes the images over, records the new folder and logs
// it. A folder at another path stays refused.
func TestBindFolder_AFolderRemadeAtTheSamePathTakesOverTheImages(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	p := filepath.Join(t.TempDir(), "proj")
	require.NoError(t, os.Mkdir(p, 0o755))
	oldKey, err := folderKey(p)
	require.NoError(t, err)
	require.NoError(t, BindFolder(identity.Prod, "a", p, failOnFolderSkip(t)))
	imagesMadeIn(t, "a", p, "app")

	// Re-cloned: the old folder goes, a new one takes its path. A
	// placeholder keeps the old inode from being reused for it.
	require.NoError(t, os.Rename(p, p+".gone"))
	require.NoError(t, os.Mkdir(p, 0o755))
	newKey, err := folderKey(p)
	require.NoError(t, err)
	require.NotEqual(t, oldKey, newKey)

	require.NoError(t, CheckFolderBinding(identity.Prod, "a", p, failOnFolderSkip(t)))
	require.NoError(t, BindFolder(identity.Prod, "a", p, failOnFolderSkip(t)))
	require.NoError(t, os.RemoveAll(p+".gone"))
	logs := captureLog(t)
	cfg := parseTestConfig(t, "project:\n  name: a\nvolumes:\n  app: /srv/app\n")
	_, err = ensureVolumeDisks(t.Context(), identity.Prod, cfg, p)
	require.NoError(t, err)
	assert.Contains(t, logs.String(), "volumes: the folder at "+p+" ("+newKey+") took over the repo and volume images of the folder that was there ("+oldKey+")")
	require.NoError(t, volimage.CheckClaim(identity.Prod, "a", volimage.Folder{Key: newKey, Path: p}, func(volimage.Folder) (bool, error) {
		t.Fatal("the store records the new folder: nothing to take over")
		return false, nil
	}))

	require.NoError(t, ReleaseProjectFolders(identity.Prod, "a"))
	other := t.TempDir()
	err = CheckFolderBinding(identity.Prod, "a", other, failOnFolderSkip(t))
	var images *FolderImagesError
	require.ErrorAs(t, err, &images)
	realP, err := realFolderPath(p)
	require.NoError(t, err)
	assert.Equal(t, realP, images.Owner)
}

// caseInsensitive skips t unless dir's filesystem ignores case, as the
// Mac's default one does.
func caseInsensitive(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(strings.ToUpper(dir)); err != nil {
		t.Skipf("%s is on a case-sensitive filesystem", dir)
	}
}

// realFolderPath resolves symlinks and spells each component as its
// directory lists it.
func TestRealFolderPath(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	real := filepath.Join(base, "Real", "Proj")
	require.NoError(t, os.MkdirAll(real, 0o755))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(filepath.Join(base, "Real"), link))

	got, err := realFolderPath(filepath.Join(link, "Proj"))
	require.NoError(t, err)
	assert.Equal(t, real, got)

	caseInsensitive(t, base)
	got, err = realFolderPath(filepath.Join(base, "real", "proj"))
	require.NoError(t, err)
	assert.Equal(t, real, got)
}

// A symlink spelling names the folder it resolves to: images made
// through a link belong to the real folder, and a link later pointed at
// another folder of the same project.name does not take them over.
func TestBindFolder_ASymlinkSpellingNamesTheRealFolder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	for _, d := range []string{"one/proj", "two/proj"} {
		require.NoError(t, os.MkdirAll(filepath.Join(base, d), 0o755))
	}
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(filepath.Join(base, "one"), link))
	spelled := filepath.Join(link, "proj")
	imagesMadeIn(t, "a", spelled, "app")
	require.NoError(t, CheckFolderBinding(identity.Prod, "a", spelled, failOnFolderSkip(t)))

	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink(filepath.Join(base, "two"), link))
	err = CheckFolderBinding(identity.Prod, "a", spelled, failOnFolderSkip(t))
	var images *FolderImagesError
	require.ErrorAs(t, err, &images, "the link now names another folder")
	assert.Equal(t, filepath.Join(base, "one", "proj"), images.Owner)
	require.NoError(t, CheckFolderBinding(identity.Prod, "a", filepath.Join(base, "one", "proj"), failOnFolderSkip(t)), "the real folder keeps them")
}

// A re-clone at the same path reached by another case of its name (the
// Mac's filesystem ignores case) is the same path: it takes the images
// over.
func TestBindFolder_ADifferentCaseSpellingIsTheSamePath(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	caseInsensitive(t, base)
	p := filepath.Join(base, "Proj")
	require.NoError(t, os.Mkdir(p, 0o755))
	imagesMadeIn(t, "a", p, "app")

	require.NoError(t, os.Rename(p, p+".gone"))
	require.NoError(t, os.Mkdir(p, 0o755))
	lower := filepath.Join(base, "proj")
	require.NoError(t, CheckFolderBinding(identity.Prod, "a", lower, failOnFolderSkip(t)))
	_, err = ensureVolumeDisks(t.Context(), identity.Prod, parseTestConfig(t, "project:\n  name: a\nvolumes:\n  app: /srv/app\n"), lower)
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(p+".gone"))
}

// The refusal for a folder at the recorded path while the recorded
// folder is still there (which two folders cannot do) does not tell the
// user to run devm where they already are.
func TestFolderImagesError_SamePathWording(t *testing.T) {
	err := &FolderImagesError{Folder: "/p", Requested: "a", Owner: "/p/"}
	assert.NotContains(t, err.Error(), "not in /p")
	assert.Contains(t, err.Error(), "belong to the folder devm recorded at /p/, and that folder is still there as it was")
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

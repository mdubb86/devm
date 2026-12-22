package volimage

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/identity"
)

// fakeExclusion records every directory open asks to exclude from
// Time Machine, so no test runs tmutil.
type fakeExclusion struct{ dirs []string }

func (f *fakeExclusion) add(dir string) error {
	f.dirs = append(f.dirs, dir)
	return nil
}

func newStore(t *testing.T) *Store {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	s, err := open(identity.E2E, "proj", (&fakeExclusion{}).add)
	require.NoError(t, err)
	return s
}

func readIndex(t *testing.T, s *Store) index {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(s.dir, indexFile))
	require.NoError(t, err)
	var idx index
	require.NoError(t, json.Unmarshal(b, &idx))
	return idx
}

func TestEnsure_CreatesSparse(t *testing.T) {
	s := newStore(t)
	img, err := s.Ensure("data", 2*gib)
	require.NoError(t, err)

	assert.Equal(t, "data", img.Name)
	assert.Equal(t, filepath.Join(identity.E2E.RuntimeDir(), "proj", "volumes", "data.img"), img.Path)
	assert.Equal(t, 2*gib, img.CapBytes)
	assert.Less(t, img.AllocatedBytes, int64(1<<20))
	assert.Regexp(t, uuidRE, img.UUID)

	fi, err := os.Stat(img.Path)
	require.NoError(t, err)
	assert.Equal(t, 2*gib, fi.Size())
	assert.Equal(t, fs.FileMode(0600), fi.Mode().Perm())
	assert.Equal(t, img.UUID, readIndex(t, s).Images["data"].UUID)
}

func TestEnsure_Grows(t *testing.T) {
	s := newStore(t)
	first, err := s.Ensure("data", 2*gib)
	require.NoError(t, err)
	grown, err := s.Ensure("data", 3*gib)
	require.NoError(t, err)

	assert.Equal(t, 3*gib, grown.CapBytes)
	assert.Equal(t, first.UUID, grown.UUID)
	fi, err := os.Stat(grown.Path)
	require.NoError(t, err)
	assert.Equal(t, 3*gib, fi.Size())
}

func TestEnsure_RefusesShrink(t *testing.T) {
	s := newStore(t)
	img, err := s.Ensure("data", 3*gib)
	require.NoError(t, err)
	_, err = s.Ensure("data", 2*gib)

	var shrink *ShrinkError
	require.ErrorAs(t, err, &shrink)
	assert.Equal(t, ShrinkError{Name: "data", Have: 3 * gib, Want: 2 * gib}, *shrink)
	assert.EqualError(t, err, "volume data: size 2G is below the image's 3G; volumes can't shrink")
	fi, err := os.Stat(img.Path)
	require.NoError(t, err)
	assert.Equal(t, 3*gib, fi.Size())
}

func TestEnsure_Idempotent(t *testing.T) {
	s := newStore(t)
	first, err := s.Ensure("data", 2*gib)
	require.NoError(t, err)
	again, err := s.Ensure("data", 2*gib)
	require.NoError(t, err)
	assert.Equal(t, first, again)
	assert.Len(t, readIndex(t, s).Images, 1)
}

func TestEnsure_RefusesInvalidName(t *testing.T) {
	s := newStore(t)
	_, err := s.Ensure("../escape", 2*gib)
	assert.EqualError(t, err, `volume "../escape": not a valid repo or volume name`)
	_, err = os.Stat(filepath.Join(filepath.Dir(s.dir), "escape.img"))
	assert.ErrorIs(t, err, fs.ErrNotExist)
}

func TestEnsure_RefusesSizeNotWholeGiB(t *testing.T) {
	s := newStore(t)
	for _, size := range []int64{0, -gib, gib + 1} {
		_, err := s.Ensure("data", size)
		assert.ErrorContains(t, err, "is not a positive whole number of GiB", "size %d", size)
	}
	_, err := os.Stat(filepath.Join(s.dir, "data.img"))
	assert.ErrorIs(t, err, fs.ErrNotExist)
}

func TestOpen_ExcludesFromTimeMachineOnce(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	projectDir := filepath.Join(identity.E2E.RuntimeDir(), "proj")
	want := filepath.Join(projectDir, "volumes")
	var excluded []string
	exclude := func(dir string) error {
		// The final directory must not exist until it is excluded.
		_, err := os.Stat(want)
		require.ErrorIs(t, err, fs.ErrNotExist)
		fi, err := os.Stat(dir)
		require.NoError(t, err)
		require.True(t, fi.IsDir())
		excluded = append(excluded, dir)
		return nil
	}
	_, err := open(identity.E2E, "proj", exclude)
	require.NoError(t, err)
	s, err := open(identity.E2E, "proj", exclude)
	require.NoError(t, err)

	require.Len(t, excluded, 1)
	assert.Equal(t, projectDir, filepath.Dir(excluded[0]))
	assert.Equal(t, want, s.dir)
	fi, err := os.Stat(s.dir)
	require.NoError(t, err)
	assert.True(t, fi.IsDir())
	assert.Equal(t, fs.FileMode(0700), fi.Mode().Perm())
	entries, err := os.ReadDir(projectDir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "the temporary directory was renamed into place")
	assert.Equal(t, "volumes", entries[0].Name())
}

func TestOpen_ExclusionFailureFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	boom := errors.New("tmutil: boom")
	_, err := open(identity.E2E, "proj", func(string) error { return boom })
	require.ErrorIs(t, err, boom)
	entries, err := os.ReadDir(filepath.Join(identity.E2E.RuntimeDir(), "proj"))
	require.NoError(t, err)
	assert.Empty(t, entries, "the temporary directory is removed")

	// Nothing was left behind, so the next open retries the exclusion
	// rather than finding the directory and skipping it.
	fake := &fakeExclusion{}
	_, err = open(identity.E2E, "proj", fake.add)
	require.NoError(t, err)
	assert.Len(t, fake.dirs, 1)
}

// OpenExisting creates nothing: a project with no store has none, and
// an existing store is the one Open made.
func TestOpenExisting(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	_, ok, err := OpenExisting(identity.E2E, "proj")
	require.NoError(t, err)
	assert.False(t, ok)
	_, err = os.Stat(storeDir(identity.E2E, "proj"))
	assert.ErrorIs(t, err, fs.ErrNotExist)

	s, err := open(identity.E2E, "proj", (&fakeExclusion{}).add)
	require.NoError(t, err)
	img, err := s.Ensure("data", gib)
	require.NoError(t, err)
	existing, ok, err := OpenExisting(identity.E2E, "proj")
	require.NoError(t, err)
	require.True(t, ok)
	imgs, err := existing.List()
	require.NoError(t, err)
	assert.Equal(t, []Image{img}, imgs)
}

func TestList_Sorted(t *testing.T) {
	s := newStore(t)
	for _, n := range []string{"zeta", "alpha", "mid"} {
		_, err := s.Ensure(n, gib)
		require.NoError(t, err)
	}
	imgs, err := s.List()
	require.NoError(t, err)
	var names []string
	for _, img := range imgs {
		names = append(names, img.Name)
		assert.Equal(t, gib, img.CapBytes)
		assert.Equal(t, readIndex(t, s).Images[img.Name].UUID, img.UUID)
	}
	assert.Equal(t, []string{"alpha", "mid", "zeta"}, names)
}

func TestList_Empty(t *testing.T) {
	s := newStore(t)
	imgs, err := s.List()
	require.NoError(t, err)
	assert.Empty(t, imgs)
}

func TestRemove(t *testing.T) {
	s := newStore(t)
	keep, err := s.Ensure("keep", gib)
	require.NoError(t, err)
	gone, err := s.Ensure("gone", gib)
	require.NoError(t, err)

	require.NoError(t, s.Remove("gone"))
	_, err = os.Stat(gone.Path)
	assert.ErrorIs(t, err, fs.ErrNotExist)
	assert.Equal(t, map[string]entry{"keep": {UUID: keep.UUID}}, readIndex(t, s).Images)
	imgs, err := s.List()
	require.NoError(t, err)
	assert.Equal(t, []Image{keep}, imgs)
}

func TestRemove_UnknownNameFails(t *testing.T) {
	s := newStore(t)
	err := s.Remove("nope")
	assert.ErrorIs(t, err, fs.ErrNotExist)
}

func TestSetUUID(t *testing.T) {
	s := newStore(t)
	_, err := s.Ensure("data", gib)
	require.NoError(t, err)
	const restored = "0f8fad5b-d9cb-469f-a165-70867728950e"
	require.NoError(t, s.SetUUID("data", restored))

	assert.Equal(t, restored, readIndex(t, s).Images["data"].UUID)
	img, err := s.Ensure("data", gib)
	require.NoError(t, err)
	assert.Equal(t, restored, img.UUID)
}

func TestSetUUID_RefusesMalformed(t *testing.T) {
	s := newStore(t)
	img, err := s.Ensure("data", gib)
	require.NoError(t, err)
	err = s.SetUUID("data", "0F8FAD5B-D9CB-469F-A165-70867728950E")
	assert.ErrorContains(t, err, "not a lowercase version-4 UUID")
	assert.Equal(t, img.UUID, readIndex(t, s).Images["data"].UUID)
}

func TestSetUUID_UnknownNameFails(t *testing.T) {
	s := newStore(t)
	err := s.SetUUID("nope", "0f8fad5b-d9cb-469f-a165-70867728950e")
	assert.ErrorIs(t, err, fs.ErrNotExist)
}

func TestList_ImageWithoutIndexEntryFails(t *testing.T) {
	s := newStore(t)
	_, err := s.Ensure("data", gib)
	require.NoError(t, err)
	stray := filepath.Join(s.dir, "stray.img")
	require.NoError(t, os.WriteFile(stray, nil, 0600))

	_, err = s.List()
	assert.EqualError(t, err, "volume images: "+stray+" has no entry in "+filepath.Join(s.dir, "index.json"))
}

// A pending entry (an entry without its image) of one name blocks no
// other name: List leaves it out, another name's Ensure works, and
// Ensure of the pending name finishes its create.
func TestPendingEntry_BlocksNoOtherName(t *testing.T) {
	s := newStore(t)
	const recorded = "0f8fad5b-d9cb-469f-a165-70867728950e"
	require.NoError(t, os.WriteFile(filepath.Join(s.dir, indexFile), []byte(`{"images":{"b":{"uuid":"`+recorded+`"}}}`), 0600))

	imgs, err := s.List()
	require.NoError(t, err)
	assert.Empty(t, imgs, "a pending entry has no image to list")
	a, err := s.Ensure("a", gib)
	require.NoError(t, err)
	imgs, err = s.List()
	require.NoError(t, err)
	assert.Equal(t, []Image{a}, imgs)

	b, err := s.Ensure("b", gib)
	require.NoError(t, err)
	assert.Equal(t, recorded, b.UUID)
	imgs, err = s.List()
	require.NoError(t, err)
	assert.Equal(t, []Image{a, b}, imgs)
}

// SetUUID and MarkReady refuse a pending entry: its image does not
// exist yet.
func TestPendingEntry_SetUUIDAndMarkReadyRefuse(t *testing.T) {
	s := newStore(t)
	img, err := s.Ensure("data", gib)
	require.NoError(t, err)
	require.NoError(t, os.Remove(img.Path))

	missing := "volume data: " + img.Path + " does not exist yet: file does not exist"
	assert.EqualError(t, s.SetUUID("data", "0f8fad5b-d9cb-469f-a165-70867728950e"), missing)
	err = s.MarkReady("data")
	assert.EqualError(t, err, missing)
	assert.ErrorIs(t, err, fs.ErrNotExist)
}

// A crash after the entry is written and before the image is created
// leaves an entry without an image; Ensure of that name creates the
// image and keeps the recorded UUID.
func TestEnsure_CompletesPendingCreate(t *testing.T) {
	s := newStore(t)
	const recorded = "0f8fad5b-d9cb-469f-a165-70867728950e"
	require.NoError(t, os.WriteFile(filepath.Join(s.dir, indexFile), []byte(`{"images":{"data":{"uuid":"`+recorded+`"}}}`), 0600))

	img, err := s.Ensure("data", 2*gib)
	require.NoError(t, err)
	assert.Equal(t, recorded, img.UUID)
	assert.Equal(t, 2*gib, img.CapBytes)
	assert.Less(t, img.AllocatedBytes, int64(1<<20))
	imgs, err := s.List()
	require.NoError(t, err)
	assert.Equal(t, []Image{img}, imgs)
}

// A crash after the image is deleted and before its entry is removed
// leaves an entry without an image; Remove of that name drops the entry.
func TestRemove_CompletesPendingRemove(t *testing.T) {
	s := newStore(t)
	keep, err := s.Ensure("keep", gib)
	require.NoError(t, err)
	gone, err := s.Ensure("gone", gib)
	require.NoError(t, err)
	require.NoError(t, os.Remove(gone.Path))

	require.NoError(t, s.Remove("gone"))
	assert.Equal(t, map[string]entry{"keep": {UUID: keep.UUID}}, readIndex(t, s).Images)
	imgs, err := s.List()
	require.NoError(t, err)
	assert.Equal(t, []Image{keep}, imgs)
}

// Characters that are special to glob patterns in the project's path
// do not hide its images.
func TestList_PathWithGlobCharacters(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s, err := open(identity.E2E, "p[1]", (&fakeExclusion{}).add)
	require.NoError(t, err)
	img, err := s.Ensure("data", gib)
	require.NoError(t, err)
	imgs, err := s.List()
	require.NoError(t, err)
	assert.Equal(t, []Image{img}, imgs)
}

func TestList_MalformedIndexFails(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"unknown field": {`{"images":{},"extra":1}`, `json: unknown field "extra"`},
		"no images":     {`{}`, "has no images object"},
		"trailing":      {`{"images":{}} {}`, "content after the index object"},
		"bad uuid":      {`{"images":{"data":{"uuid":"not-a-uuid"}}}`, `records "not-a-uuid" for data, not a lowercase version-4 UUID`},
		"bad name":      {`{"images":{"../x":{"uuid":"0f8fad5b-d9cb-469f-a165-70867728950e"}}}`, `records "../x", not a valid repo or volume name`},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			require.NoError(t, os.WriteFile(filepath.Join(s.dir, indexFile), []byte(tc.body), 0600))
			_, err := s.List()
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestOpen_VolumesPathIsAFileFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := filepath.Join(identity.E2E.RuntimeDir(), "proj", "volumes")
	require.NoError(t, os.MkdirAll(filepath.Dir(dir), 0700))
	require.NoError(t, os.WriteFile(dir, nil, 0600))
	fake := &fakeExclusion{}
	_, err := open(identity.E2E, "proj", fake.add)
	assert.EqualError(t, err, "volume images: "+dir+" is not a directory")
	assert.Empty(t, fake.dirs)
}

func TestMarkReady(t *testing.T) {
	s := newStore(t)
	img, err := s.Ensure("data", gib)
	require.NoError(t, err)
	assert.False(t, img.Ready, "a new image is not ready")
	assert.False(t, readIndex(t, s).Images["data"].Ready)

	require.NoError(t, s.MarkReady("data"))
	assert.True(t, readIndex(t, s).Images["data"].Ready)
	imgs, err := s.List()
	require.NoError(t, err)
	require.Len(t, imgs, 1)
	assert.True(t, imgs[0].Ready)
	img, err = s.Ensure("data", 2*gib)
	require.NoError(t, err)
	assert.True(t, img.Ready, "growing an image keeps it ready")
}

func TestMarkReady_UnknownNameFails(t *testing.T) {
	s := newStore(t)
	assert.ErrorIs(t, s.MarkReady("nope"), fs.ErrNotExist)
}

// A pending create (an entry without its image) has a blank image to
// come: MarkReady refuses it, and Ensure finishes it as not ready even
// when the entry says ready, as it does after a crash mid-removal.
func TestReady_PendingCreateIsNotReady(t *testing.T) {
	s := newStore(t)
	const recorded = "0f8fad5b-d9cb-469f-a165-70867728950e"
	require.NoError(t, os.WriteFile(filepath.Join(s.dir, indexFile), []byte(`{"images":{"data":{"uuid":"`+recorded+`","ready":true}}}`), 0600))

	assert.ErrorContains(t, s.MarkReady("data"), "does not exist")
	img, err := s.Ensure("data", gib)
	require.NoError(t, err)
	assert.False(t, img.Ready)
	assert.Equal(t, entry{UUID: recorded}, readIndex(t, s).Images["data"])
}

func TestSetUUID_KeepsReady(t *testing.T) {
	s := newStore(t)
	_, err := s.Ensure("data", gib)
	require.NoError(t, err)
	require.NoError(t, s.MarkReady("data"))
	require.NoError(t, s.SetUUID("data", "0f8fad5b-d9cb-469f-a165-70867728950e"))
	assert.True(t, readIndex(t, s).Images["data"].Ready)
}

func TestGet(t *testing.T) {
	s := newStore(t)
	_, ok, err := s.Get("data")
	require.NoError(t, err)
	assert.False(t, ok, "no image yet")

	made, err := s.Ensure("data", 2*gib)
	require.NoError(t, err)
	got, ok, err := s.Get("data")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, made, got)
}

// A pending create has no image yet, and Get does not fail on it, so a
// caller can still Ensure it.
func TestGet_PendingCreateIsAbsent(t *testing.T) {
	s := newStore(t)
	require.NoError(t, os.WriteFile(filepath.Join(s.dir, indexFile), []byte(`{"images":{"data":{"uuid":"0f8fad5b-d9cb-469f-a165-70867728950e"}}}`), 0600))
	_, ok, err := s.Get("data")
	require.NoError(t, err)
	assert.False(t, ok)
}

// stillThere and gone stand for the folder check's answer about the
// recorded owner.
func stillThere(Folder) (bool, error) { return false, nil }
func gone(Folder) (bool, error)       { return true, nil }

// claimImage claims s for f and makes an image, as a start does.
func claimImage(t *testing.T, s *Store, f Folder) {
	t.Helper()
	_, err := s.ClaimFolder(f, stillThere)
	require.NoError(t, err)
	_, err = s.Ensure("data", gib)
	require.NoError(t, err)
}

// A store is claimed by the first folder; the same folder again, or at a
// new path, passes; a folder at another path is refused with the owner's
// path, whether or not the owner is still there.
func TestClaimFolder(t *testing.T) {
	s := newStore(t)
	a := Folder{Key: "1-2", Path: "/Users/me/a"}
	claimImage(t, s, a)
	_, err := s.ClaimFolder(a, stillThere)
	require.NoError(t, err)

	moved := Folder{Key: "1-2", Path: "/Users/me/a-moved"}
	_, err = s.ClaimFolder(moved, stillThere)
	require.NoError(t, err)
	assert.Equal(t, &moved, readIndex(t, s).Folder)

	for name, ownerGone := range map[string]OwnerGone{"owner there": stillThere, "owner gone": gone} {
		b := Folder{Key: "3-4", Path: "/Users/me/b"}
		_, err = s.ClaimFolder(b, ownerGone)
		var fe *FolderError
		require.ErrorAs(t, err, &fe, name)
		assert.Equal(t, FolderError{Owner: moved, Claimant: b}, *fe, name)
		assert.Equal(t, &moved, readIndex(t, s).Folder, "the refusal changes nothing")
		assert.ErrorAs(t, CheckClaim(identity.E2E, "proj", b, ownerGone), &fe, "the check refuses it too")
	}
}

// A folder at the owner's path that replaced it (a re-clone, a restore,
// a new Mac: a new device and inode) takes the images over: the claim
// records it and says whom it took them from, and the check, which the
// folder check runs, lets it through.
func TestClaimFolder_AReplacementAtTheSamePathTakesOver(t *testing.T) {
	s := newStore(t)
	old := Folder{Key: "1-2", Path: "/Users/me/p"}
	claimImage(t, s, old)
	recloned := Folder{Key: "9-9", Path: "/Users/me/p/"}

	require.NoError(t, CheckClaim(identity.E2E, "proj", recloned, gone))
	taken, err := s.ClaimFolder(recloned, gone)
	require.NoError(t, err)
	assert.Equal(t, &old, taken)
	assert.Equal(t, &recloned, readIndex(t, s).Folder)

	taken, err = s.ClaimFolder(recloned, gone)
	require.NoError(t, err)
	assert.Nil(t, taken, "the same folder again is no takeover")
}

// While the owner is still at its path, a folder there with another
// key is refused (two folders cannot share a path; the rule does not
// assume it).
func TestClaimFolder_TheOwnerStillThereKeepsItsImages(t *testing.T) {
	s := newStore(t)
	old := Folder{Key: "1-2", Path: "/Users/me/p"}
	claimImage(t, s, old)
	other := Folder{Key: "9-9", Path: "/Users/me/p"}

	_, err := s.ClaimFolder(other, stillThere)
	var fe *FolderError
	require.ErrorAs(t, err, &fe)
	assert.Equal(t, &old, readIndex(t, s).Folder)
	assert.ErrorAs(t, CheckClaim(identity.E2E, "proj", other, stillThere), &fe)
}

// Whether the owner is still there is asked only for a claimant at its
// path, and an error asking it fails the claim.
func TestClaimFolder_OwnerGoneIsAskedOnlyAtTheSamePath(t *testing.T) {
	s := newStore(t)
	claimImage(t, s, Folder{Key: "1-2", Path: "/Users/me/p"})
	asked := 0
	ask := func(Folder) (bool, error) { asked++; return false, errors.New("stat: denied") }

	_, err := s.ClaimFolder(Folder{Key: "9-9", Path: "/Users/me/q"}, ask)
	var fe *FolderError
	require.ErrorAs(t, err, &fe)
	assert.Zero(t, asked)

	_, err = s.ClaimFolder(Folder{Key: "9-9", Path: "/Users/me/p"}, ask)
	require.ErrorContains(t, err, "check whether the folder /Users/me/p is still there: stat: denied")
	assert.Equal(t, 1, asked)
}

// Once the last image is removed the store belongs to no folder, and
// another folder anywhere can claim it.
func TestClaimFolder_FreedByRemovingEveryImage(t *testing.T) {
	s := newStore(t)
	claimImage(t, s, Folder{Key: "1-2", Path: "/a"})
	require.NoError(t, s.Remove("data"))
	assert.Nil(t, readIndex(t, s).Folder)
	require.NoError(t, CheckClaim(identity.E2E, "proj", Folder{Key: "3-4", Path: "/b"}, stillThere))
	_, err := s.ClaimFolder(Folder{Key: "3-4", Path: "/b"}, stillThere)
	require.NoError(t, err)
}

// A claim written before the first image, whose create then failed,
// holds nothing: the check lets another folder through, and that
// folder's claim takes the store.
func TestClaimFolder_AClaimWithNoImagesBindsNoFolder(t *testing.T) {
	s := newStore(t)
	_, err := s.ClaimFolder(Folder{Key: "1-2", Path: "/a"}, stillThere)
	require.NoError(t, err)

	b := Folder{Key: "3-4", Path: "/b"}
	require.NoError(t, CheckClaim(identity.E2E, "proj", b, stillThere))
	_, err = s.ClaimFolder(b, stillThere)
	require.NoError(t, err)
	assert.Equal(t, &b, readIndex(t, s).Folder)
}

// Images that record no folder cannot be said to be anyone's: a claim
// is refused, saying how to delete them.
func TestClaimFolder_ImagesWithNoFolderRefuse(t *testing.T) {
	s := newStore(t)
	_, err := s.Ensure("data", gib)
	require.NoError(t, err)

	_, err = s.ClaimFolder(Folder{Key: "1-2", Path: "/a"}, gone)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "records no folder its images belong to, so devm cannot tell whose they are; run `devm teardown` and `devm purge` for this project to delete them, then start again")
	assert.Nil(t, readIndex(t, s).Folder)
}

func TestCheckClaim_NoStore(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, CheckClaim(identity.E2E, "proj", Folder{Key: "1-2", Path: "/a"}, stillThere))
}
func TestList_FolderWithNoKeyFails(t *testing.T) {
	s := newStore(t)
	require.NoError(t, os.WriteFile(filepath.Join(s.dir, indexFile), []byte(`{"folder":{"key":"","path":"/a"},"images":{}}`), 0600))
	_, err := s.List()
	assert.ErrorContains(t, err, "records a folder with no key or path")
}

func TestBoot_NoRecord(t *testing.T) {
	s := newStore(t)
	disks, ok, err := s.Boot()
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Nil(t, disks)
}

// The record keeps the disks in the order given, and an empty list is a
// record too: a VM started with no disks.
func TestBoot_RecordRoundTripsInOrder(t *testing.T) {
	s := newStore(t)
	disks := []BootDisk{
		{Name: "zeta", Path: "/i/zeta.img", UUID: "0f8fad5b-d9cb-469f-a165-70867728950e", CapBytes: gib},
		{Name: "alpha", Path: "/i/alpha.img", UUID: "7c9e6679-7425-40de-944b-e07fc1f90ae7", CapBytes: 2 * gib},
	}
	require.NoError(t, s.RecordBoot(disks))
	got, ok, err := s.Boot()
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, disks, got)

	require.NoError(t, s.RecordBoot(nil))
	got, ok, err = s.Boot()
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Empty(t, got)
}

func TestBoot_ClearRemovesTheRecord(t *testing.T) {
	s := newStore(t)
	require.NoError(t, s.ClearBoot(), "no record is not an error")
	require.NoError(t, s.RecordBoot([]BootDisk{{Name: "a", Path: "/i/a.img", UUID: "0f8fad5b-d9cb-469f-a165-70867728950e", CapBytes: gib}}))
	require.NoError(t, s.ClearBoot())
	_, ok, err := s.Boot()
	require.NoError(t, err)
	assert.False(t, ok)
}

// The record is neither an image nor the index: List passes over it.
func TestBoot_RecordIsNotAnImage(t *testing.T) {
	s := newStore(t)
	_, err := s.Ensure("data", gib)
	require.NoError(t, err)
	require.NoError(t, s.RecordBoot(nil))
	imgs, err := s.List()
	require.NoError(t, err)
	require.Len(t, imgs, 1)
}

func TestBoot_RefusesABadRecord(t *testing.T) {
	const u = "0f8fad5b-d9cb-469f-a165-70867728950e"
	for name, tc := range map[string]struct {
		disks []BootDisk
		want  string
	}{
		"bad name":  {[]BootDisk{{Name: "../x", Path: "/i", UUID: u, CapBytes: gib}}, `not a valid repo or volume name`},
		"twice":     {[]BootDisk{{Name: "a", Path: "/i", UUID: u, CapBytes: gib}, {Name: "a", Path: "/j", UUID: u, CapBytes: gib}}, "volume a: listed twice"},
		"bad uuid":  {[]BootDisk{{Name: "a", Path: "/i", UUID: "x", CapBytes: gib}}, `"x" is not a lowercase version-4 UUID`},
		"zero size": {[]BootDisk{{Name: "a", Path: "/i", UUID: u}}, "size 0 bytes is not positive"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			assert.ErrorContains(t, s.RecordBoot(tc.disks), tc.want)
			b, err := json.Marshal(bootRecord{Disks: tc.disks})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(s.dir, bootFile), b, 0600))
			_, _, err = s.Boot()
			assert.ErrorContains(t, err, tc.want)
		})
	}
	for name, tc := range map[string]struct{ body, want string }{
		"unknown field": {`{"disks":[],"extra":1}`, `json: unknown field "extra"`},
		"no disks":      {`{}`, "has no disks list"},
		"trailing":      {`{"disks":[]} {}`, "content after the record"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			require.NoError(t, os.WriteFile(filepath.Join(s.dir, bootFile), []byte(tc.body), 0600))
			_, _, err := s.Boot()
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

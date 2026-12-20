package syncguard

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/mdubb86/devm/internal/syncguard/syncguardtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------- fixtures ----------

func newPair(t *testing.T, mac, guest map[string]string) (string, *syncguardtest.Guest) {
	t.Helper()
	macRoot, guestRoot := t.TempDir(), t.TempDir()
	syncguardtest.WriteTree(t, macRoot, mac)
	syncguardtest.WriteTree(t, guestRoot, guest)
	return macRoot, &syncguardtest.Guest{T: t, Root: guestRoot}
}

func conflictPaths(r Result) []string {
	var ps []string
	for _, c := range r.Conflicts {
		ps = append(ps, c.Path)
	}
	return ps
}

// defaultIgnores stands in for mutagen.DefaultIgnores plus a repo's
// own ignore list, without importing internal/mutagen.
var defaultIgnores = []string{"**/node_modules/", "**/.venv/", "**/__pycache__/", "*.pyc"}

// ---------- Check ----------

// The reported field case: the guest has thousands of entries under
// ignored directories plus caches and pack files the Mac mirror lacks.
// None of it exists on both sides with different content, so the
// guard must pass.
func TestCheck_GuestOnlyAndIgnoredContent_Passes(t *testing.T) {
	src := map[string]string{"README.md": "hi", "src/app.py": "print(1)\n", ".git/HEAD": "ref: refs/heads/main\n"}
	guest := map[string]string{
		"node_modules/a/index.js":     "x",
		"apps/web/node_modules/b.js":  "y",
		".venv/lib/site.py":           "z",
		"src/__pycache__/app.pyc":     "bytecode",
		".ruff_cache/0.1/abc":         "cache",
		".git/objects/pack/pack-1.pk": "pack",
	}
	for k, v := range src {
		guest[k] = v
	}
	macRoot, g := newPair(t, src, guest)

	res, err := Check(macRoot, g.Root, append(defaultIgnores, "apps/web/node_modules"), g.Exec)
	require.NoError(t, err)
	assert.True(t, res.OK(), "reason: %s", res.Reason())
	assert.Equal(t, 5, res.MacEntries, "3 files plus the src/ and .git/ directories")
	// The 5 shared entries, apps/ and apps/web/ (their node_modules is
	// ignored), .ruff_cache/{,0.1/,0.1/abc} and .git/objects/{,pack/,pack/pack-1.pk}.
	assert.Equal(t, 13, res.GuestEntries)
	assert.Equal(t, 3, res.Hashed, "every file present on both sides with equal size is hashed")
}

func TestCheck_ContentDiffersAtEqualSize_Rejects(t *testing.T) {
	macRoot, g := newPair(t,
		map[string]string{"a.txt": "AAAA", "same.txt": "same"},
		map[string]string{"a.txt": "BBBB", "same.txt": "same"},
	)
	res, err := Check(macRoot, g.Root, nil, g.Exec)
	require.NoError(t, err)
	assert.False(t, res.OK())
	assert.Equal(t, []string{"a.txt"}, conflictPaths(res))
	assert.Equal(t, "content differs", res.Conflicts[0].Reason)
	assert.Contains(t, res.Reason(), "a.txt (content differs)")
}

// A size difference is a content difference without hashing.
func TestCheck_ContentDiffersBySize_RejectsWithoutHashing(t *testing.T) {
	macRoot, g := newPair(t, map[string]string{"a.txt": "short"}, map[string]string{"a.txt": "much longer"})
	res, err := Check(macRoot, g.Root, nil, g.Exec)
	require.NoError(t, err)
	assert.Equal(t, []string{"a.txt"}, conflictPaths(res))
	assert.Equal(t, "content differs", res.Conflicts[0].Reason)
	assert.Empty(t, g.Hashed, "a size mismatch needs no hash round trip")
}

func TestCheck_TypeDiffers_Rejects(t *testing.T) {
	macRoot, g := newPair(t,
		map[string]string{"x": "file", "l": "file"},
		map[string]string{"x/": "", "x/inner": "i", "l": "->elsewhere"},
	)
	res, err := Check(macRoot, g.Root, nil, g.Exec)
	require.NoError(t, err)
	assert.Equal(t, []string{"l", "x"}, conflictPaths(res), "x/inner is guest-only and copied, not a conflict")
	assert.Equal(t, "mac has a file, guest has a symlink", res.Conflicts[0].Reason)
	assert.Equal(t, "mac has a file, guest has a directory", res.Conflicts[1].Reason)
}

func TestCheck_ExecutableBitDiffers_Rejects(t *testing.T) {
	macRoot, g := newPair(t, map[string]string{"run.sh": "echo"}, map[string]string{"run.sh*": "echo"})
	res, err := Check(macRoot, g.Root, nil, g.Exec)
	require.NoError(t, err)
	assert.Equal(t, []string{"run.sh"}, conflictPaths(res))
	assert.Equal(t, "executable bit differs", res.Conflicts[0].Reason)
}

func TestCheck_SymlinkTargetDiffers_Rejects(t *testing.T) {
	macRoot, g := newPair(t, map[string]string{"l": "->one"}, map[string]string{"l": "->two"})
	res, err := Check(macRoot, g.Root, nil, g.Exec)
	require.NoError(t, err)
	assert.Equal(t, []string{"l"}, conflictPaths(res))
	assert.Equal(t, "symlink target differs", res.Conflicts[0].Reason)
}

// A differing file inside an ignored directory is never touched by
// the sync, so it is not a conflict — and is never hashed.
func TestCheck_ConflictUnderIgnoredDir_Passes(t *testing.T) {
	macRoot, g := newPair(t,
		map[string]string{"node_modules/x/a.js": "AAAA"},
		map[string]string{"node_modules/x/a.js": "BBBB"},
	)
	res, err := Check(macRoot, g.Root, defaultIgnores, g.Exec)
	require.NoError(t, err)
	assert.True(t, res.OK(), "reason: %s", res.Reason())
	assert.Empty(t, g.Hashed)
}

// A negated pattern brings a path back under sync, so a difference
// there is a conflict again.
func TestCheck_NegatedPatternUnignores(t *testing.T) {
	macRoot, g := newPair(t,
		map[string]string{"gen/keep.txt": "AAAA", "gen/drop.txt": "AAAA"},
		map[string]string{"gen/keep.txt": "BBBB", "gen/drop.txt": "BBBB"},
	)
	res, err := Check(macRoot, g.Root, []string{"gen/*.txt", "!gen/keep.txt"}, g.Exec)
	require.NoError(t, err)
	assert.Equal(t, []string{"gen/keep.txt"}, conflictPaths(res))
}

func TestCheck_EmptySides_Pass(t *testing.T) {
	macRoot, g := newPair(t, map[string]string{"a": "1"}, nil)
	res, err := Check(macRoot, g.Root, nil, g.Exec)
	require.NoError(t, err)
	assert.True(t, res.OK())

	missingMac := filepath.Join(t.TempDir(), "absent")
	g2 := &syncguardtest.Guest{T: t, Root: filepath.Join(t.TempDir(), "absent")}
	res, err = Check(missingMac, g2.Root, nil, g2.Exec)
	require.NoError(t, err)
	assert.True(t, res.OK())
	assert.Zero(t, res.MacEntries)
	assert.Zero(t, res.GuestEntries)
}

func TestCheck_InvalidIgnorePattern_Errors(t *testing.T) {
	macRoot, g := newPair(t, map[string]string{"a": "1"}, map[string]string{"a": "1"})
	_, err := Check(macRoot, g.Root, []string{"!"}, g.Exec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ignore")
}

func TestCheck_GuestScriptFailure_Errors(t *testing.T) {
	macRoot := t.TempDir()
	failing := func(string) (string, string, int, error) { return "", "find: permission denied", 1, nil }
	_, err := Check(macRoot, "/srv/x", nil, failing)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "permission denied")
}

func TestResultReason_TruncatesLongLists(t *testing.T) {
	var r Result
	for i := 0; i < 15; i++ {
		r.Conflicts = append(r.Conflicts, Conflict{Path: fmt.Sprintf("f%02d", i), Reason: "content differs"})
	}
	reason := r.Reason()
	assert.True(t, strings.HasPrefix(reason, "15 paths would be overwritten in the guest by the Mac copy: f00 (content differs), "), reason)
	assert.Contains(t, reason, "f09 (content differs)")
	assert.NotContains(t, reason, "f10")
	assert.True(t, strings.HasSuffix(reason, "and 5 more"), reason)
}

// ---------- wire format ----------

// Paths with newlines, tabs and quotes survive the guest listing and
// hash round trip.
func TestCheck_AwkwardPathNames(t *testing.T) {
	names := map[string]string{"new\nline": "AAAA", "tab\there": "same", "it's": "same"}
	guest := map[string]string{"new\nline": "BBBB", "tab\there": "same", "it's": "same"}
	macRoot, g := newPair(t, names, guest)
	res, err := Check(macRoot, g.Root, nil, g.Exec)
	require.NoError(t, err)
	assert.Equal(t, []string{"new\nline"}, conflictPaths(res))
	sort.Strings(g.Hashed)
	assert.Equal(t, []string{"it's", "new\nline", "tab\there"}, g.Hashed)
}

func TestParseGuestList_RejectsUnknownType(t *testing.T) {
	_, err := parseGuestList("z\x00644\x000\x00\x00weird\x00")
	require.Error(t, err)
}

func TestParseGuestList_RejectsTruncatedRecord(t *testing.T) {
	for _, listing := range []string{"f\x00644\x003\x00", "f\x00644\x003\x00\x00a"} {
		_, err := parseGuestList(listing)
		require.Error(t, err, "%q", listing)
	}
}

func TestParseGuestHashes_RejectsBadSeparator(t *testing.T) {
	_, err := parseGuestHashes(strings.Repeat("a", 64) + " *bin\x00")
	require.Error(t, err)
}

// The guest root is single-quoted into the scripts; a hostile path
// cannot break out of the quoting.
func TestGuestScripts_QuoteRoot(t *testing.T) {
	root := "/srv/$(touch x) it's"
	for _, s := range []string{guestListScript(root), guestHashScript(root, []string{"a"}), guestEmptyScript(root)} {
		assert.Contains(t, s, `set -- '/srv/$(touch x) it'\''s'`)
	}
}

// ---------- emptiness ----------

func TestMacEmpty(t *testing.T) {
	root := t.TempDir()
	empty, err := MacEmpty(root)
	require.NoError(t, err)
	assert.True(t, empty)

	empty, err = MacEmpty(filepath.Join(root, "absent"))
	require.NoError(t, err)
	assert.True(t, empty)

	syncguardtest.WriteTree(t, root, map[string]string{"node_modules/x": "1"})
	empty, err = MacEmpty(root)
	require.NoError(t, err)
	assert.False(t, empty, "emptiness is raw: ignored content still makes a directory non-empty")
}

func TestGuestEmpty(t *testing.T) {
	g := &syncguardtest.Guest{T: t, Root: t.TempDir()}
	empty, err := GuestEmpty(g.Exec, g.Root)
	require.NoError(t, err)
	assert.True(t, empty)

	syncguardtest.WriteTree(t, g.Root, map[string]string{"a": "1"})
	empty, err = GuestEmpty(g.Exec, g.Root)
	require.NoError(t, err)
	assert.False(t, empty)

	garbled := func(string) (string, string, int, error) { return "maybe\n", "", 0, nil }
	_, err = GuestEmpty(garbled, "/x")
	require.Error(t, err)
}

// A listing with more entries than the cap fails, naming the cap,
// before the host builds a tree for it.
func TestParseGuestList_FailsPastTheEntryCap(t *testing.T) {
	rec := "f\x00644\x001\x00\x00a\x00"
	_, err := parseGuestListCapped(strings.Repeat(rec, 3), 3)
	require.NoError(t, err)

	_, err = parseGuestListCapped(strings.Repeat(rec, 4), 3)
	var over *TooManyEntriesError
	require.ErrorAs(t, err, &over)
	assert.Equal(t, 3, over.Limit)
}

// Records split on NUL keep every field, including empty ones, and the
// tree holds each path once.
func TestParseGuestList_ReadsEveryRecord(t *testing.T) {
	got, err := parseGuestList("f\x00755\x003\x00\x00bin/x\x00l\x00777\x002\x00../y\x00link\x00d\x00755\x000\x00\x00dir\x00")
	require.NoError(t, err)
	assert.Equal(t, tree{
		"bin/x": {kind: kindFile, size: 3, executable: true},
		"link":  {kind: kindSymlink, target: "../y"},
		"dir":   {kind: kindDir},
	}, got)
}

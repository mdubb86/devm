package reconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/gittest"
	"github.com/mdubb86/devm/internal/guesthost"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/mutagen/mutagentest"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------- fakes ----------

// fakeMutagenCLI builds a *mutagen.CLI whose Exec dispatches on the
// mutagen subcommand to canned behavior, recording every
// create/flush/terminate/resume call it sees. Mirrors
// host/mutagen_sessions_test.go's scriptedCLI.
type fakeMutagenCLI struct {
	listSessions []mutagen.SyncSession
	// listJSON, when set, is returned verbatim by `sync list` in place
	// of the rows built from listSessions.
	listJSON       string
	createArgs     [][]string
	resumeCalls    []string
	flushCalls     []string
	terminateCalls []string
	// flushErrs, keyed by session ID, makes that session's flush fail
	// with this message.
	flushErrs map[string]string
}

func (f *fakeMutagenCLI) build() *mutagen.CLI {
	return &mutagen.CLI{
		Binary: "mutagen",
		Exec: func(ctx context.Context, bin string, args []string, env []string) (string, string, int, error) {
			if len(args) >= 2 && args[0] == "sync" {
				switch args[1] {
				case "list":
					if f.listJSON != "" {
						return f.listJSON, "", 0, nil
					}
					rows := []map[string]any{}
					for _, sess := range f.listSessions {
						if !mutagentest.Matches(sess, mutagentest.Selector(args)) {
							continue
						}
						rows = append(rows, map[string]any{
							"identifier": sess.ID, "name": sess.Name, "labels": sess.Labels, "status": sess.Status,
							"paused": sess.Paused, "beta": map[string]any{"host": sess.BetaHost},
						})
					}
					b, _ := json.Marshal(rows)
					return string(b), "", 0, nil
				case "create":
					f.createArgs = append(f.createArgs, append([]string{}, args...))
					return "Created session sess-new\n", "", 0, nil
				case "resume":
					f.resumeCalls = append(f.resumeCalls, args[2])
					// A resumed session is unpaused and synchronizing, as
					// mutagen lists it once both ends are connected.
					for i := range f.listSessions {
						if f.listSessions[i].ID == args[2] {
							f.listSessions[i].Paused = false
							f.listSessions[i].Status = "watching"
						}
					}
					return "", "", 0, nil
				case "flush":
					f.flushCalls = append(f.flushCalls, args[2])
					if msg, ok := f.flushErrs[args[2]]; ok {
						return "", msg, 1, nil
					}
					return "", "", 0, nil
				case "terminate":
					f.terminateCalls = append(f.terminateCalls, args[2])
					// Simulate the session actually disappearing so a
					// subsequent SyncList in the same call (e.g. a
					// terminate-then-recreate flow) doesn't still see it.
					kept := f.listSessions[:0]
					for _, s := range f.listSessions {
						if s.ID != args[2] {
							kept = append(kept, s)
						}
					}
					f.listSessions = kept
					return "", "", 0, nil
				}
			}
			return "", "", 0, fmt.Errorf("fakeMutagenCLI: unhandled args %v", args)
		},
	}
}

// recordingExec is a fake RunScript: it records every script it's
// asked to run and answers syncguard's guest probes. A populated guest
// holds one file the Mac mirror lacks, which the guard passes; every
// other script (mkdir, mv, git clone) just succeeds.
type recordingExec struct {
	scripts        []string
	guestPopulated bool
}

func (r *recordingExec) exec() RunScript {
	return func(script string) (string, string, int, error) {
		r.scripts = append(r.scripts, script)
		switch {
		case strings.Contains(script, "find . -mindepth 1 -printf"):
			if r.guestPopulated {
				return "f\x00644\x003\x00\x00guest-only.txt\x00", "", 0, nil
			}
			return "", "", 0, nil
		case strings.Contains(script, "ls -A"):
			if r.guestPopulated {
				return "populated\n", "", 0, nil
			}
			return "empty\n", "", 0, nil
		}
		return "", "", 0, nil
	}
}

func (r *recordingExec) containsCall(substr string) bool {
	for _, s := range r.scripts {
		if strings.Contains(s, substr) {
			return true
		}
	}
	return false
}

// recordingRepos is a fake GuestRepos logging each check and origin
// it is asked for, in order.
type recordingRepos struct {
	calls []string
	// ctxs are the contexts the checks were given.
	ctxs []context.Context
}

func (r *recordingRepos) CheckOnceSynced(ctx context.Context, _ RunScript, projectID, label, guestPath, macMirror string) error {
	r.ctxs = append(r.ctxs, ctx)
	r.calls = append(r.calls, "check "+projectID+" "+label+" "+guestPath+" "+macMirror)
	return nil
}

func (r *recordingRepos) SetOrigin(_ context.Context, _ RunScript, label, guestPath, url string) error {
	r.calls = append(r.calls, "origin "+label+" "+guestPath+" "+url)
	return nil
}

// withFakeMirrorDir points the mirrorDirFn seam at root/<projectID>/<label>
// instead of the real cfg.RuntimeDir(), and restores the original on
// test cleanup.
func withFakeMirrorDir(t *testing.T, root string) {
	t.Helper()
	orig := mirrorDirFn
	mirrorDirFn = func(cfg identity.Config, projectID, label string) (string, bool, error) {
		p := filepath.Join(root, projectID, label)
		if err := os.MkdirAll(p, 0700); err != nil {
			return "", false, err
		}
		entries, err := os.ReadDir(p)
		if err != nil {
			return "", false, err
		}
		return p, len(entries) == 0, nil
	}
	t.Cleanup(func() { mirrorDirFn = orig })
}

// testApplyIdentity returns an identity.Config scoped to a scratch
// HOME, matching host/mutagen_sessions_test.go's
// testSessionsIdentity: mutagenSessionsDir/ConfigFilePath resolve off
// identity.Config.RuntimeDir(), which reads the real $HOME — without
// this, a passing test would write mutagen session config yaml under
// the developer's actual home directory.
func testApplyIdentity(t *testing.T) identity.Config {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	return identity.Config{Name: "devm-test", TLD: "test"}
}

// seedMinimalGitRepo makes path a one-commit git repo, so a mirror there
// passes the integrity check.
func seedMinimalGitRepo(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(path, 0o755))
	gittest.Run(t, path, "init", "-q")
	gittest.Run(t, path, "commit", "-q", "--allow-empty", "-m", "root")
}

// ---------- tests ----------

func TestApplyMutagenSessionChange_VolumeAdd_CreatesSession(t *testing.T) {
	withFakeMirrorDir(t, t.TempDir())
	cli := &fakeMutagenCLI{}
	rec := &recordingExec{}
	repos := &recordingRepos{}

	change := Change{
		Kind: KindVolumeChange, Op: OpAdd, Key: "pg-data",
		NewValue: schema.Volume{Path: "/var/lib/postgresql/data"},
	}
	err := applyMutagenSessionChange(context.Background(), rec.exec(), cli.build(), testApplyIdentity(t), "myproj", repos, change)
	require.NoError(t, err)

	require.Len(t, cli.createArgs, 1)
	args := cli.createArgs[0]
	assert.Contains(t, args, "devm-myproj-data")
	assert.Contains(t, args, "devm@devm-myproj:/var/lib/postgresql/data")
	assert.True(t, rec.containsCall("mkdir -p '/var/lib/postgresql/data'"), "must ensure the guest dir exists")
}

func TestApplyMutagenSessionChange_VolumeRemove_TerminatesSession(t *testing.T) {
	withFakeMirrorDir(t, t.TempDir())
	cli := &fakeMutagenCLI{listSessions: []mutagen.SyncSession{
		mutagentest.Labelled("myproj", "data", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-data", Status: "watching", BetaHost: guesthost.For("myproj")}),
	}}
	rec := &recordingExec{}
	repos := &recordingRepos{}

	change := Change{
		Kind: KindVolumeChange, Op: OpRemove, Key: "pg-data",
		OldValue: schema.Volume{Path: "/var/lib/postgresql/data"},
	}
	err := applyMutagenSessionChange(context.Background(), rec.exec(), cli.build(), testApplyIdentity(t), "myproj", repos, change)
	require.NoError(t, err)

	assert.Equal(t, []string{"s1"}, cli.flushCalls)
	assert.Equal(t, []string{"s1"}, cli.terminateCalls)
	require.Empty(t, cli.createArgs, "remove must not create a new session")
}

func TestApplyMutagenSessionChange_LabelRename_MovesDirsAndRecreates(t *testing.T) {
	root := t.TempDir()
	withFakeMirrorDir(t, root)
	cli := &fakeMutagenCLI{listSessions: []mutagen.SyncSession{
		mutagentest.Labelled("myproj", "oldname", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-oldname", Status: "watching", BetaHost: guesthost.For("myproj")}),
	}}
	rec := &recordingExec{}
	repos := &recordingRepos{}

	// Pre-seed the old mirror dir with a marker file so the rename's
	// os.Rename has real content to carry over.
	oldMirror := filepath.Join(root, "myproj", "oldname")
	require.NoError(t, os.MkdirAll(oldMirror, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(oldMirror, "marker.txt"), []byte("hi"), 0o644))

	before := schema.Volume{Path: "/data", Label: strPtr("oldname")}
	after := schema.Volume{Path: "/data", Label: strPtr("newname")}
	change := Change{
		Kind: KindVolumeChange, Op: OpMutate, Key: "data", Field: "label",
		VolumeBefore: &before, VolumeAfter: &after,
	}
	err := applyMutagenSessionChange(context.Background(), rec.exec(), cli.build(), testApplyIdentity(t), "myproj", repos, change)
	require.NoError(t, err)

	assert.Equal(t, []string{"s1"}, cli.flushCalls, "old session must be flushed")
	assert.Equal(t, []string{"s1"}, cli.terminateCalls, "old session must be terminated")

	newMirror := filepath.Join(root, "myproj", "newname")
	_, statErr := os.Stat(filepath.Join(newMirror, "marker.txt"))
	require.NoError(t, statErr, "marker file must have moved with the mirror dir")
	_, oldStatErr := os.Stat(oldMirror)
	assert.True(t, os.IsNotExist(oldStatErr), "old mirror dir must no longer exist")

	require.Len(t, cli.createArgs, 1)
	assert.Contains(t, cli.createArgs[0], "devm-myproj-newname")
}

func TestApplyMutagenSessionChange_IgnoreChange_RegeneratesConfigAndRecreates(t *testing.T) {
	withFakeMirrorDir(t, t.TempDir())
	cli := &fakeMutagenCLI{listSessions: []mutagen.SyncSession{
		mutagentest.Labelled("myproj", "data", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-data", Status: "watching", BetaHost: guesthost.For("myproj")}),
	}}
	rec := &recordingExec{}
	repos := &recordingRepos{}

	before := schema.Volume{Path: "/data", Ignore: []string{"*.log"}}
	after := schema.Volume{Path: "/data", Ignore: []string{"*.log", "*.tmp"}}
	change := Change{
		Kind: KindVolumeChange, Op: OpMutate, Key: "data", Field: "ignore",
		VolumeBefore: &before, VolumeAfter: &after,
	}
	err := applyMutagenSessionChange(context.Background(), rec.exec(), cli.build(), testApplyIdentity(t), "myproj", repos, change)
	require.NoError(t, err)

	assert.Equal(t, []string{"s1"}, cli.flushCalls)
	assert.Equal(t, []string{"s1"}, cli.terminateCalls)
	require.Len(t, cli.createArgs, 1, "must recreate the session to pick up the new ignore list")
	assert.Contains(t, cli.createArgs[0], "devm-myproj-data")
}

func TestApplyMutagenSessionChange_RepoVolumeToggle_TrueToFalse(t *testing.T) {
	root := t.TempDir()
	withFakeMirrorDir(t, root)
	cli := &fakeMutagenCLI{listSessions: []mutagen.SyncSession{
		mutagentest.Labelled("myproj", "extra", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-extra", Status: "watching", BetaHost: guesthost.For("myproj")}),
	}}
	rec := &recordingExec{}
	repos := &recordingRepos{}

	mirror := filepath.Join(root, "myproj", "extra")
	require.NoError(t, os.MkdirAll(mirror, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(mirror, "f.txt"), []byte("x"), 0o644))

	before := schema.RepoConfig{URL: strPtr("git@example.com:a/extra.git"), Secret: "gh", Volume: boolPtr(true)}
	after := schema.RepoConfig{URL: strPtr("git@example.com:a/extra.git"), Secret: "gh", Volume: boolPtr(false)}
	change := Change{
		Kind: KindRepoChange, Op: OpMutate, Key: "extra", Field: "Volume",
		RepoBefore: &before, RepoAfter: &after,
	}
	err := applyMutagenSessionChange(context.Background(), rec.exec(), cli.build(), testApplyIdentity(t), "myproj", repos, change)
	require.NoError(t, err)

	assert.Equal(t, []string{"s1"}, cli.flushCalls)
	assert.Equal(t, []string{"s1"}, cli.terminateCalls)
	require.Empty(t, cli.createArgs, "turning volume off must not create a session")

	_, statErr := os.Stat(mirror)
	assert.True(t, os.IsNotExist(statErr), "mac mirror dir must be removed")
}

func TestApplyMutagenSessionChange_RepoVolumeToggle_FalseToTrue(t *testing.T) {
	withFakeMirrorDir(t, t.TempDir())
	cli := &fakeMutagenCLI{}
	rec := &recordingExec{} // guest reports empty on scan -> guard trivially passes
	repos := &recordingRepos{}

	before := schema.RepoConfig{URL: strPtr("git@example.com:a/extra.git"), Secret: "gh", Volume: boolPtr(false)}
	after := schema.RepoConfig{URL: strPtr("git@example.com:a/extra.git"), Secret: "gh", Volume: boolPtr(true)}
	change := Change{
		Kind: KindRepoChange, Op: OpMutate, Key: "extra", Field: "Volume",
		RepoBefore: &before, RepoAfter: &after,
	}
	err := applyMutagenSessionChange(context.Background(), rec.exec(), cli.build(), testApplyIdentity(t), "myproj", repos, change)
	require.NoError(t, err)
	assert.Empty(t, repos.calls, "nothing came from the mirror, and a repo already in the baseline keeps its origin")

	require.Len(t, cli.createArgs, 1)
	assert.Contains(t, cli.createArgs[0], "devm-myproj-extra")
	assert.Contains(t, cli.createArgs[0], "devm@devm-myproj:/home/devm/extra")
}

func TestApplyMutagenSessionChange_PrimaryToggle_NoOp(t *testing.T) {
	withFakeMirrorDir(t, t.TempDir())
	cli := &fakeMutagenCLI{}
	rec := &recordingExec{}
	repos := &recordingRepos{}

	before := schema.RepoConfig{URL: strPtr("git@example.com:a/extra.git"), Secret: "gh", Primary: boolPtr(false)}
	after := schema.RepoConfig{URL: strPtr("git@example.com:a/extra.git"), Secret: "gh", Primary: boolPtr(true)}
	change := Change{
		Kind: KindRepoChange, Op: OpMutate, Key: "extra", Field: "Primary",
		RepoBefore: &before, RepoAfter: &after,
	}
	err := applyMutagenSessionChange(context.Background(), rec.exec(), cli.build(), testApplyIdentity(t), "myproj", repos, change)
	require.NoError(t, err)

	assert.Empty(t, cli.createArgs)
	assert.Empty(t, cli.flushCalls)
	assert.Empty(t, cli.terminateCalls)
	assert.Empty(t, rec.scripts, "a primary toggle must not touch the guest at all")
}

func TestApplyMutagenSessionChange_VolumePathMutate_MovesGuestDir(t *testing.T) {
	withFakeMirrorDir(t, t.TempDir())
	cli := &fakeMutagenCLI{listSessions: []mutagen.SyncSession{
		mutagentest.Labelled("myproj", "data", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-data", Status: "watching", BetaHost: guesthost.For("myproj")}),
	}}
	rec := &recordingExec{}
	repos := &recordingRepos{}

	before := schema.Volume{Path: "/old-data", Label: strPtr("data")}
	after := schema.Volume{Path: "/new-data", Label: strPtr("data")}
	change := Change{
		Kind: KindVolumeChange, Op: OpMutate, Key: "data", Field: "path",
		VolumeBefore: &before, VolumeAfter: &after,
	}
	err := applyMutagenSessionChange(context.Background(), rec.exec(), cli.build(), testApplyIdentity(t), "myproj", repos, change)
	require.NoError(t, err)

	assert.Equal(t, []string{"s1"}, cli.flushCalls, "old session must be flushed before the guest dir moves")
	assert.Equal(t, []string{"s1"}, cli.terminateCalls, "old session must be terminated before the guest dir moves")
	assert.True(t, rec.containsCall("mv '/old-data' '/new-data'"), "must mv the guest dir to its new path")

	require.Len(t, cli.createArgs, 1)
	assert.Contains(t, cli.createArgs[0], "devm-myproj-data")
	assert.Contains(t, cli.createArgs[0], "devm@devm-myproj:/new-data")
}

func TestApplyMutagenSessionChange_RepoLabelRename_MovesGuestCloneDirAndRecreates(t *testing.T) {
	root := t.TempDir()
	withFakeMirrorDir(t, root)
	cli := &fakeMutagenCLI{listSessions: []mutagen.SyncSession{
		mutagentest.Labelled("myproj", "oldname", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-oldname", Status: "watching", BetaHost: guesthost.For("myproj")}),
	}}
	rec := &recordingExec{}
	repos := &recordingRepos{}

	// Pre-seed the old mirror dir with a valid git repo so the integrity
	// check passes, and add a marker file so the rename's os.Rename carries
	// real content forward.
	oldMirror := filepath.Join(root, "myproj", "oldname")
	require.NoError(t, os.MkdirAll(oldMirror, 0700))
	seedMinimalGitRepo(t, oldMirror)
	require.NoError(t, os.WriteFile(filepath.Join(oldMirror, "marker.txt"), []byte("hi"), 0o644))

	before := schema.RepoConfig{URL: strPtr("git@example.com:a/repo.git"), Secret: "gh", Volume: boolPtr(true), Label: strPtr("oldname")}
	after := schema.RepoConfig{URL: strPtr("git@example.com:a/repo.git"), Secret: "gh", Volume: boolPtr(true), Label: strPtr("newname")}
	change := Change{
		Kind: KindRepoChange, Op: OpMutate, Key: "extra", Field: "Label",
		RepoBefore: &before, RepoAfter: &after,
	}
	err := applyMutagenSessionChange(context.Background(), rec.exec(), cli.build(), testApplyIdentity(t), "myproj", repos, change)
	require.NoError(t, err)
	assert.Equal(t, []string{"check myproj newname /home/devm/newname " + filepath.Join(root, "myproj", "newname")}, repos.calls,
		"the moved mirror's repo is checked in the guest; a repo already in the baseline keeps its origin")

	assert.Equal(t, []string{"s1"}, cli.flushCalls)
	assert.Equal(t, []string{"s1"}, cli.terminateCalls)
	assert.True(t, rec.containsCall("mv '/home/devm/oldname' '/home/devm/newname'"),
		"must mv the guest clone dir — unlike a volume, a repo's guest path is label-derived")

	newMirror := filepath.Join(root, "myproj", "newname")
	_, statErr := os.Stat(filepath.Join(newMirror, "marker.txt"))
	require.NoError(t, statErr, "marker file must have moved with the mac mirror dir")
	_, oldStatErr := os.Stat(oldMirror)
	assert.True(t, os.IsNotExist(oldStatErr), "old mac mirror dir must no longer exist")

	require.Len(t, cli.createArgs, 1)
	assert.Contains(t, cli.createArgs[0], "devm-myproj-newname")
	assert.Contains(t, cli.createArgs[0], "devm@devm-myproj:/home/devm/newname")
}

func TestApplyMutagenSessionChange_RepoIgnoreChange_RegeneratesConfigAndRecreates(t *testing.T) {
	withFakeMirrorDir(t, t.TempDir())
	cli := &fakeMutagenCLI{listSessions: []mutagen.SyncSession{
		mutagentest.Labelled("myproj", "myrepo", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-myrepo", Status: "watching", BetaHost: guesthost.For("myproj")}),
	}}
	// A populated guest simulates an already-cloned repo so an
	// ignore-only change does not spuriously re-clone.
	rec := &recordingExec{guestPopulated: true}
	repos := &recordingRepos{}

	before := schema.RepoConfig{URL: strPtr("git@example.com:a/myrepo.git"), Secret: "gh", Volume: boolPtr(true), Ignore: []string{"*.log"}}
	after := schema.RepoConfig{URL: strPtr("git@example.com:a/myrepo.git"), Secret: "gh", Volume: boolPtr(true), Ignore: []string{"*.log", "*.tmp"}}
	change := Change{
		Kind: KindRepoChange, Op: OpMutate, Key: "extra", Field: "Ignore",
		RepoBefore: &before, RepoAfter: &after,
	}
	err := applyMutagenSessionChange(context.Background(), rec.exec(), cli.build(), testApplyIdentity(t), "myproj", repos, change)
	require.NoError(t, err)
	assert.Empty(t, repos.calls, "nothing came from the mirror, and a repo already in the baseline keeps its origin")

	assert.Equal(t, []string{"s1"}, cli.flushCalls)
	assert.Equal(t, []string{"s1"}, cli.terminateCalls)
	assert.False(t, rec.containsCall("git clone"), "ignore-only change must not re-clone an already-populated repo")
	require.Len(t, cli.createArgs, 1, "must recreate the session to pick up the new ignore list")
	assert.Contains(t, cli.createArgs[0], "devm-myproj-myrepo")
	assert.Contains(t, cli.createArgs[0], "devm@devm-myproj:/home/devm/myrepo")
}

func TestApplyMutagenSessionChange_RepoOpRemove_TerminatesAndClearsMirror(t *testing.T) {
	root := t.TempDir()
	withFakeMirrorDir(t, root)
	cli := &fakeMutagenCLI{listSessions: []mutagen.SyncSession{
		mutagentest.Labelled("myproj", "extra", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-extra", Status: "watching", BetaHost: guesthost.For("myproj")}),
	}}
	rec := &recordingExec{}
	repos := &recordingRepos{}

	// Empty mirror dir (no un-synced content) — must be cleaned up.
	mirror := filepath.Join(root, "myproj", "extra")
	require.NoError(t, os.MkdirAll(mirror, 0700))

	change := Change{
		Kind: KindRepoChange, Op: OpRemove, Key: "extra",
		OldValue: schema.RepoConfig{URL: strPtr("git@example.com:a/extra.git"), Secret: "gh", Volume: boolPtr(true)},
	}
	err := applyMutagenSessionChange(context.Background(), rec.exec(), cli.build(), testApplyIdentity(t), "myproj", repos, change)
	require.NoError(t, err)

	assert.Equal(t, []string{"s1"}, cli.flushCalls)
	assert.Equal(t, []string{"s1"}, cli.terminateCalls)
	require.Empty(t, cli.createArgs, "remove must never create a session")

	_, statErr := os.Stat(mirror)
	assert.True(t, os.IsNotExist(statErr), "empty mac mirror dir must be cleaned up on remove")
}

func TestApplyMutagenSessionChange_RepoOpAdd_VolumeFalse_JustClones(t *testing.T) {
	withFakeMirrorDir(t, t.TempDir())
	cli := &fakeMutagenCLI{}
	rec := &recordingExec{} // guest empty -> clone must run
	repos := &recordingRepos{}

	change := Change{
		Kind: KindRepoChange, Op: OpAdd, Key: "extra",
		NewValue: schema.RepoConfig{URL: strPtr("git@example.com:a/extra.git"), Secret: "gh", Volume: boolPtr(false)},
	}
	err := applyMutagenSessionChange(context.Background(), rec.exec(), cli.build(), testApplyIdentity(t), "myproj", repos, change)
	require.NoError(t, err)
	assert.Empty(t, repos.calls, "a fresh clone already has the approved origin")

	assert.Empty(t, cli.createArgs, "volume:false must never create a mutagen session")
	assert.True(t, rec.containsCall("git clone"), "must cold-start clone the repo into the guest")
	assert.True(t, rec.containsCall("/home/devm/extra"), "must clone at the label-derived guest path")
}

// A volume: true repo added live over its kept Mac mirror (removed, then
// added back) has a checkout that may carry an older URL. It is not in
// the baseline, so, as on a start, the repo that came from the mirror
// is checked in the guest once the sync has filled it, its origin is
// set there, and nothing is cloned. A checkout the guest already has
// just gets its origin set.
func TestApplyMutagenSessionChange_RepoOpAdd_OverAnExistingCheckoutSetsOrigin(t *testing.T) {
	const url = "git@example.com:a/extra.git"
	for name, tc := range map[string]struct {
		seed func(t *testing.T, root string, rec *recordingExec)
		want func(root string) []string
	}{
		"kept mirror": {
			seed: func(t *testing.T, root string, _ *recordingExec) {
				seedMinimalGitRepo(t, filepath.Join(root, "myproj", "extra"))
			},
			want: func(root string) []string {
				return []string{
					"check myproj extra /home/devm/extra " + filepath.Join(root, "myproj", "extra"),
					"origin extra /home/devm/extra " + url,
				}
			},
		},
		"guest checkout": {
			seed: func(_ *testing.T, _ string, rec *recordingExec) {
				rec.guestPopulated = true
			},
			want: func(string) []string { return []string{"origin extra /home/devm/extra " + url} },
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			withFakeMirrorDir(t, root)
			cli := &fakeMutagenCLI{}
			rec := &recordingExec{}
			repos := &recordingRepos{}
			tc.seed(t, root, rec)

			change := Change{
				Kind: KindRepoChange, Op: OpAdd, Key: "extra",
				NewValue: schema.RepoConfig{URL: strPtr("git@example.com:a/extra.git"), Secret: "gh", Volume: boolPtr(true)},
			}
			err := applyMutagenSessionChange(context.Background(), rec.exec(), cli.build(), testApplyIdentity(t), "myproj", repos, change)
			require.NoError(t, err)

			assert.False(t, rec.containsCall("git clone"), "an existing checkout is not cloned over")
			require.Len(t, cli.createArgs, 1, "the session is set up before origin waits on it")
			assert.Equal(t, tc.want(root), repos.calls)
		})
	}
}

// A volume: false repo added live over a checkout the guest kept has its
// origin set in the guest; there is no sync to wait for.
func TestApplyMutagenSessionChange_RepoOpAdd_VolumeFalse_OverAGuestCheckoutSetsOrigin(t *testing.T) {
	withFakeMirrorDir(t, t.TempDir())
	cli := &fakeMutagenCLI{}
	rec := &recordingExec{guestPopulated: true}
	repos := &recordingRepos{}

	change := Change{
		Kind: KindRepoChange, Op: OpAdd, Key: "extra",
		NewValue: schema.RepoConfig{URL: strPtr("git@example.com:a/extra.git"), Secret: "gh", Volume: boolPtr(false)},
	}
	err := applyMutagenSessionChange(context.Background(), rec.exec(), cli.build(), testApplyIdentity(t), "myproj", repos, change)
	require.NoError(t, err)

	assert.False(t, rec.containsCall("git clone"))
	assert.Equal(t, []string{"origin extra /home/devm/extra git@example.com:a/extra.git"}, repos.calls)
}

// TestSetupSingleSession_DoesNotReadTheMirrorsRepo pins that the Mac
// never reads a repo in a mirror the guest writes: a mirror whose .git
// is garbage still gets its session, and the repo is checked in the
// guest once synced (CheckOnceSynced).
func TestSetupSingleSession_DoesNotReadTheMirrorsRepo(t *testing.T) {
	root := t.TempDir()
	withFakeMirrorDir(t, root)
	cli := &fakeMutagenCLI{}
	rec := &recordingExec{}
	mirrorPath := filepath.Join(root, "myproj", "myrepo")
	require.NoError(t, os.MkdirAll(filepath.Join(mirrorPath, ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(mirrorPath, ".git", "HEAD"), []byte("garbage"), 0o644))
	spec := sessionSpec{
		Label:     "myrepo",
		GuestPath: "/home/devm/myrepo",
		Repo:      &repoCloneSpec{URL: "https://example.com/r.git"},
	}

	require.NoError(t, setupSingleSession(context.Background(), rec.exec(), cli.build(), testApplyIdentity(t), "myproj", spec))
	assert.Len(t, cli.createArgs, 1)
}

// pausedSessionListJSON is one `mutagen sync list --template '{{json .}}'`
// row for a paused session, in the shape mutagen 0.18.1 prints it
// (copied from a real paused devm session, renamed, with its beta
// endpoint kept and its alpha left out): a paused session
// reports status "disconnected" and a separate paused flag.
const pausedSessionListJSON = `[{"identifier":"sync_OWok6pJJlJaFsSvYAULlLbCb4p0Y6eWCgM9H4DJhBJW","version":1,` +
	`"creationTime":"2026-11-19T11:23:13.633933Z","creatingVersion":"0.18.1","mode":"two-way-resolved",` +
	`"scanMode":"accelerated","ignore":{"paths":["**/node_modules/"],"vcs":false},"symlink":{},"watch":{},` +
	`"permissions":{},"compression":{},"name":"devm-myproj-data","labels":{"devm-project":"myproj","devm-entity":"data"},` +
	`"paused":true,"status":"disconnected",` +
	`"beta":{"protocol":"ssh","user":"devm","host":"devm-myproj","path":"/var/lib/postgresql/data"}}]`

func TestSetupSingleSession_ResumesPausedSession(t *testing.T) {
	withFakeMirrorDir(t, t.TempDir())
	cli := &fakeMutagenCLI{listJSON: pausedSessionListJSON}
	rec := &recordingExec{}

	spec := sessionSpec{Label: "data", GuestPath: "/var/lib/postgresql/data"}
	err := setupSingleSession(context.Background(), rec.exec(), cli.build(), testApplyIdentity(t), "myproj", spec)
	require.NoError(t, err)

	assert.Equal(t, []string{"sync_OWok6pJJlJaFsSvYAULlLbCb4p0Y6eWCgM9H4DJhBJW"}, cli.resumeCalls,
		"a paused session must be resumed")
	assert.Empty(t, cli.createArgs, "an existing session must not be re-created")
}

// An existing session is resumed without the in-sync guard: the guard
// only protects a new session, and the existing one may be writing the
// mirror while the guard would read it. The mirror and the guest here
// differ on one path, which the guard would refuse.
func TestSetupSingleSession_ExistingSessionSkipsTheGuard(t *testing.T) {
	root := t.TempDir()
	withFakeMirrorDir(t, root)
	mirror := filepath.Join(root, "myproj", "data")
	require.NoError(t, os.MkdirAll(mirror, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(mirror, "guest-only.txt"), []byte("mac"), 0o644))
	cli := &fakeMutagenCLI{listJSON: pausedSessionListJSON}
	rec := &recordingExec{guestPopulated: true}

	spec := sessionSpec{Label: "data", GuestPath: "/var/lib/postgresql/data"}
	require.NoError(t, setupSingleSession(context.Background(), rec.exec(), cli.build(), testApplyIdentity(t), "myproj", spec))

	assert.Equal(t, []string{"sync_OWok6pJJlJaFsSvYAULlLbCb4p0Y6eWCgM9H4DJhBJW"}, cli.resumeCalls)
	assert.False(t, rec.containsCall("find . -mindepth 1 -printf"), "the guard must not list the guest for an existing session")
}

func TestSetupSingleSession_LeavesUnpausedSessionAlone(t *testing.T) {
	withFakeMirrorDir(t, t.TempDir())
	cli := &fakeMutagenCLI{listJSON: strings.Replace(pausedSessionListJSON,
		`"paused":true,"status":"disconnected"`, `"paused":false,"status":"watching"`, 1)}
	rec := &recordingExec{}

	spec := sessionSpec{Label: "data", GuestPath: "/var/lib/postgresql/data"}
	err := setupSingleSession(context.Background(), rec.exec(), cli.build(), testApplyIdentity(t), "myproj", spec)
	require.NoError(t, err)

	assert.Empty(t, cli.resumeCalls, "an unpaused session must not be resumed")
	assert.Empty(t, cli.createArgs, "an existing session must not be re-created")
}

// A live reconcile's repo check gets the reconcile's context, so
// cancelling the reconcile (the CLI going away) ends the check's waits.
func TestApplyMutagenSessionChange_RepoCheckGetsTheReconcilesContext(t *testing.T) {
	root := t.TempDir()
	withFakeMirrorDir(t, root)
	seedMinimalGitRepo(t, filepath.Join(root, "myproj", "extra"))
	repos := &recordingRepos{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	change := Change{
		Kind: KindRepoChange, Op: OpAdd, Key: "extra",
		NewValue: schema.RepoConfig{URL: strPtr("git@example.com:a/extra.git"), Secret: "gh", Volume: boolPtr(true)},
	}

	require.NoError(t, applyMutagenSessionChange(ctx, (&recordingExec{}).exec(), (&fakeMutagenCLI{}).build(), testApplyIdentity(t), "myproj", repos, change))

	require.Len(t, repos.ctxs, 1)
	assert.ErrorIs(t, repos.ctxs[0].Err(), context.Canceled)
}

// A live repo or volume change's guest script is killed at the host's
// deadline: the project lock is not held on a guest that never returns.
func TestTartScriptExec_KillsTheScriptAtItsDeadline(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "tart-fake")
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755))
	tr := tart.New()
	tr.Path = binPath
	exec := tartScriptExec(context.Background(), tart.NewGuestExec(tr), "p", 200*time.Millisecond, GuestScriptOutputLimit)
	start := time.Now()
	_, _, code, _ := exec("true")
	assert.NotZero(t, code)
	assert.Less(t, time.Since(start), 10*time.Second)
}

// A live change's guest script that writes past the output limit fails
// with the limit's error rather than growing the daemon's memory.
func TestTartScriptExec_FailsPastTheOutputLimit(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "tart-fake")
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\nhead -c 100000 /dev/zero\n"), 0o755))
	tr := tart.New()
	tr.Path = binPath
	_, _, code, err := tartScriptExec(context.Background(), tart.NewGuestExec(tr), "p", time.Minute, 1024)("true")
	var over *tart.OutputLimitError
	require.ErrorAs(t, err, &over)
	assert.Equal(t, -1, code)
}

// Project a-b's session for c has the name a's session for b-c would
// have. A live change to a's b-c finds a's sessions by label, so it
// neither resumes nor ends a-b's: setting up creates a's own session,
// and removing finds nothing to end.
func TestLiveSessionChanges_LeaveAnotherProjectsSessionAlone(t *testing.T) {
	foreign := []mutagen.SyncSession{mutagentest.Labelled("a-b", "c", mutagen.SyncSession{ID: "s-other", Name: "devm-a-b-c", Status: "watching", BetaHost: guesthost.For("a-b")})}

	withFakeMirrorDir(t, t.TempDir())
	cli := &fakeMutagenCLI{listSessions: foreign}
	require.NoError(t, setupSingleSession(context.Background(), (&recordingExec{}).exec(), cli.build(), testApplyIdentity(t), "a",
		sessionSpec{Label: "b-c", GuestPath: "/var/lib/data"}), "set up")
	assert.Empty(t, cli.resumeCalls)
	require.Len(t, cli.createArgs, 1)
	assert.Contains(t, cli.createArgs[0], "devm-project=a")

	cli = &fakeMutagenCLI{listSessions: foreign}
	require.NoError(t, terminateSessionIfExists(context.Background(), cli.build(), "a", "b-c", false), "remove")
	assert.Empty(t, cli.flushCalls)
	assert.Empty(t, cli.terminateCalls)
}

// A live change to an entity whose session an earlier devm made, with
// no labels, replaces that session: resumed when paused, flushed, ended,
// and created again with labels. Another entity's unlabeled session is
// left for the next start.
func TestSetupSingleSession_ReplacesTheEntitysUnlabeledSession(t *testing.T) {
	withFakeMirrorDir(t, t.TempDir())
	cli := &fakeMutagenCLI{listSessions: []mutagen.SyncSession{
		{ID: "old-data", Name: "devm-myproj-data", Paused: true, BetaHost: guesthost.For("myproj")},
		{ID: "old-other", Name: "devm-myproj-other", BetaHost: guesthost.For("myproj")},
	}}
	spec := sessionSpec{Label: "data", GuestPath: "/var/lib/data"}
	require.NoError(t, setupSingleSession(context.Background(), (&recordingExec{}).exec(), cli.build(), testApplyIdentity(t), "myproj", spec))

	assert.Equal(t, []string{"old-data"}, cli.resumeCalls)
	assert.Equal(t, []string{"old-data"}, cli.flushCalls)
	assert.Equal(t, []string{"old-data"}, cli.terminateCalls)
	require.Len(t, cli.createArgs, 1)
	assert.Contains(t, cli.createArgs[0], "devm-entity=data")
}

// Removing an entity whose session carries no labels ends that session,
// flushed first.
func TestTerminateSessionIfExists_EndsTheEntitysUnlabeledSession(t *testing.T) {
	cli := &fakeMutagenCLI{listSessions: []mutagen.SyncSession{
		{ID: "old-data", Name: "devm-myproj-data", BetaHost: guesthost.For("myproj")},
	}}
	require.NoError(t, terminateSessionIfExists(context.Background(), cli.build(), "myproj", "data", false))
	assert.Equal(t, []string{"old-data"}, cli.resumeCalls, "reconnected before its flush")
	assert.Equal(t, []string{"old-data"}, cli.flushCalls)
	assert.Equal(t, []string{"old-data"}, cli.terminateCalls)
}

// Removing an entity whose unlabeled session is paused ends it as it is,
// with no resume.
func TestTerminateSessionIfExists_EndsAPausedUnlabeledSessionOfARemovedEntity(t *testing.T) {
	cli := &fakeMutagenCLI{listSessions: []mutagen.SyncSession{
		{ID: "old-data", Name: "devm-myproj-data", Paused: true, BetaHost: guesthost.For("myproj")},
	}}
	require.NoError(t, terminateSessionIfExists(context.Background(), cli.build(), "myproj", "data", false))
	assert.Empty(t, cli.resumeCalls)
	assert.Empty(t, cli.flushCalls)
	assert.Equal(t, []string{"old-data"}, cli.terminateCalls)
}

// A flush that fails leaves the unlabeled session in place and fails
// the change, naming the session.
func TestSetupSingleSession_FailedFlushLeavesTheUnlabeledSession(t *testing.T) {
	withFakeMirrorDir(t, t.TempDir())
	cli := &fakeMutagenCLI{
		listSessions: []mutagen.SyncSession{{ID: "old-data", Name: "devm-myproj-data", BetaHost: guesthost.For("myproj")}},
		flushErrs:    map[string]string{"old-data": "boom"},
	}
	err := setupSingleSession(context.Background(), (&recordingExec{}).exec(), cli.build(), testApplyIdentity(t), "myproj",
		sessionSpec{Label: "data", GuestPath: "/var/lib/data"})
	var ue *mutagen.UnlabeledSessionError
	require.ErrorAs(t, err, &ue)
	assert.Contains(t, err.Error(), "boom")
	assert.Empty(t, cli.terminateCalls)
	assert.Empty(t, cli.createArgs)
}

// A live change's guest scripts run as the guest's default user, the
// script on stdin.
func TestTartScriptExec_RunsTheScriptOnStdin(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "tart-fake")
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\necho \"$*\"\ncat\n"), 0o755))
	tr := tart.New()
	tr.Path = binPath
	stdout, _, code, err := tartScriptExec(context.Background(), tart.NewGuestExec(tr), "p", time.Minute, 1024)("echo hi")
	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, "exec -i p bash -e -o pipefail\necho hi", stdout)
}

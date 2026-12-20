package host

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mdubb86/devm/internal/guesthost"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/mutagen/mutagentest"
	"github.com/mdubb86/devm/internal/mutagen/syncname"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSetupConfigSync_CreatesSessionWithScopedFilter(t *testing.T) {
	cfg := testSessionsIdentity(t)
	sc := &scriptedCLI{} // no existing sessions
	cli := sc.build()

	macCwd := t.TempDir()
	err := SetupConfigSync(context.Background(), cli, cfg, "myproj", macCwd)
	require.NoError(t, err)

	require.Len(t, sc.createArgs, 1)
	args := sc.createArgs[0]
	assert.Contains(t, args, "--name")
	assert.Contains(t, args, mutagen.SessionName("myproj", syncname.ConfigSyncLabel))
	assert.Contains(t, args, macCwd)
	assert.Contains(t, args, "devm@devm-myproj:/home/devm")

	// The generated config file must scope the include filter to
	// exactly devm.yaml, devm.me.yaml, devm.sh, and devm.me.sh —
	// nothing else in <macCwd> may cross.
	configPath := mutagen.ConfigFilePath(mutagenSessionsDir(cfg), "myproj", syncname.ConfigSyncLabel)
	body, err := os.ReadFile(configPath)
	require.NoError(t, err)
	content := string(body)
	assert.Contains(t, content, `"*"`, "blanket ignore must be present")
	assert.Contains(t, content, `"!devm.yaml"`, "devm.yaml must be un-ignored")
	assert.Contains(t, content, `"!devm.me.yaml"`, "devm.me.yaml must be un-ignored")
	assert.Contains(t, content, `"!devm.sh"`, "devm.sh must be un-ignored")
	assert.Contains(t, content, `"!devm.me.sh"`, "devm.me.sh must be un-ignored")
	assert.Contains(t, content, "    symlink:\n      mode: ignore\n", "the session must carry no symlinks")
}

// A config session created before it ignored symlinks is recreated, so a
// running project picks the setting up at its next start.
func TestSetupConfigSync_RecreatesASessionThatCarriesSymlinks(t *testing.T) {
	cfg := testSessionsIdentity(t)
	macCwd := t.TempDir()
	old := configSession("myproj", macCwd, false)
	old.Config = mutagen.ComposeConfig(configSyncIgnores)
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{old}, stateful: true}

	require.NoError(t, SetupConfigSync(context.Background(), sc.build(), cfg, "myproj", macCwd))

	assert.Equal(t, []string{"sess-1"}, sc.terminateCall)
	assert.Len(t, sc.createArgs, 1)
}

func TestSetupConfigSync_AlphaIsMacCwd(t *testing.T) {
	cli := &scriptedCLI{}
	cfg := testSessionsIdentity(t)
	macCwd := t.TempDir()
	err := SetupConfigSync(context.Background(), cli.build(), cfg, "p", macCwd)
	require.NoError(t, err)
	require.Len(t, cli.createArgs, 1)
	assert.Contains(t, cli.createArgs[0], macCwd,
		"alpha path must be the project's Mac cwd, not the state-dir")
}

func TestSetupConfigSync_EmptyMacCwdIsError(t *testing.T) {
	cfg := testSessionsIdentity(t)
	sc := &scriptedCLI{}
	cli := sc.build()

	err := SetupConfigSync(context.Background(), cli, cfg, "myproj", "")
	require.Error(t, err)
	assert.Empty(t, sc.createArgs, "must not create a session with an empty alpha")
}

// configSession is the config session SetupConfigSync creates for
// project in macCwd, as mutagen lists it.
func configSession(project, macCwd string, paused bool) mutagen.SyncSession {
	return mutagentest.Labelled(project, syncname.ConfigSyncLabel, mutagen.SyncSession{
		ID: "sess-1", Name: mutagen.SessionName(project, syncname.ConfigSyncLabel), Status: "Watching", Paused: paused,
		AlphaPath: macCwd, BetaPath: schema.GuestHomeDir, BetaHost: guesthost.For(project),
		Config: configSyncConfig(),
	})
}

func TestSetupConfigSync_ExistingSessionIsNoop(t *testing.T) {
	cfg := testSessionsIdentity(t)
	macCwd := t.TempDir()
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{configSession("myproj", macCwd, false)}}
	cli := sc.build()

	err := SetupConfigSync(context.Background(), cli, cfg, "myproj", macCwd)
	require.NoError(t, err)

	assert.Empty(t, sc.createArgs, "warm attach must not recreate an existing config-sync session")
	assert.Empty(t, sc.resumeCalls, "an already-active (non-paused) session must not be resumed")
	assert.Empty(t, sc.terminateCall)
}

func TestSetupConfigSync_WarmStartResumesPausedSession(t *testing.T) {
	cfg := testSessionsIdentity(t)
	macCwd := t.TempDir()
	// Paused=true is what mutagen actually reports for a user-paused
	// session; the Status field stays a transport state and is NEVER
	// the literal "paused". Pinned in e2e/test_mutagen_contract_04 + 05.
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{configSession("myproj", macCwd, true)}}
	cli := sc.build()

	err := SetupConfigSync(context.Background(), cli, cfg, "myproj", macCwd)
	require.NoError(t, err)

	assert.Equal(t, []string{"sess-1"}, sc.resumeCalls, "paused config-sync session must be resumed on warm start")
	assert.Empty(t, sc.createArgs, "a warm-attached config-sync session must not be recreated")
	assert.Empty(t, sc.terminateCall)
}

// A session whose recorded Mac path reaches this start's folder by
// another spelling (a symlink) syncs that folder: it is kept, not
// recreated, so a file deleted on the Mac while stopped stays deleted.
func TestSetupConfigSync_KeepsASessionForTheSameFolderByAnotherPath(t *testing.T) {
	cfg := testSessionsIdentity(t)
	macCwd := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(macCwd, link))
	old := configSession("myproj", link, true)
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{old}, stateful: true}

	require.NoError(t, SetupConfigSync(context.Background(), sc.build(), cfg, "myproj", macCwd))

	assert.Empty(t, sc.terminateCall)
	assert.Empty(t, sc.createArgs)
	assert.Equal(t, []string{"sess-1"}, sc.resumeCalls)
}

// A session folder that cannot be checked fails the start rather than
// being taken for a moved folder.
func TestSetupConfigSync_FailsWhenTheSessionFolderCannotBeChecked(t *testing.T) {
	cfg := testSessionsIdentity(t)
	locked := t.TempDir()
	require.NoError(t, os.Chmod(locked, 0o000))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	old := configSession("myproj", filepath.Join(locked, "app"), true)
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{old}, stateful: true}

	err := SetupConfigSync(context.Background(), sc.build(), cfg, "myproj", t.TempDir())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stat the session's folder")
	assert.Empty(t, sc.terminateCall)
	assert.Empty(t, sc.createArgs)
}

// A config session that does not match what this start would create
// (another folder, another guest path, or older settings) is ended and
// created again for this start; it is never resumed.
func TestSetupConfigSync_RecreatesASessionThatDoesNotMatch(t *testing.T) {
	for name, change := range map[string]func(s *mutagen.SyncSession){
		"another folder":       func(s *mutagen.SyncSession) { s.AlphaPath = "/Users/me/old/myproj" },
		"another guest":        func(s *mutagen.SyncSession) { s.BetaPath = "/home/devm/elsewhere" },
		"older ignores":        func(s *mutagen.SyncSession) { s.Config.Ignores = []string{"*", "!devm.yaml"} },
		"another mode":         func(s *mutagen.SyncSession) { s.Config.SyncMode = "two-way-safe" },
		"another scan":         func(s *mutagen.SyncSession) { s.Config.ScanMode = "full" },
		"vcs ignore turned on": func(s *mutagen.SyncSession) { s.Config.VCSIgnore = true },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testSessionsIdentity(t)
			macCwd := t.TempDir()
			old := configSession("myproj", macCwd, true)
			change(&old)
			sc := &scriptedCLI{listSessions: []mutagen.SyncSession{old}, stateful: true}

			require.NoError(t, SetupConfigSync(context.Background(), sc.build(), cfg, "myproj", macCwd))

			assert.Equal(t, []string{"sess-1"}, sc.terminateCall, "the mismatched session is ended")
			assert.Empty(t, sc.resumeCalls, "the mismatched session is not resumed")
			require.Len(t, sc.createArgs, 1)
			assert.Contains(t, sc.createArgs[0], macCwd)
			assert.Contains(t, sc.createArgs[0], "devm@devm-myproj:/home/devm")
		})
	}
}

// A folder moved between a stop and a start: the start runs from the
// new path, and the config session syncs that path from then on.
func TestConfigSession_FollowsAFolderMovedBetweenStopAndStart(t *testing.T) {
	cfg := testSessionsIdentity(t)
	oldDir, newDir := t.TempDir(), t.TempDir()
	sc := &scriptedCLI{stateful: true}
	cli := sc.build()

	_, err := SetupVolumesPhase(context.Background(), cli, cfg, "myproj", oldDir, nil, scriptedRunScript(t, true))
	require.NoError(t, err)
	require.NoError(t, StopPhase(context.Background(), cli, "myproj", true))
	sc.resumeCalls = nil // the stop's flush reconnects before it flushes

	_, err = SetupVolumesPhase(context.Background(), cli, cfg, "myproj", newDir, nil, scriptedRunScript(t, true))
	require.NoError(t, err)

	sessions, err := cli.SyncList(context.Background(), mutagen.EntitySelector("myproj", syncname.ConfigSyncLabel))
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	assert.Equal(t, newDir, sessions[0].AlphaPath)
	assert.False(t, sessions[0].Paused)
	assert.Empty(t, sc.resumeCalls, "the session for the old path is not resumed")
}

// The same folder between a stop and a start: the paused session is
// resumed, not recreated, so a deletion made while stopped syncs.
func TestConfigSession_IsResumedForTheSameFolder(t *testing.T) {
	cfg := testSessionsIdentity(t)
	dir := t.TempDir()
	sc := &scriptedCLI{stateful: true}
	cli := sc.build()

	_, err := SetupVolumesPhase(context.Background(), cli, cfg, "myproj", dir, nil, scriptedRunScript(t, true))
	require.NoError(t, err)
	require.NoError(t, StopPhase(context.Background(), cli, "myproj", true))
	sc.resumeCalls = nil // the stop's flush reconnects before it flushes
	_, err = SetupVolumesPhase(context.Background(), cli, cfg, "myproj", dir, nil, scriptedRunScript(t, true))
	require.NoError(t, err)

	assert.Len(t, sc.createArgs, 1, "created once")
	assert.Empty(t, sc.terminateCall)
	assert.Equal(t, []string{"sess-new-" + mutagen.SessionName("myproj", syncname.ConfigSyncLabel)}, sc.resumeCalls)
}

// Project app-config's volume labelled sync has the session name
// devm-app-config-sync, which is also project app's config session's
// name. app's start finds its sessions by label, so it creates its own
// and never ends, resumes or adopts app-config's.
func TestSetupConfigSync_LeavesAnotherProjectsSessionAlone(t *testing.T) {
	cfg := testSessionsIdentity(t)
	macCwd := t.TempDir()
	foreign := mutagentest.Labelled("app-config", "sync", mutagen.SyncSession{
		ID: "s-other", Name: mutagen.SessionName("app-config", "sync"), Paused: true,
		AlphaPath: macCwd, BetaHost: guesthost.For("app-config"), BetaPath: "/srv/sync",
	})
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{foreign}, stateful: true}

	require.NoError(t, SetupConfigSync(context.Background(), sc.build(), cfg, "app", macCwd))
	assert.Empty(t, sc.terminateCall)
	assert.Empty(t, sc.resumeCalls)
	require.Len(t, sc.createArgs, 1)
	assert.Contains(t, sc.createArgs[0], "devm-project=app")
	assert.Contains(t, sc.createArgs[0], "devm-entity="+syncname.ConfigSyncLabel)
}

// The same for a repo or volume session a start would resume, and for
// the session a start flushes to wait for a repo's sync.
func TestStartSessions_IgnoreAnotherProjectsSession(t *testing.T) {
	cfg := testSessionsIdentity(t)
	foreign := mutagentest.Labelled("a-b", "c", mutagen.SyncSession{ID: "s-other", Name: mutagen.SessionName("a-b", "c"), Paused: true, BetaHost: guesthost.For("a-b")})

	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{foreign}}
	_, err := SetupVolumesPhase(context.Background(), sc.build(), cfg, "a", t.TempDir(),
		[]SessionEntity{{Label: "b-c", GuestPath: "/var/lib/bc"}}, scriptedRunScript(t, true))
	require.NoError(t, err, "volume sync")
	assert.Empty(t, sc.resumeCalls)
	assert.NotNil(t, findCreateArgs(sc.createArgs, mutagen.SessionName("a", "b-c")), "a's own session is created")

	sc = &scriptedCLI{listSessions: []mutagen.SyncSession{foreign}}
	_, err = FlushSession(context.Background(), sc.build(), "a", "b-c")
	var nf *MutagenSessionNotFoundError
	require.ErrorAs(t, err, &nf, "flush")
	assert.Empty(t, sc.flushCalls)
}

// A start of app, and the cleanup a failed start runs (flush, then
// teardown; or, keeping the VM, stop), touch none of app-config's
// sessions, though their names start devm-app- and one has app's
// config session's name.
func TestStartAndItsCleanup_LeaveAnotherProjectsSessionsAlone(t *testing.T) {
	cfg := testSessionsIdentity(t)
	other := []mutagen.SyncSession{
		mutagentest.Labelled("app-config", "sync", mutagen.SyncSession{ID: "ac-sync", Name: mutagen.SessionName("app-config", "sync"), BetaHost: guesthost.For("app-config"), BetaPath: "/srv/sync"}),
		mutagentest.Labelled("app-config", syncname.ConfigSyncLabel, mutagen.SyncSession{ID: "ac-config", Name: mutagen.SessionName("app-config", syncname.ConfigSyncLabel), BetaHost: guesthost.For("app-config"), BetaPath: schema.GuestHomeDir}),
		mutagentest.Labelled("app-config", "repo", mutagen.SyncSession{ID: "ac-repo", Name: mutagen.SessionName("app-config", "repo"), BetaHost: guesthost.For("app-config"), BetaPath: "/home/devm/repo"}),
	}
	sc := &scriptedCLI{listSessions: append([]mutagen.SyncSession(nil), other...), stateful: true}
	cli := sc.build()

	_, err := SetupVolumesPhase(context.Background(), cli, cfg, "app", t.TempDir(),
		[]SessionEntity{{Label: "data", GuestPath: "/var/lib/data"}}, scriptedRunScript(t, true))
	require.NoError(t, err)

	require.NoError(t, FlushBeforeTeardown(context.Background(), cli, "app", true))
	require.NoError(t, StopPhase(context.Background(), cli, "app", true))
	require.NoError(t, TeardownPhase(context.Background(), cli, cfg, "app"))

	touched := append(append(append(append([]string{}, sc.resumeCalls...), sc.flushCalls...), sc.pauseCalls...), sc.terminateCall...)
	for _, s := range other {
		assert.NotContains(t, touched, s.ID, "%s belongs to app-config", s.Name)
	}
	assert.Contains(t, sc.terminateCall, "sess-new-"+mutagen.SessionName("app", "data"), "app's own session is ended")
	assert.Contains(t, sc.terminateCall, "sess-new-"+mutagen.SessionName("app", syncname.ConfigSyncLabel), "app's own config session is ended")
}

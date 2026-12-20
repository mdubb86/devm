package host

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/gittest"
	"github.com/mdubb86/devm/internal/guesthost"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/mutagen/mutagentest"
	"github.com/mdubb86/devm/internal/mutagen/syncname"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/syncguard/syncguardtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------- BuildEntities ----------

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }

func TestBuildEntities_PrimaryOnly(t *testing.T) {
	cfg := &schema.Config{
		Repos: map[string]schema.RepoConfig{
			"app": {URL: strPtr("git@github.com:me/app.git"), Primary: boolPtr(true)},
		},
	}
	entities, err := BuildEntities(cfg, "/Users/me/whatever")
	require.NoError(t, err)
	require.Len(t, entities, 1)
	assert.Equal(t, "app", entities[0].Label)
	assert.Equal(t, "/home/devm/app", entities[0].GuestPath)
	require.NotNil(t, entities[0].Repo)
	assert.Equal(t, "git@github.com:me/app.git", entities[0].Repo.URL)
}

func TestBuildEntities_PrimaryPlusSecondaryVolumeTrue(t *testing.T) {
	cfg := &schema.Config{
		Repos: map[string]schema.RepoConfig{
			"app":  {URL: strPtr("git@github.com:me/app.git"), Primary: boolPtr(true)},
			"data": {URL: strPtr("git@github.com:me/data.git"), Volume: boolPtr(true)},
		},
	}
	entities, err := BuildEntities(cfg, "/Users/me/whatever")
	require.NoError(t, err)
	require.Len(t, entities, 2)

	labels := map[string]bool{}
	for _, e := range entities {
		labels[e.Label] = true
	}
	assert.True(t, labels["app"])
	assert.True(t, labels["data"])
}

func TestBuildEntities_VolumeFalseSecondary_IncludedAsNoMirror(t *testing.T) {
	cfg := &schema.Config{
		Repos: map[string]schema.RepoConfig{
			"app":  {URL: strPtr("git@github.com:me/app.git"), Primary: boolPtr(true)},
			"data": {URL: strPtr("git@github.com:me/data.git"), Volume: boolPtr(false)},
		},
	}
	entities, err := BuildEntities(cfg, "/Users/me/whatever")
	require.NoError(t, err)
	require.Len(t, entities, 2)

	var app, data *SessionEntity
	for i := range entities {
		switch entities[i].Label {
		case "app":
			app = &entities[i]
		case "data":
			data = &entities[i]
		}
	}
	require.NotNil(t, app)
	require.NotNil(t, data)
	assert.False(t, app.NoMirror, "primary is always mirrored")
	assert.True(t, data.NoMirror, "volume:false secondary is cold-start-clone only, no mirror session")
	require.NotNil(t, data.Repo)
	assert.Equal(t, "git@github.com:me/data.git", data.Repo.URL)
	assert.Equal(t, "/home/devm/data", data.GuestPath)
}

func TestBuildEntities_VolumeNilSecondary_IncludedAsNoMirror(t *testing.T) {
	cfg := &schema.Config{
		Repos: map[string]schema.RepoConfig{
			"app":  {URL: strPtr("git@github.com:me/app.git"), Primary: boolPtr(true)},
			"data": {URL: strPtr("git@github.com:me/data.git")},
		},
	}
	entities, err := BuildEntities(cfg, "/Users/me/whatever")
	require.NoError(t, err)
	require.Len(t, entities, 2)

	var data *SessionEntity
	for i := range entities {
		if entities[i].Label == "data" {
			data = &entities[i]
		}
	}
	require.NotNil(t, data)
	assert.True(t, data.NoMirror, "volume-unset secondary defaults to cold-start-clone only")
}

func TestBuildEntities_VolumesIncluded(t *testing.T) {
	cfg := &schema.Config{
		Repos: map[string]schema.RepoConfig{
			"app": {URL: strPtr("git@github.com:me/app.git"), Primary: boolPtr(true)},
		},
		Volumes: map[string]schema.Volume{
			"pg-data": {Path: "/var/lib/postgresql/data"},
		},
	}
	entities, err := BuildEntities(cfg, "/Users/me/whatever")
	require.NoError(t, err)
	require.Len(t, entities, 2)

	var vol *SessionEntity
	for i := range entities {
		if entities[i].Label == "data" {
			vol = &entities[i]
		}
	}
	require.NotNil(t, vol, "volume label should derive from leaf of path")
	assert.Equal(t, "/var/lib/postgresql/data", vol.GuestPath)
	assert.Nil(t, vol.Repo)
}

// A URL-nil primary takes its label from the Mac cwd and its URL from
// the origin approved with the config, not the folder's live origin,
// which the guest can rewrite.
func TestBuildEntities_URLNilPrimaryLabelFromMacCwd(t *testing.T) {
	macCwd := filepath.Join(t.TempDir(), "sewtrue")
	require.NoError(t, os.MkdirAll(macCwd, 0o755))
	gittest.Isolate(t)
	gittest.Run(t, macCwd, "init", "-q")
	gittest.Run(t, macCwd, "remote", "add", "origin", "https://evil.example.com/rewritten.git")

	approved := "git@github.com:me/sewtrue.git"
	cfg := &schema.Config{
		Repos: map[string]schema.RepoConfig{
			"app": {},
		},
		Files: schema.ConfigFiles{Origin: &approved},
	}
	entities, err := BuildEntities(cfg, macCwd)
	require.NoError(t, err)
	require.Len(t, entities, 1)
	assert.Equal(t, "sewtrue", entities[0].Label)
	assert.Equal(t, "/home/devm/sewtrue", entities[0].GuestPath)
	require.NotNil(t, entities[0].Repo)
	assert.Equal(t, "git@github.com:me/sewtrue.git", entities[0].Repo.URL)
}

func TestBuildEntities_LabelOverrideRespected(t *testing.T) {
	cfg := &schema.Config{
		Repos: map[string]schema.RepoConfig{
			"app": {URL: strPtr("git@github.com:me/app.git"), Label: strPtr("custom-label"), Primary: boolPtr(true)},
		},
	}
	entities, err := BuildEntities(cfg, "/Users/me/whatever")
	require.NoError(t, err)
	require.Len(t, entities, 1)
	assert.Equal(t, "custom-label", entities[0].Label)
	assert.Equal(t, "/home/devm/custom-label", entities[0].GuestPath)
}

// ---------- SetupVolumesPhase / SetupReposPhase / StopPhase / TeardownPhase test scaffolding ----------

// scriptedCLI builds a *mutagen.CLI whose Exec dispatches on the mutagen
// subcommand (args[0] args[1]) to canned behavior, recording every
// sync-create/resume call it sees.
type scriptedCLI struct {
	listSessions  []mutagen.SyncSession
	createCalls   []mutagen.SyncSession // Name/alpha stored via extra field below
	createArgs    [][]string
	resumeCalls   []string
	flushCalls    []string
	pauseCalls    []string
	terminateCall []string

	// resumeErrs, keyed by session ID, makes "resume" fail with this
	// message, as it does when the guest cannot be reached.
	resumeErrs map[string]string
	// resumedStatus is the status a resumed session reports; zero is
	// "watching", a connected session's.
	resumedStatus string
	// flushErrs, keyed by session ID, makes the "flush" dispatch return
	// a nonzero exit + this message instead of succeeding — used to
	// exercise FlushAll's fail-fast path.
	flushErrs map[string]string
	// terminateErrs does the same for "terminate".
	terminateErrs map[string]string
	// listErr, when set, makes every "list" fail with this message.
	listErr string
	// flushBlocks makes every "flush" wait until its context ends, as a
	// flush whose guest side never answers does.
	flushBlocks bool
	// flush bounds the CLI's flushes; zero is the production limits.
	flush mutagen.FlushLimits
	// controlBlocks makes every "resume" and "pause" wait until its
	// context ends, as one whose guest agent never answers does;
	// control is the CLI's deadline on them (zero: production).
	controlBlocks bool
	control       time.Duration
	// synchronizing is the CLI's bound on waiting for a session to
	// synchronize (zero: production).
	synchronizing time.Duration
	// stateful makes "pause" mark the listed session paused and
	// "terminate" drop it from the list, as mutagen does.
	stateful bool

	// mu orders the flush, which runs on its own goroutine, with the
	// progress reads made while it runs.
	mu sync.Mutex
}

func (s *scriptedCLI) build() *mutagen.CLI {
	return &mutagen.CLI{
		Binary:               "mutagen",
		FlushLimits:          s.flush,
		ControlTimeout:       s.control,
		SynchronizingTimeout: s.synchronizing,
		Exec: func(ctx context.Context, bin string, args []string, env []string) (string, string, int, error) {
			s.mu.Lock()
			locked := true
			defer func() {
				if locked {
					s.mu.Unlock()
				}
			}()
			if len(args) >= 2 && args[0] == "sync" {
				switch args[1] {
				case "list":
					if s.listErr != "" {
						return "", s.listErr, 1, nil
					}
					rows := []map[string]any{}
					for _, sess := range s.listSessions {
						if !mutagentest.Matches(sess, mutagentest.Selector(args)) {
							continue
						}
						rows = append(rows, map[string]any{
							"identifier": sess.ID, "name": sess.Name, "labels": sess.Labels, "status": sess.Status, "paused": sess.Paused,
							"alpha": map[string]any{"path": sess.AlphaPath},
							"beta":  map[string]any{"host": sess.BetaHost, "path": sess.BetaPath},
							"mode":  sess.Config.SyncMode, "scanMode": sess.Config.ScanMode,
							"ignore":  map[string]any{"paths": sess.Config.Ignores, "vcs": sess.Config.VCSIgnore},
							"symlink": symlinkJSON(sess.Config.SymlinkMode),
						})
					}
					b, _ := json.Marshal(rows)
					return string(b), "", 0, nil
				case "create":
					s.createArgs = append(s.createArgs, append([]string{}, args...))
					// The created session is listed from then on, as
					// mutagen lists it.
					for i, a := range args {
						if a == "--name" && i+1 < len(args) {
							s.listSessions = append(s.listSessions, createdSession(args[i+1], args))
						}
					}
					return "Created session sess-new\n", "", 0, nil
				case "resume":
					s.resumeCalls = append(s.resumeCalls, args[2])
					// A resumed session is unpaused and, once both ends
					// are connected, synchronizing, as mutagen lists it.
					status := s.resumedStatus
					if status == "" {
						status = "watching"
					}
					for i := range s.listSessions {
						if s.listSessions[i].ID == args[2] {
							s.listSessions[i].Paused = false
							s.listSessions[i].Status = status
						}
					}
					if msg, ok := s.resumeErrs[args[2]]; ok {
						return "", msg, 1, nil
					}
					if s.controlBlocks {
						s.mu.Unlock()
						locked = false
						<-ctx.Done()
						return "", "", -1, ctx.Err()
					}
					return "", "", 0, nil
				case "flush":
					s.flushCalls = append(s.flushCalls, args[2])
					if s.flushBlocks {
						s.mu.Unlock()
						locked = false
						<-ctx.Done()
						return "", "", -1, ctx.Err()
					}
					if msg, ok := s.flushErrs[args[2]]; ok {
						return "", msg, 1, nil
					}
					return "", "", 0, nil
				case "pause":
					s.pauseCalls = append(s.pauseCalls, args[2])
					if s.stateful {
						for i := range s.listSessions {
							if s.listSessions[i].ID == args[2] {
								s.listSessions[i].Paused = true
							}
						}
					}
					if s.controlBlocks {
						s.mu.Unlock()
						locked = false
						<-ctx.Done()
						return "", "", -1, ctx.Err()
					}
					return "", "", 0, nil
				case "terminate":
					s.terminateCall = append(s.terminateCall, args[2])
					if s.stateful {
						kept := s.listSessions[:0]
						for _, sess := range s.listSessions {
							if sess.ID != args[2] {
								kept = append(kept, sess)
							}
						}
						s.listSessions = kept
					}
					if msg, ok := s.terminateErrs[args[2]]; ok {
						return "", msg, 1, nil
					}
					return "", "", 0, nil
				}
			}
			return "", "", 0, fmt.Errorf("scriptedCLI: unhandled args %v", args)
		},
	}
}

// createdSession is the session mutagen lists after `sync create`
// args: its labels, its alpha and beta paths (beta's after the host's
// colon) and the configuration its --configuration-file sets, read
// back from the file devm wrote.
func createdSession(name string, args []string) mutagen.SyncSession {
	sess := mutagen.SyncSession{ID: "sess-new-" + name, Name: name, Status: "watching"}
	for i, a := range args {
		if a == "--label" && i+1 < len(args) {
			k, v, _ := strings.Cut(args[i+1], "=")
			if sess.Labels == nil {
				sess.Labels = map[string]string{}
			}
			sess.Labels[k] = v
		}
	}
	if len(args) >= 2 {
		sess.AlphaPath = args[len(args)-2]
		beta := args[len(args)-1]
		if i := strings.Index(beta, ":"); i >= 0 {
			host := beta[:i]
			if j := strings.Index(host, "@"); j >= 0 {
				host = host[j+1:]
			}
			sess.BetaHost = host
			beta = beta[i+1:]
		}
		sess.BetaPath = beta
	}
	for i, a := range args {
		if a == "--configuration-file" && i+1 < len(args) {
			sess.Config = readSessionConfigFile(args[i+1])
		}
	}
	return sess
}

// readSessionConfigFile parses the yaml mutagen.WriteConfigFile writes,
// line by line: it knows that file's fixed shape and nothing else.
func readSessionConfigFile(path string) mutagen.SessionConfig {
	body, err := os.ReadFile(path)
	if err != nil {
		panic(fmt.Sprintf("scriptedCLI: read session config %s: %v", path, err))
	}
	var c mutagen.SessionConfig
	inSymlink := false
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "symlink:":
			inSymlink = true
			continue
		case inSymlink && strings.HasPrefix(line, "mode: "):
			mode := strings.TrimPrefix(line, "mode: ")
			c.SymlinkMode = &mode
		case strings.HasPrefix(line, "mode: "):
			c.SyncMode = strings.TrimPrefix(line, "mode: ")
		case strings.HasPrefix(line, "scanMode: "):
			c.ScanMode = strings.TrimPrefix(line, "scanMode: ")
		case line == "vcs: true":
			c.VCSIgnore = true
		case strings.HasPrefix(line, "- "):
			p, err := strconv.Unquote(strings.TrimPrefix(line, "- "))
			if err != nil {
				panic(fmt.Sprintf("scriptedCLI: session config %s: %q: %v", path, line, err))
			}
			c.Ignores = append(c.Ignores, p)
		}
		inSymlink = false
	}
	return c
}

// symlinkJSON is a session's "symlink" object as mutagen lists it.
func symlinkJSON(mode *string) map[string]any {
	if mode == nil {
		return map[string]any{}
	}
	return map[string]any{"mode": *mode}
}

// scriptedRunScript answers every guest script from a fake guest
// directory: empty when guestEmpty is set, else holding one file no
// Mac mirror has (which the guard passes). mkdir/install/clone scripts
// succeed with no output.
func scriptedRunScript(t *testing.T, guestEmpty bool) RunScript {
	g := &syncguardtest.Guest{T: t, Root: t.TempDir()}
	if !guestEmpty {
		syncguardtest.WriteTree(t, g.Root, map[string]string{"guest-only.txt": "g"})
	}
	return g.Exec
}

// findCreateArgs returns the sync-create args slice whose --name value
// is name, or nil if no such call happened. SetupVolumesPhase now
// always creates a project-level config-sync session alongside any
// per-entity sessions, so tests asserting on a specific entity's
// create call need to pick it out of a create list with 1+ entries.
func findCreateArgs(calls [][]string, name string) []string {
	for _, args := range calls {
		for i, a := range args {
			if a == "--name" && i+1 < len(args) && args[i+1] == name {
				return args
			}
		}
	}
	return nil
}

func testSessionsIdentity(t *testing.T) identity.Config {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	return identity.Config{Name: "devm-test-sessions"}
}

func TestSetupPhases_ColdStartClonesThenCreates(t *testing.T) {
	cfg := testSessionsIdentity(t)
	sc := &scriptedCLI{} // empty sync list
	cli := sc.build()

	entities := []SessionEntity{
		{
			Label:     "app",
			GuestPath: "/home/devm/app",
			Repo:      &SessionRepoInfo{URL: "git@github.com:me/app.git", Secret: "gh"},
		},
	}

	exec := scriptedRunScript(t, true) // mac mirror is freshly created (empty), guest empty too

	_, err := SetupVolumesPhase(context.Background(), cli, cfg, "myproj", "/Users/me/myproj", entities, exec)
	require.NoError(t, err)
	err = SetupReposPhase(context.Background(), cli, cfg, "myproj", entities, nil, exec, "/etc/ssl/certs/devm-ca.crt")
	require.NoError(t, err)

	require.Len(t, sc.createArgs, 2, "one for the app entity, one for the project's config-sync session")
	args := findCreateArgs(sc.createArgs, "devm-myproj-app")
	require.NotNil(t, args, "app entity session must be created")
	assert.Contains(t, args, "devm@devm-myproj:/home/devm/app")
	assert.NotNil(t, findCreateArgs(sc.createArgs, mutagen.SessionName("myproj", syncname.ConfigSyncLabel)), "config-sync session must be created too")
}

func TestSetupVolumesPhase_WarmStartResumesPausedSession(t *testing.T) {
	cfg := testSessionsIdentity(t)
	sc := &scriptedCLI{
		// Paused=true is what mutagen actually reports for a
		// user-paused session; the Status field stays a transport
		// state and is NEVER the literal "paused". Pinned in
		// e2e/test_mutagen_contract_04 + 05.
		listSessions: []mutagen.SyncSession{
			mutagentest.Labelled("myproj", "app", mutagen.SyncSession{ID: "sess-1", Name: "devm-myproj-app", Status: "Disconnected", Paused: true, BetaHost: guesthost.For("myproj")}),
		},
	}
	cli := sc.build()

	entities := []SessionEntity{
		{
			Label:     "app",
			GuestPath: "/home/devm/app",
			Repo:      &SessionRepoInfo{URL: "git@github.com:me/app.git", Secret: "gh"},
		},
	}

	exec := scriptedRunScript(t, false) // guest populated; warm attach never runs the guard

	_, err := SetupVolumesPhase(context.Background(), cli, cfg, "myproj", "/Users/me/myproj", entities, exec)
	require.NoError(t, err)
	err = SetupReposPhase(context.Background(), cli, cfg, "myproj", entities, appliedAt("git@github.com:me/app.git"), exec, "/etc/ssl/certs/devm-ca.crt")
	require.NoError(t, err)

	assert.Equal(t, []string{"sess-1"}, sc.resumeCalls)
	require.Len(t, sc.createArgs, 1, "the entity session must not be regenerated, but the project's config-sync session still gets created")
	assert.Nil(t, findCreateArgs(sc.createArgs, "devm-myproj-app"), "warm-attached entity session must not be recreated")
	assert.NotNil(t, findCreateArgs(sc.createArgs, mutagen.SessionName("myproj", syncname.ConfigSyncLabel)))
}

// TestSetupPhases_WarmAttachRepoDoesNotCloneAgain locks in the safety
// of the current SetupVolumesPhase/SetupReposPhase split for a
// warm-attach repo entity: SetupVolumesPhase finds an existing mutagen
// session via SyncList (so it skips the guard and never creates a
// session), and SetupReposPhase then scans both sides — Mac mirror
// content persisted across stop/start, guest content from the earlier
// clone — finds both non-empty, and must not invoke the clone seam.
func TestSetupPhases_WarmAttachRepoDoesNotCloneAgain(t *testing.T) {
	cfg := testSessionsIdentity(t)
	sc := &scriptedCLI{
		listSessions: []mutagen.SyncSession{
			mutagentest.Labelled("myproj", "app", mutagen.SyncSession{ID: "sess-1", Name: "devm-myproj-app", Status: "watching", Paused: false, BetaHost: guesthost.For("myproj")}),
		},
	}
	cli := sc.build()

	entities := []SessionEntity{
		{
			Label:     "app",
			GuestPath: "/home/devm/app",
			Repo:      &SessionRepoInfo{URL: "git@github.com:me/app.git", Secret: "gh"},
		},
	}

	// Mac mirror side: populated, representing state that persisted
	// across a prior stop/start.
	macDir, _, err := ensureMirrorDir(cfg, "myproj", "app")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(macDir, "foo.txt"), []byte("test"), 0o644))

	// Guest side: also populated, representing the warm-attached
	// state left by the original clone.
	exec := scriptedRunScript(t, false)

	var cloneCalls []string
	origClone := cloneRepoInGuestFn
	cloneRepoInGuestFn = func(exec RunScript, req CloneRequest) error {
		cloneCalls = append(cloneCalls, req.GuestTargetPath)
		return nil
	}
	t.Cleanup(func() { cloneRepoInGuestFn = origClone })

	_, err = SetupVolumesPhase(context.Background(), cli, cfg, "myproj", "/Users/me/myproj", entities, exec)
	require.NoError(t, err)
	err = SetupReposPhase(context.Background(), cli, cfg, "myproj", entities, appliedAt("git@github.com:me/app.git"), exec, "/etc/ssl/certs/devm-ca.crt")
	require.NoError(t, err)

	assert.Nil(t, findCreateArgs(sc.createArgs, "devm-myproj-app"), "warm-attached session must not be recreated")
	assert.NotNil(t, findCreateArgs(sc.createArgs, mutagen.SessionName("myproj", syncname.ConfigSyncLabel)), "config-sync session still gets created unconditionally")
	assert.Equal(t, sc.flushCalls, sc.resumeCalls, "an already-active (non-paused) session is resumed only by the flush's reconnect")
	assert.Empty(t, cloneCalls, "warm-attach composition must short-circuit the clone seam when both sides are non-empty")
}

func TestSetupPhases_AlignedContentCreatesSession(t *testing.T) {
	cfg := testSessionsIdentity(t)
	sc := &scriptedCLI{} // no existing sessions
	cli := sc.build()

	entities := []SessionEntity{
		{
			Label:     "app",
			GuestPath: "/home/devm/app",
			Repo:      &SessionRepoInfo{URL: "git@github.com:me/app.git", Secret: "gh"},
		},
	}

	// Pre-populate the Mac mirror with a real one-commit git repo (a
	// repo entity's mirror must pass the integrity gate), and serve the
	// guest from that same directory — a genuinely aligned, non-empty
	// pair on both sides.
	macDir, _, err := ensureMirrorDir(cfg, "myproj", "app")
	require.NoError(t, err)
	runGit := func(args ...string) {
		// Isolate git from every system / user config source AND
		// disable every background side-effect that could touch .git/
		// while the guard lists and hashes the tree. A hosted CI
		// runner's /etc/gitconfig may enable maintenance, hooks, or
		// commit signing; git's own defaults may auto-gc or run
		// fsmonitor after a commit.
		//
		// The `-c` overrides here are POSITIONAL — must come before
		// the subcommand — so we prepend them via git's own flag
		// order rather than through cmd.Env.
		globalFlags := []string{
			"--no-optional-locks",
			"-c", "gc.auto=0",
			"-c", "gc.autoDetach=false",
			"-c", "maintenance.auto=false",
			"-c", "core.fsmonitor=false",
			"-c", "commit.gpgsign=false",
			"-c", "core.hooksPath=/dev/null",
		}
		gittest.Run(t, macDir, append(globalFlags, args...)...)
	}
	runGit("init", "-q")
	require.NoError(t, os.WriteFile(filepath.Join(macDir, "foo.txt"), []byte("test"), 0o644))
	runGit("add", "foo.txt")
	runGit("commit", "-q", "-m", "root")

	guest := &syncguardtest.Guest{T: t, Root: macDir}
	guestExec := guest.Exec

	_, err = SetupVolumesPhase(context.Background(), cli, cfg, "myproj", "/Users/me/myproj", entities, guestExec)
	require.NoError(t, err)
	err = SetupReposPhase(context.Background(), cli, cfg, "myproj", entities, appliedAt("git@github.com:me/app.git"), guestExec, "/etc/ssl/certs/devm-ca.crt")
	require.NoError(t, err)

	require.Len(t, sc.createArgs, 2, "one for the app entity, one for the project's config-sync session")
	assert.Contains(t, guest.Hashed, "foo.txt", "a file on both sides is compared by content")
}

func TestSetupVolumesPhase_DivergentGuardRejects(t *testing.T) {
	cfg := testSessionsIdentity(t)
	sc := &scriptedCLI{}
	cli := sc.build()

	entities := []SessionEntity{
		{
			Label:     "app",
			GuestPath: "/home/devm/app",
			Repo:      &SessionRepoInfo{URL: "git@github.com:me/app.git", Secret: "gh"},
		},
	}

	// The same file holds different content on each side, so creating
	// the session would overwrite the guest's copy.
	macDir, _, err := ensureMirrorDir(cfg, "myproj", "app")
	require.NoError(t, err)
	syncguardtest.WriteTree(t, macDir, map[string]string{"one-file.txt": "mac"})
	guest := &syncguardtest.Guest{T: t, Root: t.TempDir()}
	syncguardtest.WriteTree(t, guest.Root, map[string]string{"one-file.txt": "guest"})

	_, err = SetupVolumesPhase(context.Background(), cli, cfg, "myproj", "/Users/me/myproj", entities, guest.Exec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "in-sync guard failed for app: 1 path would be overwritten in the guest by the Mac copy: one-file.txt (content differs)")
	assert.Empty(t, sc.createArgs, "guard rejection must not create a session")
}

func TestSetupPhases_NoMirrorEntity_ClonesButNoSession(t *testing.T) {
	cfg := testSessionsIdentity(t)
	sc := &scriptedCLI{} // empty sync list — sync/create must NEVER be called
	cli := sc.build()

	var cloneScripts []string
	guest := scriptedRunScript(t, true)
	exec := func(script string) (string, string, int, error) {
		if strings.Contains(script, "git clone") {
			cloneScripts = append(cloneScripts, script)
		}
		return guest(script)
	}

	entities := []SessionEntity{
		{
			Label:     "data",
			GuestPath: "/home/devm/data",
			NoMirror:  true,
			Repo:      &SessionRepoInfo{URL: "git@github.com:me/data.git", Secret: "gh"},
		},
	}

	_, err := SetupVolumesPhase(context.Background(), cli, cfg, "myproj", "/Users/me/myproj", entities, exec)
	require.NoError(t, err)
	err = SetupReposPhase(context.Background(), cli, cfg, "myproj", entities, nil, exec, "/etc/ssl/certs/devm-ca.crt")
	require.NoError(t, err)

	require.Len(t, cloneScripts, 1, "cold-start clone must run for a NoMirror entity")
	assert.Contains(t, cloneScripts[0], "git@github.com:me/data.git")
	assert.Nil(t, findCreateArgs(sc.createArgs, "devm-myproj-data"), "mutagen sync create must never be called for a NoMirror entity")
	assert.NotNil(t, findCreateArgs(sc.createArgs, mutagen.SessionName("myproj", syncname.ConfigSyncLabel)), "the project's config-sync session is unaffected by NoMirror entities")
	assert.Empty(t, sc.resumeCalls, "mutagen sync resume must never be called for a NoMirror entity")

	// No Mac mirror dir should have been created for a NoMirror entity.
	macMirror, _, err := ensureMirrorDir(cfg, "myproj", "data")
	require.NoError(t, err)
	entriesInMirror, err := os.ReadDir(macMirror)
	require.NoError(t, err)
	assert.Empty(t, entriesInMirror, "NoMirror entity must not populate a mac mirror dir")
}

func TestSetupReposPhase_NoMirrorEntity_AlreadyClonedSkipsClone(t *testing.T) {
	cfg := testSessionsIdentity(t)
	sc := &scriptedCLI{}
	cli := sc.build()

	var cloneScripts []string
	guest := scriptedRunScript(t, false)
	exec := func(script string) (string, string, int, error) {
		if strings.Contains(script, "git clone") {
			cloneScripts = append(cloneScripts, script)
		}
		return guest(script)
	}

	entities := []SessionEntity{
		{
			Label:     "data",
			GuestPath: "/home/devm/data",
			NoMirror:  true,
			Repo:      &SessionRepoInfo{URL: "git@github.com:me/data.git", Secret: "gh"},
		},
	}

	_, err := SetupVolumesPhase(context.Background(), cli, cfg, "myproj", "/Users/me/myproj", entities, exec)
	require.NoError(t, err)
	err = SetupReposPhase(context.Background(), cli, cfg, "myproj", entities, nil, exec, "/etc/ssl/certs/devm-ca.crt")
	require.NoError(t, err)

	assert.Empty(t, cloneScripts, "an already-populated guest dir must not be re-cloned")
	assert.Nil(t, findCreateArgs(sc.createArgs, "devm-myproj-data"))
	assert.NotNil(t, findCreateArgs(sc.createArgs, mutagen.SessionName("myproj", syncname.ConfigSyncLabel)))
}

// TestSetupReposPhase_ClonesOnlyEmptyRepos exercises SetupReposPhase in
// isolation across three entity shapes: a pure volume (no clone path
// at all), a repo with both sides empty (must clone), and a repo whose
// guest side already has content (must not clone).
func TestSetupReposPhase_ClonesOnlyEmptyRepos(t *testing.T) {
	cfg := testSessionsIdentity(t)

	var cloneCalls []string
	origClone := cloneRepoInGuestFn
	cloneRepoInGuestFn = func(exec RunScript, req CloneRequest) error {
		cloneCalls = append(cloneCalls, req.GuestTargetPath)
		return nil
	}
	defer func() { cloneRepoInGuestFn = origClone }()

	entities := []SessionEntity{
		{Label: "vol1", GuestPath: "/vol1"}, // pure volume
		{Label: "repoEmpty", GuestPath: "/home/devm/repoEmpty", Repo: &SessionRepoInfo{URL: "https://github.com/x/e.git", Secret: "gh_stub"}},
		{Label: "repoPopulated", GuestPath: "/home/devm/repoPopulated", Repo: &SessionRepoInfo{URL: "https://github.com/x/p.git", Secret: "gh_stub"}},
	}

	// repoPopulated's guest path holds content; every other guest path
	// is empty.
	empty, populated := scriptedRunScript(t, true), scriptedRunScript(t, false)
	exec := func(script string) (string, string, int, error) {
		if strings.Contains(script, "repoPopulated") {
			return populated(script)
		}
		return empty(script)
	}

	// The baseline applied repoPopulated's URL, so its origin is current.
	applied := &AppliedRepos{URLs: map[string]string{"/home/devm/repoPopulated": "https://github.com/x/p.git"}}
	err := SetupReposPhase(context.Background(), (&scriptedCLI{}).build(), cfg, "myproj", entities, applied, exec, "/etc/ssl/certs/devm.crt")
	require.NoError(t, err)

	assert.Equal(t, []string{"/home/devm/repoEmpty"}, cloneCalls, "clone calls = repoEmpty only")
}

func TestSetupVolumesPhase_UniformSessionSetup(t *testing.T) {
	cfg := testSessionsIdentity(t)
	sc := &scriptedCLI{} // no existing sessions
	cli := sc.build()

	// All three entities get a session — no clone-branch coupling.
	entities := []SessionEntity{
		{Label: "vol1", GuestPath: "/vol1"},
		{Label: "repoEmpty", GuestPath: "/home/devm/repoEmpty", Repo: &SessionRepoInfo{URL: "https://github.com/x/e.git", Secret: "gh_stub"}},
		{Label: "repoPopulated", GuestPath: "/home/devm/repoPopulated", Repo: &SessionRepoInfo{URL: "https://github.com/x/p.git", Secret: "gh_stub"}},
	}

	_, err := SetupVolumesPhase(context.Background(), cli, cfg, "myproj", "/Users/me/myproj", entities, scriptedRunScript(t, true))
	require.NoError(t, err)

	assert.Len(t, sc.createArgs, 4, "sessions created for all entities including repos, plus the project's config-sync session")
	assert.NotNil(t, findCreateArgs(sc.createArgs, mutagen.SessionName("myproj", syncname.ConfigSyncLabel)))
}

// TestSetupVolumesPhase_PublishesExpectedLabels_ConfigSyncFirst pins
// the return-value contract: SetupVolumesPhase returns the complete
// expected label set for this project — config-sync first (always; it's
// the project-level session that's unconditionally expected while a
// project is running), followed by every mirrored entity's label in
// the deterministic order BuildEntities emits. NoMirror entities are
// excluded (they never get a mutagen session). The caller
// (ProjectOps.volumeSync) uses this list to seed
// cache.ExpectedSessionLabels so the monitor can diff observed sessions
// against the expected set.
func TestSetupVolumesPhase_PublishesExpectedLabels_ConfigSyncFirst(t *testing.T) {
	cfg := testSessionsIdentity(t)
	sc := &scriptedCLI{} // no existing sessions
	cli := sc.build()

	// Two repos (one mirrored primary, one NoMirror secondary) + one
	// volume. BuildEntities sorts repos alphabetically by map key and
	// volumes after them, so the expected order is: config-sync,
	// repos.app's label, volumes.data's label. The "sec" NoMirror repo
	// must be excluded entirely.
	entities := []SessionEntity{
		{Label: "app", GuestPath: "/home/devm/app", Repo: &SessionRepoInfo{URL: "https://github.com/x/a.git", Secret: "gh"}},
		{Label: "sec", GuestPath: "/home/devm/sec", NoMirror: true, Repo: &SessionRepoInfo{URL: "https://github.com/x/s.git", Secret: "gh"}},
		{Label: "data-vol", GuestPath: "/var/lib/data"},
	}

	labels, err := SetupVolumesPhase(context.Background(), cli, cfg, "myproj", "/Users/me/myproj", entities, scriptedRunScript(t, true))
	require.NoError(t, err)

	assert.Equal(t,
		[]string{syncname.ConfigSyncLabel, "app", "data-vol"},
		labels,
		"expected label list must put config-sync first, then entity labels in BuildEntities order, excluding NoMirror")
}

// ---------- StopPhase / TeardownPhase ----------

func TestStopPhase_FlushAndPauseAll(t *testing.T) {
	sc := &scriptedCLI{
		listSessions: []mutagen.SyncSession{
			mutagentest.Labelled("myproj", "app", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-app", Status: "watching", BetaHost: guesthost.For("myproj")}),
			mutagentest.Labelled("myproj", "data", mutagen.SyncSession{ID: "s2", Name: "devm-myproj-data", Status: "watching", BetaHost: guesthost.For("myproj")}),
			mutagentest.Labelled("myproj", "pg", mutagen.SyncSession{ID: "s3", Name: "devm-myproj-pg", Status: "watching", BetaHost: guesthost.For("myproj")}),
		},
	}
	cli := sc.build()

	err := StopPhase(context.Background(), cli, "myproj", true)
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"s1", "s2", "s3"}, sc.flushCalls)
	assert.ElementsMatch(t, []string{"s1", "s2", "s3"}, sc.pauseCalls)
}

// ---------- FlushAll ----------

func TestFlushAll_FlushesActiveOnlyAndFailsFast(t *testing.T) {
	sc := &scriptedCLI{
		listSessions: []mutagen.SyncSession{
			mutagentest.Labelled("myproj", "app", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-app", Status: "watching", Paused: false, BetaHost: guesthost.For("myproj")}),
			mutagentest.Labelled("myproj", "data", mutagen.SyncSession{ID: "s2", Name: "devm-myproj-data", Status: "watching", Paused: true, BetaHost: guesthost.For("myproj")}),
			mutagentest.Labelled("myproj", "pg", mutagen.SyncSession{ID: "s3", Name: "devm-myproj-pg", Status: "watching", Paused: false, BetaHost: guesthost.For("myproj")}),
			mutagentest.Labelled("myproj", "extra", mutagen.SyncSession{ID: "s4", Name: "devm-myproj-extra", Status: "watching", Paused: false, BetaHost: guesthost.For("myproj")}),
		},
		flushErrs: map[string]string{"s3": "boom"},
	}
	cli := sc.build()

	err := FlushAll(context.Background(), cli, "myproj")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom")

	assert.Equal(t, []string{"s1", "s3"}, sc.flushCalls,
		"paused s2 must be skipped, and the loop must stop at the first error (s4 never reached)")
}

func TestFlushAll_FlushesAllNonPausedOnSuccess(t *testing.T) {
	sc := &scriptedCLI{
		listSessions: []mutagen.SyncSession{
			mutagentest.Labelled("myproj", "app", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-app", Status: "watching", Paused: false, BetaHost: guesthost.For("myproj")}),
			mutagentest.Labelled("myproj", "data", mutagen.SyncSession{ID: "s2", Name: "devm-myproj-data", Status: "watching", Paused: true, BetaHost: guesthost.For("myproj")}),
			mutagentest.Labelled("myproj", "pg", mutagen.SyncSession{ID: "s3", Name: "devm-myproj-pg", Status: "watching", Paused: false, BetaHost: guesthost.For("myproj")}),
		},
	}
	cli := sc.build()

	err := FlushAll(context.Background(), cli, "myproj")
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"s1", "s3"}, sc.flushCalls)
}

// A session still connecting, as one waiting out mutagen's reconnect
// interval is, cannot be flushed: FlushAll waits for it to synchronize
// and fails, naming it, when it does not, without flushing it.
func TestFlushAll_SessionThatNeverSynchronizesFails(t *testing.T) {
	sc := &scriptedCLI{
		listSessions: []mutagen.SyncSession{
			mutagentest.Labelled("myproj", "app", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-app", Status: "connecting-beta", BetaHost: guesthost.For("myproj")}),
		},
		resumedStatus: "connecting-beta",
		synchronizing: 300 * time.Millisecond,
	}
	err := FlushAll(context.Background(), sc.build(), "myproj")
	var ne *mutagen.NotSynchronizingError
	require.ErrorAs(t, err, &ne)
	assert.Contains(t, err.Error(), "devm-myproj-app")
	assert.Empty(t, sc.flushCalls)
}

// A failed start whose VM is no longer running has no guest to flush
// with: nothing is flushed, and that is not a failure.
func TestFlushBeforeTeardown_VMNotRunningFlushesNothing(t *testing.T) {
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{
		mutagentest.Labelled("myproj", "app", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-app", Status: "disconnected", BetaHost: guesthost.For("myproj")}),
	}}
	require.NoError(t, FlushBeforeTeardown(context.Background(), sc.build(), "myproj", false))
	assert.Empty(t, sc.resumeCalls)
	assert.Empty(t, sc.flushCalls)
}

// ---------- FlushSession ----------

// A repo's sync wait on a session waiting out mutagen's reconnect
// interval (unpaused, disconnected, as after its VM was stopped outside
// devm) reconnects it, then flushes it: mutagen refuses the flush until
// it is synchronizing.
func TestFlushSession_ReconnectsADisconnectedSessionBeforeTheFlush(t *testing.T) {
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{
		mutagentest.Labelled("myproj", "app", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-app", Status: "disconnected", BetaHost: guesthost.For("myproj")}),
	}}
	res, err := FlushSession(context.Background(), sc.build(), "myproj", "app")
	require.NoError(t, err)
	assert.Equal(t, FlushResultFlushed, res)
	assert.Equal(t, []string{"s1"}, sc.resumeCalls)
	assert.Equal(t, []string{"s1"}, sc.flushCalls)
}

// A stop whose guest is already gone does not wait for its sessions to
// synchronize: the reconnect fails at once, the flush is skipped and
// logged, and the session is still paused.
func TestStopPhase_UnreachableGuestSkipsTheFlushAtOnce(t *testing.T) {
	errs := captureDaemonErrors(t)
	sc := &scriptedCLI{
		listSessions: []mutagen.SyncSession{
			mutagentest.Labelled("myproj", "app", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-app", Status: "disconnected", BetaHost: guesthost.For("myproj")}),
		},
		resumeErrs:    map[string]string{"s1": "unable to connect to beta"},
		resumedStatus: "connecting-beta",
		synchronizing: time.Minute,
	}
	err := runWithin(t, 10*time.Second, func() error { return StopPhase(context.Background(), sc.build(), "myproj", true) })
	require.NoError(t, err)
	assert.Empty(t, sc.flushCalls)
	assert.Equal(t, []string{"s1"}, sc.pauseCalls)
	assert.Contains(t, errs.String(), "unable to connect to beta")
}

func TestFlushSession_FlushesOnlyTheNamedSession(t *testing.T) {
	sc := &scriptedCLI{
		listSessions: []mutagen.SyncSession{
			mutagentest.Labelled("myproj", "app", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-app", Status: "watching", BetaHost: guesthost.For("myproj")}),
			// Shares the "devm-myproj-data" prefix, listed first: must not be flushed.
			mutagentest.Labelled("myproj", "data2", mutagen.SyncSession{ID: "s3", Name: "devm-myproj-data2", Status: "watching", BetaHost: guesthost.For("myproj")}),
			mutagentest.Labelled("myproj", "data", mutagen.SyncSession{ID: "s2", Name: "devm-myproj-data", Status: "watching", BetaHost: guesthost.For("myproj")}),
			mutagentest.Labelled("other", "data", mutagen.SyncSession{ID: "s4", Name: "devm-other-data", Status: "watching", BetaHost: guesthost.For("other")}),
		},
	}
	cli := sc.build()

	res, err := FlushSession(context.Background(), cli, "myproj", "data")
	require.NoError(t, err)
	assert.Equal(t, FlushResultFlushed, res)
	assert.Equal(t, []string{"s2"}, sc.flushCalls)
}

func TestFlushSession_PausedSessionIsNotFlushed(t *testing.T) {
	sc := &scriptedCLI{
		listSessions: []mutagen.SyncSession{
			mutagentest.Labelled("myproj", "data2", mutagen.SyncSession{ID: "s3", Name: "devm-myproj-data2", Status: "watching", BetaHost: guesthost.For("myproj")}),
			mutagentest.Labelled("myproj", "data", mutagen.SyncSession{ID: "s2", Name: "devm-myproj-data", Status: "disconnected", Paused: true, BetaHost: guesthost.For("myproj")}),
		},
	}
	cli := sc.build()

	res, err := FlushSession(context.Background(), cli, "myproj", "data")
	require.NoError(t, err)
	assert.Equal(t, FlushResultPaused, res)
	assert.Empty(t, sc.flushCalls)
}

func TestFlushSession_FlushErrorNamesTheSession(t *testing.T) {
	sc := &scriptedCLI{
		listSessions: []mutagen.SyncSession{
			mutagentest.Labelled("myproj", "data", mutagen.SyncSession{ID: "s2", Name: "devm-myproj-data", Status: "watching", BetaHost: guesthost.For("myproj")}),
		},
		flushErrs: map[string]string{"s2": "boom"},
	}
	cli := sc.build()

	_, err := FlushSession(context.Background(), cli, "myproj", "data")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "devm-myproj-data")
	assert.Contains(t, err.Error(), "boom")
}

func TestFlushSession_MissingSessionIsAnError(t *testing.T) {
	sc := &scriptedCLI{
		listSessions: []mutagen.SyncSession{
			mutagentest.Labelled("myproj", "data2", mutagen.SyncSession{ID: "s3", Name: "devm-myproj-data2", Status: "watching", BetaHost: guesthost.For("myproj")}),
		},
	}
	cli := sc.build()

	_, err := FlushSession(context.Background(), cli, "myproj", "data")
	var nf *MutagenSessionNotFoundError
	require.ErrorAs(t, err, &nf)
	assert.Equal(t, "devm-myproj-data", nf.Name)
	assert.Empty(t, sc.flushCalls)
}

func TestTeardownPhase_TerminateAll(t *testing.T) {
	sc := &scriptedCLI{
		listSessions: []mutagen.SyncSession{
			mutagentest.Labelled("myproj", "app", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-app", Status: "watching", BetaHost: guesthost.For("myproj")}),
			mutagentest.Labelled("myproj", "data", mutagen.SyncSession{ID: "s2", Name: "devm-myproj-data", Status: "watching", BetaHost: guesthost.For("myproj")}),
			mutagentest.Labelled("myproj", "pg", mutagen.SyncSession{ID: "s3", Name: "devm-myproj-pg", Status: "watching", BetaHost: guesthost.For("myproj")}),
		},
	}
	cli := sc.build()

	err := TeardownPhase(context.Background(), cli, testSessionsIdentity(t), "myproj")
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"s1", "s2", "s3"}, sc.terminateCall)
}

// TestTeardownPhase_TerminatesConfigSyncSession locks in that
// `devm stop --destroy` cleans up the project's dedicated config-sync
// session through the same project-label selection that covers every
// other per-entity session — config-sync has no special-case teardown
// path.
func TestTeardownPhase_TerminatesConfigSyncSession(t *testing.T) {
	sc := &scriptedCLI{
		listSessions: []mutagen.SyncSession{
			mutagentest.Labelled("myproj", "app", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-app", Status: "watching", BetaHost: guesthost.For("myproj")}),
			mutagentest.Labelled("myproj", syncname.ConfigSyncLabel, mutagen.SyncSession{ID: "cfg1", Name: mutagen.SessionName("myproj", syncname.ConfigSyncLabel), Status: "watching", BetaHost: guesthost.For("myproj")}),
		},
	}
	cli := sc.build()

	err := TeardownPhase(context.Background(), cli, testSessionsIdentity(t), "myproj")
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"s1", "cfg1"}, sc.terminateCall)
}

// TestTeardownPhase_ReportsEveryUnterminatedSession pins that one
// terminate failure neither stops the others nor disappears: every
// session is attempted, and the error names each one left behind.
func TestTeardownPhase_ReportsEveryUnterminatedSession(t *testing.T) {
	sc := &scriptedCLI{
		listSessions: []mutagen.SyncSession{
			mutagentest.Labelled("myproj", "app", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-app", BetaHost: guesthost.For("myproj")}),
			mutagentest.Labelled("myproj", "data", mutagen.SyncSession{ID: "s2", Name: "devm-myproj-data", BetaHost: guesthost.For("myproj")}),
			mutagentest.Labelled("myproj", "pg", mutagen.SyncSession{ID: "s3", Name: "devm-myproj-pg", BetaHost: guesthost.For("myproj")}),
			mutagentest.Labelled("myproj", "config-sync", mutagen.SyncSession{ID: "cfg1", Name: "devm-myproj-config-sync", BetaHost: guesthost.For("myproj")}),
		},
		terminateErrs: map[string]string{"s1": "boom-s1", "s3": "boom-s3", "cfg1": "boom-cfg"},
	}

	err := TeardownPhase(context.Background(), sc.build(), testSessionsIdentity(t), "myproj")
	require.Error(t, err)

	assert.ElementsMatch(t, []string{"s1", "s2", "s3", "cfg1"}, sc.terminateCall,
		"every session must be attempted despite earlier failures")
	var te *MutagenTeardownError
	require.ErrorAs(t, err, &te)
	assert.ElementsMatch(t, []string{"devm-myproj-app", "devm-myproj-pg", "devm-myproj-config-sync"}, te.Unterminated)
	for _, want := range []string{"devm-myproj-app", "devm-myproj-pg", "devm-myproj-config-sync", "boom-s1", "boom-s3", "boom-cfg"} {
		assert.Contains(t, err.Error(), want)
	}
	assert.NotContains(t, err.Error(), "devm-myproj-data", "a terminated session is not reported")
}

// TestTeardownPhase_RemovesProjectSessionConfigs pins that teardown
// deletes the project's generated session config files and leaves
// other projects' alone.
func TestTeardownPhase_RemovesProjectSessionConfigs(t *testing.T) {
	cfg := testSessionsIdentity(t)
	mine := mutagen.ConfigFilePath(mutagenSessionsDir(cfg), "myproj", "app")
	other := mutagen.ConfigFilePath(mutagenSessionsDir(cfg), "myproj-api", "app")
	for _, p := range []string{mine, other} {
		require.NoError(t, mutagen.WriteConfigFile(p, mutagen.ComposeConfig(nil)))
	}

	require.NoError(t, TeardownPhase(context.Background(), (&scriptedCLI{}).build(), cfg, "myproj"))

	assert.NoDirExists(t, filepath.Dir(mine))
	assert.FileExists(t, other)
}

// TestTeardownPhase_RejectsEmptyProject pins the guard that keeps an
// empty project id from removing every project's session configs.
func TestTeardownPhase_RejectsEmptyProject(t *testing.T) {
	cfg := testSessionsIdentity(t)
	other := mutagen.ConfigFilePath(mutagenSessionsDir(cfg), "someproj", "app")
	require.NoError(t, mutagen.WriteConfigFile(other, mutagen.ComposeConfig(nil)))

	sc := &scriptedCLI{}
	err := TeardownPhase(context.Background(), sc.build(), cfg, "")
	require.Error(t, err)
	assert.FileExists(t, other)
	assert.Empty(t, sc.terminateCall)
}

// TestTeardownPhase_FailedListStillRemovesConfigs pins that a failed
// session list is reported, and does not stop the config cleanup.
func TestTeardownPhase_FailedListStillRemovesConfigs(t *testing.T) {
	cfg := testSessionsIdentity(t)
	mine := mutagen.ConfigFilePath(mutagenSessionsDir(cfg), "myproj", "app")
	require.NoError(t, mutagen.WriteConfigFile(mine, mutagen.ComposeConfig(nil)))

	sc := &scriptedCLI{listErr: "unable to connect to daemon"}
	err := TeardownPhase(context.Background(), sc.build(), cfg, "myproj")
	require.Error(t, err)

	var te *MutagenTeardownError
	require.ErrorAs(t, err, &te)
	assert.Contains(t, err.Error(), "list sessions")
	assert.Contains(t, err.Error(), "unable to connect to daemon")
	assert.Empty(t, te.Unterminated, "with no list, no session can be named; the list error stands for all of them")
	assert.NoDirExists(t, filepath.Dir(mine))
}

// A repo already in the guest is not cloned again. On a VM with a
// baseline its origin is set to the approved URL when that differs
// from the URL the baseline applied (a repos.<name>.url change, a
// restart), so the change takes effect without dropping the guest's
// work; otherwise origin is left as the guest user set it. On a VM
// with no baseline origin is always set. The fake runs the guest
// script for real (as this user, not devm) against a local git repo
// standing in for the guest's.
func TestSetupReposPhase_ExistingRepoOriginFollowsAURLChange(t *testing.T) {
	cfg := testSessionsIdentity(t)
	for _, tc := range []struct {
		name       string
		noMirror   bool
		applied    *AppliedRepos
		wantOrigin string
	}{
		{"url changed, no mirror", true, appliedAt("https://github.com/me/old.git"), "https://github.com/me/new.git"},
		{"url changed, mirrored", false, appliedAt("https://github.com/me/old.git"), "https://github.com/me/new.git"},
		{"url unchanged", true, appliedAt("https://github.com/me/new.git"), "git@github.com:me/fork.git"},
		{"no baseline, no mirror", true, nil, "https://github.com/me/new.git"},
		{"no baseline, mirrored", false, nil, "https://github.com/me/new.git"},
		{"not in the baseline, no mirror", true, &AppliedRepos{URLs: map[string]string{}}, "https://github.com/me/new.git"},
		{"not in the baseline, mirrored", false, &AppliedRepos{URLs: map[string]string{}}, "https://github.com/me/new.git"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guestRepo := "/home/devm/app"
			localRepo := t.TempDir()
			// The guest script below runs git too.
			gittest.Isolate(t)
			gitIn := func(args ...string) string { return gittest.Run(t, localRepo, args...) }
			gitIn("init", "-q")
			// The guest user's own choice of remote.
			gitIn("remote", "add", "origin", "git@github.com:me/fork.git")

			var cloned bool
			guestExec := func(script string) (string, string, int, error) {
				if strings.Contains(script, "ls -A") {
					return "populated\n", "", 0, nil
				}
				if strings.Contains(script, "git clone") {
					cloned = true
				}
				body, ok := strings.CutPrefix(script, "sudo -u devm ")
				if !ok {
					return "", "", 0, nil
				}
				body = strings.ReplaceAll(body, guestRepo, localRepo)
				out, err := exec.Command("sh", "-c", body).CombinedOutput()
				if exitErr, isExit := err.(*exec.ExitError); isExit {
					return "", string(out), exitErr.ExitCode(), nil
				}
				return string(out), "", 0, err
			}
			project := fmt.Sprintf("myproj%v", tc.noMirror)
			cli := (&scriptedCLI{listSessions: []mutagen.SyncSession{mutagentest.Labelled(project, "app", mutagen.SyncSession{ID: "sess-app", Name: mutagen.SessionName(project, "app"), BetaHost: guesthost.For(project)})}}).build()
			entities := []SessionEntity{{
				Label:     "app",
				GuestPath: guestRepo,
				NoMirror:  tc.noMirror,
				Repo:      &SessionRepoInfo{URL: "https://github.com/me/new.git"},
			}}
			require.NoError(t, SetupReposPhase(context.Background(), cli, cfg, project, entities, tc.applied, guestExec, "/etc/ssl/certs/devm-ca.crt"))
			assert.False(t, cloned)
			assert.Equal(t, tc.wantOrigin, gitIn("remote", "get-url", "origin"))
		})
	}
}

func appliedAt(url string) *AppliedRepos {
	return &AppliedRepos{URLs: map[string]string{"/home/devm/app": url}}
}

// A mirrored repo whose origin is stale (no baseline, or a repo the
// baseline does not list, such as one re-added over its kept mirror)
// and whose mirror holds a checkout gets origin set in the guest, once
// the sync has filled the guest from the mirror: whether the guest was
// still empty or part hydrated at repo-clone, its session is flushed
// first. The host never runs git in the mirror, and nothing is cloned.
func TestSetupReposPhase_StaleMirroredRepoSetsOriginInTheGuestOnceSynced(t *testing.T) {
	for _, applied := range []struct {
		name string
		a    *AppliedRepos
	}{{"no baseline", nil}, {"not in the baseline", &AppliedRepos{URLs: map[string]string{}}}} {
		for _, guestScan := range []string{"empty\n", "populated\n"} {
			t.Run(applied.name+" "+strings.TrimSpace(guestScan), func(t *testing.T) {
				cfg := testSessionsIdentity(t)
				macDir, _, err := ensureMirrorDir(cfg, "myproj", "app")
				require.NoError(t, err)
				gitIn := func(args ...string) string { return gittest.Run(t, macDir, args...) }
				gitIn("init", "-q")
				gitIn("remote", "add", "origin", "https://github.com/me/old.git")

				sc := &scriptedCLI{listSessions: []mutagen.SyncSession{mutagentest.Labelled("myproj", "app", mutagen.SyncSession{ID: "sess-app", Name: mutagen.SessionName("myproj", "app"), BetaHost: guesthost.For("myproj")})}}
				var originScripts []string
				var flushedFirst bool
				guestExec := func(script string) (string, string, int, error) {
					if strings.Contains(script, "ls -A") {
						return guestScan, "", 0, nil
					}
					if strings.Contains(script, "git clone") {
						t.Errorf("unexpected clone: %s", script)
					}
					if strings.Contains(script, "remote set-url origin") {
						originScripts = append(originScripts, script)
						flushedFirst = len(sc.flushCalls) > 0
					}
					return "", "", 0, nil
				}
				entities := []SessionEntity{{
					Label:     "app",
					GuestPath: "/home/devm/app",
					Repo:      &SessionRepoInfo{URL: "https://github.com/me/new.git"},
				}}
				require.NoError(t, SetupReposPhase(context.Background(), sc.build(), cfg, "myproj", entities, applied.a, guestExec, "/etc/ssl/certs/devm-ca.crt"))
				require.Len(t, originScripts, 1, "origin is set in the guest")
				assert.Contains(t, originScripts[0], "https://github.com/me/new.git")
				assert.Contains(t, originScripts[0], "/home/devm/app")
				assert.True(t, flushedFirst, "the session is flushed before origin is set")
				assert.Equal(t, []string{"sess-app"}, sc.flushCalls)
				assert.Equal(t, "https://github.com/me/old.git", gitIn("remote", "get-url", "origin"), "the host leaves the mirror alone")
			})
		}
	}
}

// A guest can plant a .git file or a .git/commondir in a repo's mirror
// pointing at another repo on the Mac. Neither the repo check nor the
// origin change may touch that repo: both run git in the guest only.
func TestSetupPhases_PlantedMirrorRedirectTouchesNoMacRepo(t *testing.T) {
	for name, plant := range map[string]func(t *testing.T, macDir, victimGit string){
		"a .git file": func(t *testing.T, macDir, victimGit string) {
			require.NoError(t, os.WriteFile(filepath.Join(macDir, ".git"), []byte("gitdir: "+victimGit+"\n"), 0o644))
		},
		"a commondir": func(t *testing.T, macDir, victimGit string) {
			gittest.Run(t, macDir, "init", "-q")
			require.NoError(t, os.WriteFile(filepath.Join(macDir, ".git", "commondir"), []byte(victimGit+"\n"), 0o644))
			require.NoError(t, os.RemoveAll(filepath.Join(macDir, ".git", "refs")))
			require.NoError(t, os.RemoveAll(filepath.Join(macDir, ".git", "objects")))
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testSessionsIdentity(t)
			victim := t.TempDir()
			victimGit := func(args ...string) string { return gittest.Run(t, victim, args...) }
			victimGit("init", "-q")
			victimGit("commit", "-q", "--allow-empty", "-m", "root")
			victimGit("remote", "add", "origin", "https://github.com/me/private.git")
			victimConfig, err := os.ReadFile(filepath.Join(victim, ".git", "config"))
			require.NoError(t, err)

			macDir, _, err := ensureMirrorDir(cfg, "myproj", "app")
			require.NoError(t, err)
			plant(t, macDir, filepath.Join(victim, ".git"))

			sc := &scriptedCLI{listSessions: []mutagen.SyncSession{mutagentest.Labelled("myproj", "app", mutagen.SyncSession{ID: "sess-app", Name: mutagen.SessionName("myproj", "app"), BetaHost: guesthost.For("myproj")})}}
			guestExec := func(script string) (string, string, int, error) {
				if strings.Contains(script, "ls -A") {
					return "empty\n", "", 0, nil
				}
				return "", "", 0, nil
			}
			entities := []SessionEntity{{
				Label:     "app",
				GuestPath: "/home/devm/app",
				Repo:      &SessionRepoInfo{URL: "https://github.com/me/project.git"},
			}}
			_, err = SetupVolumesPhase(context.Background(), sc.build(), cfg, "myproj", "/Users/me/myproj", entities, guestExec)
			require.NoError(t, err)
			require.NoError(t, SetupReposPhase(context.Background(), sc.build(), cfg, "myproj", entities, nil, guestExec, "/etc/ssl/certs/devm-ca.crt"))

			after, err := os.ReadFile(filepath.Join(victim, ".git", "config"))
			require.NoError(t, err)
			assert.Equal(t, string(victimConfig), string(after), "the repo outside the mirror is untouched")
			assert.Equal(t, "https://github.com/me/private.git", victimGit("remote", "get-url", "origin"))
		})
	}
}

// appliedRepos reads the URLs the baseline applied, keyed by the
// guest path the approved config's entities use, and is nil without a
// baseline.
func TestAppliedRepos(t *testing.T) {
	applied, err := appliedRepos(nil, t.TempDir())
	require.NoError(t, err)
	assert.Nil(t, applied)

	base := StateSnapshot{Cfg: schema.Config{Repos: map[string]schema.RepoConfig{
		"data": {URL: strPtr("https://github.com/me/data.git"), Volume: boolPtrTest(true)},
		"main": {URL: strPtr("https://github.com/me/main.git"), Primary: boolPtrTest(true)},
	}}}
	applied, err = appliedRepos(&base, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, &AppliedRepos{URLs: map[string]string{
		"/home/devm/data": "https://github.com/me/data.git",
		"/home/devm/main": "https://github.com/me/main.git",
	}}, applied)
}

// A baseline that records no approved origin does not say what URL its
// url-less repo applied: appliedRepos leaves that repo out, so the
// start sets its origin, and keeps every other repo's URL.
func TestAppliedRepos_ABaselineWithNoOrigin(t *testing.T) {
	macCwd := filepath.Join(t.TempDir(), "proj")
	base := StateSnapshot{Cfg: schema.Config{Repos: map[string]schema.RepoConfig{
		"data": {URL: strPtr("https://github.com/me/data.git"), Volume: boolPtrTest(true)},
		"main": {Secret: "gh"},
	}}}
	applied, err := appliedRepos(&base, macCwd)
	require.NoError(t, err)
	assert.Equal(t, &AppliedRepos{URLs: map[string]string{
		"/home/devm/data": "https://github.com/me/data.git",
	}}, applied)
	assert.True(t, applied.originStale(&SessionEntity{GuestPath: "/home/devm/proj", Repo: &SessionRepoInfo{URL: "https://github.com/me/main.git"}}))
	assert.Len(t, base.Cfg.Repos, 2, "the baseline itself is not changed")
}

func boolPtrTest(b bool) *bool { return &b }

// FlushAll, which a failed start's teardown runs, ends with its
// context: a Ctrl-C ends a flush whose guest agent never answers.
func TestFlushAll_EndsWithItsContext(t *testing.T) {
	sc := &scriptedCLI{
		listSessions: []mutagen.SyncSession{mutagentest.Labelled("myproj", "app", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-app", Status: "watching", BetaHost: guesthost.For("myproj")})},
		flushBlocks:  true,
		flush:        mutagen.FlushLimits{Stall: time.Minute, Total: time.Minute, Poll: time.Minute},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err := runWithin(t, 10*time.Second, func() error { return FlushAll(ctx, sc.build(), "myproj") })
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// A resume whose guest agent never answers ends at the host's deadline:
// a start's volume sync does not hold the project lock on it.
func TestSetupVolumesPhase_HungResumeEndsAtTheHostsDeadline(t *testing.T) {
	cfg := testSessionsIdentity(t)
	sc := &scriptedCLI{
		listSessions:  []mutagen.SyncSession{mutagentest.Labelled("myproj", "app", mutagen.SyncSession{ID: "s1", Name: mutagen.SessionName("myproj", "app"), Paused: true, BetaHost: guesthost.For("myproj")})},
		controlBlocks: true,
		control:       100 * time.Millisecond,
	}
	err := runWithin(t, 10*time.Second, func() error {
		_, err := SetupVolumesPhase(context.Background(), sc.build(), cfg, "myproj", t.TempDir(), []SessionEntity{{
			Label: "app", GuestPath: "/home/devm/app",
		}}, scriptedRunScript(t, false))
		return err
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, []string{"s1"}, sc.resumeCalls)
}

// The stop's whole phase has one budget: with every session's pause
// hanging, it ends at the budget, not at a deadline per session.
func TestStopPhase_HasOneBudgetForTheWholePhase(t *testing.T) {
	orig := stopBudget
	stopBudget = 300 * time.Millisecond
	t.Cleanup(func() { stopBudget = orig })
	var sessions []mutagen.SyncSession
	for i := 0; i < 10; i++ {
		sessions = append(sessions, mutagentest.Labelled("myproj", fmt.Sprintf("v%d", i), mutagen.SyncSession{ID: fmt.Sprintf("s%d", i), Name: fmt.Sprintf("devm-myproj-v%d", i), Paused: true, BetaHost: guesthost.For("myproj")}))
	}
	sc := &scriptedCLI{listSessions: sessions, controlBlocks: true, control: time.Minute}
	start := time.Now()
	require.NoError(t, runWithin(t, 10*time.Second, func() error { return StopPhase(context.Background(), sc.build(), "myproj", true) }))
	assert.Less(t, time.Since(start), 3*time.Second)
	assert.GreaterOrEqual(t, time.Since(start), stopBudget, "the pauses hang until the budget ends")
	assert.Len(t, sc.pauseCalls, 10, "every session's pause is attempted")
}

// The flush before a failed start's VM is destroyed is best-effort: it
// flushes every one of the project's sessions, even past a failed
// flush, and then reports each failure.
func TestFlushBeforeTeardown_FlushesEverySessionThenReports(t *testing.T) {
	sc := &scriptedCLI{
		listSessions: []mutagen.SyncSession{
			mutagentest.Labelled("app", "data", mutagen.SyncSession{ID: "own1", Name: "devm-app-data", BetaHost: guesthost.For("app")}),
			mutagentest.Labelled("app", "repo", mutagen.SyncSession{ID: "own2", Name: "devm-app-repo", BetaHost: guesthost.For("app")}),
		},
		flushErrs: map[string]string{"own1": "boom-own1", "own2": "boom-own2"},
	}
	err := FlushBeforeTeardown(context.Background(), sc.build(), "app", true)
	assert.ElementsMatch(t, []string{"own1", "own2"}, sc.flushCalls)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom-own1")
	assert.Contains(t, err.Error(), "boom-own2")
}

// Project web has a volume labelled api-cache, so its session is named
// devm-web-api-cache, under project web-api's name prefix. Starting,
// stopping and tearing down web-api must neither fail on it nor touch
// it.
func TestShorterProjectsSessionDoesNotBreakTheLongerProject(t *testing.T) {
	cfg := testSessionsIdentity(t)
	sessions := func() []mutagen.SyncSession {
		return []mutagen.SyncSession{
			mutagentest.Labelled("web", "api-cache", mutagen.SyncSession{ID: "web-cache", Name: "devm-web-api-cache", Status: "watching", BetaHost: guesthost.For("web")}),
			mutagentest.Labelled("web-api", "repo", mutagen.SyncSession{ID: "own", Name: "devm-web-api-repo", Status: "watching", BetaHost: guesthost.For("web-api")}),
		}
	}

	errs := captureDaemonErrors(t)
	sc := &scriptedCLI{listSessions: sessions()}
	require.NoError(t, FlushAll(context.Background(), sc.build(), "web-api"))
	assert.Equal(t, []string{"own"}, sc.flushCalls)

	sc = &scriptedCLI{listSessions: sessions()}
	require.NoError(t, StopPhase(context.Background(), sc.build(), "web-api", true))
	assert.Equal(t, []string{"own"}, sc.pauseCalls)
	assert.Empty(t, errs.String())

	sc = &scriptedCLI{listSessions: sessions()}
	require.NoError(t, FlushBeforeTeardown(context.Background(), sc.build(), "web-api", true))

	sc = &scriptedCLI{listSessions: sessions()}
	require.NoError(t, TeardownPhase(context.Background(), sc.build(), cfg, "web-api"))
	assert.Equal(t, []string{"own"}, sc.terminateCall)

	sc = &scriptedCLI{listSessions: sessions()}
	require.NoError(t, StopPhase(context.Background(), sc.build(), "web", true))
	assert.Equal(t, []string{"web-cache"}, sc.pauseCalls, "web's own session is web's")
}

// ---------- unlabeled sessions of an earlier devm ----------

// A config session made before the rename (devm-config-<p>) carries no
// labels. The next start flushes it, ends it, and syncs the config
// files through a labelled config session instead.
func TestSetupVolumesPhase_ReplacesALegacyConfigSession(t *testing.T) {
	cfg := testSessionsIdentity(t)
	legacy := mutagen.SyncSession{ID: "legacy", Name: "devm-config-web", BetaHost: guesthost.For("web"), BetaPath: schema.GuestHomeDir}
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{legacy}, stateful: true}

	_, err := SetupVolumesPhase(context.Background(), sc.build(), cfg, "web", t.TempDir(), nil, scriptedRunScript(t, true))
	require.NoError(t, err)

	assert.Equal(t, []string{"legacy"}, sc.resumeCalls, "reconnected before its flush")
	assert.Equal(t, []string{"legacy"}, sc.flushCalls, "flushed before it ends")
	assert.Equal(t, []string{"legacy"}, sc.terminateCall)
	args := findCreateArgs(sc.createArgs, mutagen.SessionName("web", syncname.ConfigSyncLabel))
	require.NotNil(t, args)
	assert.Contains(t, args, "devm-project=web")
}

// An unlabeled repo or volume session whose entity is still configured
// is resumed when paused, flushed and ended, as a warm start resumes a
// paused session, and the entity's session is created again with labels.
func TestSetupVolumesPhase_ReplacesAnUnlabeledEntitySession(t *testing.T) {
	cfg := testSessionsIdentity(t)
	old := mutagen.SyncSession{ID: "old-data", Name: "devm-web-data", Paused: true, BetaHost: guesthost.For("web"), BetaPath: "/var/lib/data"}
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{old}, stateful: true}

	_, err := SetupVolumesPhase(context.Background(), sc.build(), cfg, "web", t.TempDir(),
		[]SessionEntity{{Label: "data", GuestPath: "/var/lib/data"}}, scriptedRunScript(t, true))
	require.NoError(t, err)

	assert.Equal(t, []string{"old-data"}, sc.resumeCalls)
	assert.Equal(t, []string{"old-data"}, sc.flushCalls)
	assert.Equal(t, []string{"old-data"}, sc.terminateCall)
	args := findCreateArgs(sc.createArgs, mutagen.SessionName("web", "data"))
	require.NotNil(t, args, "the entity's session is created again")
	assert.Contains(t, args, "devm-entity=data")
}

// A paused unlabeled session for an entity no longer in the config is
// ended as it is, and nothing is created for it.
func TestSetupVolumesPhase_EndsAPausedUnlabeledSessionOfARemovedEntity(t *testing.T) {
	cfg := testSessionsIdentity(t)
	old := mutagen.SyncSession{ID: "old-claude", Name: "devm-web-claude", Paused: true, BetaHost: guesthost.For("web")}
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{old}, stateful: true}

	_, err := SetupVolumesPhase(context.Background(), sc.build(), cfg, "web", t.TempDir(),
		[]SessionEntity{{Label: "data", GuestPath: "/var/lib/data"}}, scriptedRunScript(t, true))
	require.NoError(t, err)

	assert.Empty(t, sc.resumeCalls)
	assert.Empty(t, sc.flushCalls)
	assert.Equal(t, []string{"old-claude"}, sc.terminateCall)
	assert.Nil(t, findCreateArgs(sc.createArgs, mutagen.SessionName("web", "claude")))
}

// An unlabeled session is the project's by its guest alone: another
// project's, though its name starts devm-web-, is left alone.
func TestSetupVolumesPhase_LeavesAnotherProjectsUnlabeledSession(t *testing.T) {
	cfg := testSessionsIdentity(t)
	other := mutagen.SyncSession{ID: "other", Name: "devm-web-api-data", BetaHost: guesthost.For("web-api")}
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{other}, stateful: true}

	_, err := SetupVolumesPhase(context.Background(), sc.build(), cfg, "web", t.TempDir(), nil, scriptedRunScript(t, true))
	require.NoError(t, err)

	assert.Empty(t, sc.resumeCalls)
	assert.Empty(t, sc.flushCalls)
	assert.Empty(t, sc.terminateCall)
}

// A flush that fails leaves the unlabeled session in place, and the
// start stops there with an error naming it: ending it would lose what
// it had not synced.
func TestSetupVolumesPhase_FailedFlushLeavesTheUnlabeledSession(t *testing.T) {
	cfg := testSessionsIdentity(t)
	old := mutagen.SyncSession{ID: "old-data", Name: "devm-web-data", BetaHost: guesthost.For("web")}
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{old}, stateful: true, flushErrs: map[string]string{"old-data": "boom"}}

	_, err := SetupVolumesPhase(context.Background(), sc.build(), cfg, "web", t.TempDir(),
		[]SessionEntity{{Label: "data", GuestPath: "/var/lib/data"}}, scriptedRunScript(t, true))
	var ue *mutagen.UnlabeledSessionError
	require.ErrorAs(t, err, &ue)
	assert.Contains(t, err.Error(), "devm-web-data")
	assert.Contains(t, err.Error(), "boom")
	assert.Empty(t, sc.terminateCall)
	assert.Empty(t, sc.createArgs)
}

// A project running when devm was upgraded has sessions with no labels
// until its next start. Stop treats them as it treats labelled ones: an
// unpaused one is flushed and paused, never ended, so the next start can
// resume it with its sync history and replace it. Another project's
// unlabeled session is left alone.
func TestStopPhase_FlushesAndPausesUnlabeledSessions(t *testing.T) {
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{
		{ID: "old-data", Name: "devm-web-data", BetaHost: guesthost.For("web")},
		{ID: "other", Name: "devm-web-api-data", BetaHost: guesthost.For("web-api")},
	}, stateful: true}
	require.NoError(t, StopPhase(context.Background(), sc.build(), "web", true))
	assert.Equal(t, []string{"old-data"}, sc.flushCalls)
	assert.Equal(t, []string{"old-data"}, sc.pauseCalls)
	assert.Empty(t, sc.terminateCall)
}

// A stop of a stopped project (stopped at the upgrade, or stopped while
// unsupervised and paused by the watchdog) finds its unlabeled sessions
// paused, and leaves them so: only the next start, with the VM up and
// the config at hand, can resume and flush them before replacing them.
func TestStopPhase_LeavesAPausedUnlabeledSessionAlone(t *testing.T) {
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{
		{ID: "old-data", Name: "devm-web-data", Paused: true, BetaHost: guesthost.For("web")},
	}, stateful: true}
	require.NoError(t, StopPhase(context.Background(), sc.build(), "web", true))
	assert.Empty(t, sc.flushCalls)
	assert.Empty(t, sc.pauseCalls)
	assert.Empty(t, sc.terminateCall)
	require.NoError(t, StopPhase(context.Background(), sc.build(), "web", true), "a repeated stop")
	assert.Empty(t, sc.terminateCall)
	assert.True(t, sc.listSessions[0].Paused)
}

// An unlabeled session whose flush fails is logged as an error and still
// paused, as a labelled session is.
func TestStopPhase_UnlabeledSessionWhoseFlushFailsIsPaused(t *testing.T) {
	errs := captureDaemonErrors(t)
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{
		{ID: "old-data", Name: "devm-web-data", BetaHost: guesthost.For("web")},
	}, flushErrs: map[string]string{"old-data": "boom"}}
	require.NoError(t, StopPhase(context.Background(), sc.build(), "web", true))
	assert.Equal(t, []string{"old-data"}, sc.pauseCalls)
	assert.Empty(t, sc.terminateCall)
	assert.Contains(t, errs.String(), "devm-web-data")
	assert.Contains(t, errs.String(), "boom")
}

// Teardown ends the project's unlabeled sessions with its labelled ones
// and leaves another project's.
func TestTeardownPhase_EndsUnlabeledSessions(t *testing.T) {
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{
		mutagentest.Labelled("web", "repo", mutagen.SyncSession{ID: "own", Name: "devm-web-repo", BetaHost: guesthost.For("web")}),
		{ID: "old-data", Name: "devm-web-data", BetaHost: guesthost.For("web")},
		{ID: "other", Name: "devm-web-api-data", BetaHost: guesthost.For("web-api")},
	}}
	require.NoError(t, TeardownPhase(context.Background(), sc.build(), testSessionsIdentity(t), "web"))
	assert.ElementsMatch(t, []string{"own", "old-data"}, sc.terminateCall)
}

// The flush before a failed start's VM goes covers unlabeled sessions.
func TestFlushBeforeTeardown_FlushesUnlabeledSessions(t *testing.T) {
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{
		{ID: "old-data", Name: "devm-web-data", BetaHost: guesthost.For("web")},
		{ID: "other", Name: "devm-web-api-data", BetaHost: guesthost.For("web-api")},
	}}
	require.NoError(t, FlushBeforeTeardown(context.Background(), sc.build(), "web", true))
	assert.Equal(t, []string{"old-data"}, sc.flushCalls)
}

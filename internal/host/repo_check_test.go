package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/guesthost"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/mutagen/mutagentest"
	"github.com/mdubb86/devm/internal/reconcile"
	"github.com/mdubb86/devm/internal/sandbox/tart"
)

// repoCheckFixture is a mirrored repo app whose Mac mirror has content
// and whose baseline already applied its URL, with a guest exec that
// answers the repo check with checkExit / checkStderr.
func repoCheckFixture(t *testing.T, checkExit int, checkStderr string) (sc *scriptedCLI, exec RunScript, checks *[]string, flushedFirst *bool, macDir string, run func() error) {
	t.Helper()
	return repoCheckFixtureWith(t, func(string) (string, string, int, error) {
		return "", checkStderr, checkExit, nil
	})
}

// repoCheckFixtureWith is repoCheckFixture with the repo check answered
// by answer.
func repoCheckFixtureWith(t *testing.T, answer func(script string) (string, string, int, error)) (sc *scriptedCLI, exec RunScript, checks *[]string, flushedFirst *bool, macDir string, run func() error) {
	t.Helper()
	cfg := testSessionsIdentity(t)
	macDir, _, err := ensureMirrorDir(cfg, "myproj", "app")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(macDir, "README"), []byte("x"), 0o644))
	sc = &scriptedCLI{listSessions: []mutagen.SyncSession{mutagentest.Labelled("myproj", "app", mutagen.SyncSession{ID: "sess-app", Name: mutagen.SessionName("myproj", "app"), BetaHost: guesthost.For("myproj")})}}
	checks = &[]string{}
	flushedFirst = new(bool)
	exec = func(script string) (string, string, int, error) {
		if strings.Contains(script, "ls -A") {
			return "populated\n", "", 0, nil
		}
		if strings.Contains(script, "git clone") {
			t.Errorf("unexpected clone: %s", script)
		}
		if strings.Contains(script, "rev-parse") {
			*checks = append(*checks, script)
			*flushedFirst = len(sc.flushCalls) > 0
			return answer(script)
		}
		return "", "", 0, nil
	}
	entities := []SessionEntity{{
		Label:         "app",
		GuestPath:     "/home/devm/app",
		MacMirrorPath: macDir,
		Repo:          &SessionRepoInfo{URL: "https://github.com/me/app.git"},
	}}
	applied := &AppliedRepos{URLs: map[string]string{"/home/devm/app": "https://github.com/me/app.git"}}
	run = func() error {
		return SetupReposPhase(context.Background(), sc.build(), cfg, "myproj", entities, applied, exec, "/etc/ssl/certs/devm-ca.crt")
	}
	return sc, exec, checks, flushedFirst, macDir, run
}

// A repo whose Mac mirror has content is checked in the guest, by the
// guest's git, once the sync has filled the guest: HEAD must name a
// commit that is there. The Mac never reads the repo.
func TestSetupReposPhase_ChecksTheSyncedRepoInTheGuest(t *testing.T) {
	sc, _, checks, flushedFirst, _, run := repoCheckFixture(t, 0, "")
	require.NoError(t, run())
	require.Len(t, *checks, 1)
	check := (*checks)[0]
	assert.Contains(t, check, "sudo -u devm")
	assert.Contains(t, check, "'/home/devm/app'")
	assert.Contains(t, check, "rev-parse --verify 'HEAD^{commit}'")
	assert.True(t, *flushedFirst, "the check runs once the sync has filled the guest")
	assert.Equal(t, []string{"sess-app"}, sc.flushCalls)
}

// A repo git finds broken fails the start loudly: it names the mirror
// and git's message, says how to inspect it, and never advises deleting
// it, since it may hold commits that exist nowhere else.
func TestSetupReposPhase_CorruptSyncedRepoFailsLoud(t *testing.T) {
	_, _, _, _, macDir, run := repoCheckFixture(t, 128, "fatal: bad object HEAD\n")
	err := run()
	require.Error(t, err)
	for _, want := range []string{"integrity check", macDir, "fatal: bad object HEAD", "do not delete it", "copy"} {
		assert.Contains(t, err.Error(), want)
	}
	assert.NotContains(t, err.Error(), "volume rm")
}

// A check that could not run (the guest exec failed, sudo or env
// failed, git is missing) says so and judges nothing: no corruption
// claim, and no advice that would delete the mirror.
func TestSetupReposPhase_RepoCheckThatCouldNotRunSaysSo(t *testing.T) {
	for name, tc := range map[string]struct {
		exit   int
		stderr string
	}{
		"tart exec failed":     {-1, ""},
		"guest agent error":    {1, "Error: guest agent is not reachable\n"},
		"git missing":          {127, "env: 'git': No such file or directory\n"},
		"128 without git text": {128, "something else\n"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, _, _, _, run := repoCheckFixture(t, tc.exit, tc.stderr)
			err := run()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "could not run the check")
			// A live reconcile reaches this check too, where a
			// `devm start` would be a warm attach that checks nothing.
			assert.Contains(t, err.Error(), "Run the command again")
			assert.NotContains(t, err.Error(), "devm start")
			assert.NotContains(t, err.Error(), "integrity check")
			assert.NotContains(t, err.Error(), "corrupt")
			assert.NotContains(t, err.Error(), "volume rm")
		})
	}
}

// withGuestScriptTimeout shortens the host's bound on a guest script
// for the test.
func withGuestScriptTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	orig := guestScriptTimeout
	guestScriptTimeout = d
	t.Cleanup(func() { guestScriptTimeout = orig })
}

// A sync that stops making progress fails the repo check, naming the
// repo; nothing is checked before the sync finishes.
func TestSetupReposPhase_HungSyncFailsWhenItStopsProgressing(t *testing.T) {
	sc, _, checks, _, _, run := repoCheckFixture(t, 0, "")
	sc.flushBlocks = true
	sc.flush = mutagen.FlushLimits{Stall: 100 * time.Millisecond, Total: time.Minute, Poll: 10 * time.Millisecond}

	err := runWithin(t, 10*time.Second, run)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "repo app")
	var stalled *mutagen.FlushStalledError
	assert.ErrorAs(t, err, &stalled)
	assert.Empty(t, *checks, "nothing is checked before the sync finishes")
}

// An in-guest check that never returns fails at the host's own
// deadline, naming the repo.
func TestSetupReposPhase_HungRepoCheckFailsAtTheHostsDeadline(t *testing.T) {
	withGuestScriptTimeout(t, 100*time.Millisecond)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	_, _, _, _, _, run := repoCheckFixtureWith(t, func(script string) (string, string, int, error) {
		if strings.Contains(script, "rev-parse") {
			<-release
		}
		return "", "", 0, nil
	})

	err := runWithin(t, 10*time.Second, run)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "repo app")
	assert.Contains(t, err.Error(), "did not finish within")
}

// A start the user cancels stops waiting on the sync at once.
func TestSetupReposPhase_CancelledStartStopsWaiting(t *testing.T) {
	sc, _, _, _, _, _ := repoCheckFixture(t, 0, "")
	sc.flushBlocks = true
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := runWithin(t, 10*time.Second, func() error {
		return SetupReposPhase(ctx, sc.build(), testSessionsIdentity(t), "myproj", []SessionEntity{{
			Label: "app", GuestPath: "/home/devm/app", Repo: &SessionRepoInfo{URL: "https://github.com/me/app.git"},
		}}, nil, scriptedRunScript(t, false), "/etc/ssl/certs/devm-ca.crt")
	})

	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

// runWithin runs fn, failing t if it has not returned within d.
func runWithin(t *testing.T, d time.Duration, fn func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		t.Fatalf("still waiting after %s", d)
		return nil
	}
}

// Setting origin on a checkout whose guest git never returns fails at
// the host's own deadline, naming the repo; the project lock is not
// held on the guest.
func TestSetupReposPhase_HungSetOriginFailsAtTheHostsDeadline(t *testing.T) {
	withGuestScriptTimeout(t, 100*time.Millisecond)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	cfg := testSessionsIdentity(t)
	exec := func(script string) (string, string, int, error) {
		switch {
		case strings.Contains(script, "ls -A"):
			return "populated\n", "", 0, nil
		case strings.Contains(script, "remote set-url"):
			<-release
		}
		return "", "", 0, nil
	}
	err := runWithin(t, 10*time.Second, func() error {
		return SetupReposPhase(context.Background(), (&scriptedCLI{}).build(), cfg, "myproj", []SessionEntity{{
			Label: "other", GuestPath: "/home/devm/other", NoMirror: true, Repo: &SessionRepoInfo{URL: "https://github.com/me/other.git"},
		}}, nil, exec, "/etc/ssl/certs/devm-ca.crt")
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "repo other")
	var timedOut *GuestScriptTimeoutError
	assert.ErrorAs(t, err, &timedOut)
}

// A guest script that never returns is killed at the host's deadline:
// the tart exec carrying it ends, not only the wait on it.
func TestTartGuestExec_KillsTheScriptAtItsDeadline(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "tart-fake")
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755))
	tr := tart.New()
	tr.Path = binPath
	exec := tartGuestExec(context.Background(), tart.NewGuestExec(tr), "p", 200*time.Millisecond, reconcile.GuestScriptOutputLimit)
	start := time.Now()
	_, _, code, _ := exec("true")
	assert.NotZero(t, code)
	assert.Less(t, time.Since(start), 10*time.Second)
}

// A start's guest script that writes past the output limit fails with
// the limit's error rather than growing the daemon's memory.
func TestTartGuestExec_FailsPastTheOutputLimit(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "tart-fake")
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\nhead -c 100000 /dev/zero\n"), 0o755))
	tr := tart.New()
	tr.Path = binPath
	_, _, code, err := tartGuestExec(context.Background(), tart.NewGuestExec(tr), "p", time.Minute, 1024)("true")
	var over *tart.OutputLimitError
	require.ErrorAs(t, err, &over)
	assert.Equal(t, "stdout", over.Stream)
	assert.Equal(t, -1, code)
}

// A start's guest scripts run as root, the script on stdin.
func TestTartGuestExec_RunsTheScriptAsRootOnStdin(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "tart-fake")
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\necho \"$*\"\ncat\n"), 0o755))
	tr := tart.New()
	tr.Path = binPath
	stdout, _, code, err := tartGuestExec(context.Background(), tart.NewGuestExec(tr), "p", time.Minute, 1024)("echo hi")
	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, "exec -i p sudo -n bash -s\necho hi", stdout)
}

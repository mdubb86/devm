package host

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/gittest"
	"github.com/mdubb86/devm/internal/schema"
)

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }

func TestRepoEntities_PrimaryOnly(t *testing.T) {
	cfg := &schema.Config{
		Repos: map[string]schema.RepoConfig{
			"app": {URL: strPtr("git@github.com:me/app.git"), Primary: boolPtr(true)},
		},
	}
	repos, err := RepoEntities(cfg, "/Users/me/whatever")
	require.NoError(t, err)
	assert.Equal(t, []RepoEntity{{Name: "app", Label: "app", GuestPath: "/home/devm/app", URL: "git@github.com:me/app.git"}}, repos)
}

func TestRepoEntities_PrimaryPlusSecondary(t *testing.T) {
	cfg := &schema.Config{
		Repos: map[string]schema.RepoConfig{
			"app":  {URL: strPtr("git@github.com:me/app.git"), Primary: boolPtr(true)},
			"data": {URL: strPtr("git@github.com:me/data.git"), Secret: "gh"},
		},
	}
	repos, err := RepoEntities(cfg, "/Users/me/whatever")
	require.NoError(t, err)
	assert.Equal(t, []RepoEntity{
		{Name: "app", Label: "app", GuestPath: "/home/devm/app", URL: "git@github.com:me/app.git"},
		{Name: "data", Label: "data", GuestPath: "/home/devm/data", URL: "git@github.com:me/data.git", Secret: "gh"},
	}, repos)
}

// Volumes are not repos: RepoEntities leaves them out.
func TestRepoEntities_VolumesLeftOut(t *testing.T) {
	cfg := &schema.Config{
		Repos: map[string]schema.RepoConfig{
			"app": {URL: strPtr("git@github.com:me/app.git"), Primary: boolPtr(true)},
		},
		Volumes: map[string]schema.Volume{
			"pg-data": {Path: "/var/lib/postgresql/data"},
		},
	}
	repos, err := RepoEntities(cfg, "/Users/me/whatever")
	require.NoError(t, err)
	require.Len(t, repos, 1)
	assert.Equal(t, "app", repos[0].Label)
}

// A URL-nil primary takes its label from the Mac cwd and its URL from
// the origin approved with the config, not the folder's live origin,
// which the guest can rewrite.
func TestRepoEntities_URLNilPrimaryLabelFromMacCwd(t *testing.T) {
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
	repos, err := RepoEntities(cfg, macCwd)
	require.NoError(t, err)
	assert.Equal(t, []RepoEntity{{Name: "app", Label: "sewtrue", GuestPath: "/home/devm/sewtrue", URL: "git@github.com:me/sewtrue.git"}}, repos)
}

func TestRepoEntities_LabelOverrideRespected(t *testing.T) {
	cfg := &schema.Config{
		Repos: map[string]schema.RepoConfig{
			"app": {URL: strPtr("git@github.com:me/app.git"), Label: strPtr("custom-label"), Primary: boolPtr(true)},
		},
	}
	repos, err := RepoEntities(cfg, "/Users/me/whatever")
	require.NoError(t, err)
	require.Len(t, repos, 1)
	assert.Equal(t, "custom-label", repos[0].Label)
	assert.Equal(t, "/home/devm/custom-label", repos[0].GuestPath)
}

func TestAppliedRepos(t *testing.T) {
	applied, err := appliedRepos(nil, t.TempDir())
	require.NoError(t, err)
	assert.Nil(t, applied)

	base := StateSnapshot{Cfg: schema.Config{Repos: map[string]schema.RepoConfig{
		"data": {URL: strPtr("https://github.com/me/data.git")},
		"main": {URL: strPtr("https://github.com/me/main.git"), Primary: boolPtr(true)},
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
		"data": {URL: strPtr("https://github.com/me/data.git")},
		"main": {Secret: "gh"},
	}}}
	applied, err := appliedRepos(&base, macCwd)
	require.NoError(t, err)
	assert.Equal(t, &AppliedRepos{URLs: map[string]string{
		"/home/devm/data": "https://github.com/me/data.git",
	}}, applied)
	assert.True(t, applied.originStale(&RepoEntity{GuestPath: "/home/devm/proj", URL: "https://github.com/me/main.git"}))
	assert.Len(t, base.Cfg.Repos, 2, "the baseline itself is not changed")
}

// A repo already in its volume follows a URL change with a new origin,
// run by the guest's git, and keeps the guest user's own origin when
// the URL did not change; it is never cloned again.
func TestCloneRepoIfEmpty_ExistingRepoOriginFollowsAURLChange(t *testing.T) {
	for _, tc := range []struct {
		name       string
		applied    *AppliedRepos
		wantOrigin string
	}{
		{"url changed", appliedAt("https://github.com/me/old.git"), "https://github.com/me/new.git"},
		{"url unchanged", appliedAt("https://github.com/me/new.git"), "git@github.com:me/fork.git"},
		{"no baseline", nil, "https://github.com/me/new.git"},
		{"not in the baseline", &AppliedRepos{URLs: map[string]string{}}, "https://github.com/me/new.git"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guestRepo := "/home/devm/app"
			// The checkout check compares git's real path with the repo's.
			localRepo, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			// The guest scripts below run git too.
			gittest.Isolate(t)
			gitIn := func(args ...string) string { return gittest.Run(t, localRepo, args...) }
			gitIn("init", "-q")
			gitIn("commit", "-q", "--allow-empty", "-m", "first")
			// The guest user's own choice of remote.
			gitIn("remote", "add", "origin", "git@github.com:me/fork.git")
			clones := useFakeClone(t)

			guestExec := func(script string) (string, string, int, error) {
				if isEmptyCheck(script, guestRepo) {
					return guestRepo + "/.git\n", "", 0, nil
				}
				return runGuestScriptLocally(t, script, guestRepo, localRepo)
			}
			e := &RepoEntity{Label: "app", GuestPath: guestRepo, URL: "https://github.com/me/new.git"}

			require.NoError(t, cloneRepoIfEmpty(context.Background(), guestExec, e, tc.applied, "/etc/ssl/certs/devm-ca.crt"))

			assert.Empty(t, *clones)
			assert.Equal(t, tc.wantOrigin, gitIn("remote", "get-url", "origin"))
		})
	}
}

// runGuestScriptLocally runs a guest script that does its work as the
// devm user (`sudo -u devm`) on this machine instead, as the test user,
// with guestPath read as localPath.
func runGuestScriptLocally(t *testing.T, script, guestPath, localPath string) (string, string, int, error) {
	t.Helper()
	if !strings.Contains(script, "sudo -u devm ") {
		return "", "unexpected script", 1, nil
	}
	body := strings.ReplaceAll(script, "sudo -u devm ", "")
	body = strings.ReplaceAll(body, guestPath, localPath)
	cmd := exec.Command("sh", "-c", body)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if exitErr, isExit := err.(*exec.ExitError); isExit {
		return stdout.String(), stderr.String(), exitErr.ExitCode(), nil
	}
	return stdout.String(), stderr.String(), 0, err
}

// The checkout check, run by real git: the top of a work tree with a
// commit checked out passes; files with no repository, a repository with
// no commit yet (a clone killed before its checkout) and a directory
// inside another work tree are not a checkout.
func TestRequireGuestCheckout_RealGit(t *testing.T) {
	gittest.Isolate(t)
	const guestRepo = "/home/devm/app"
	check := func(t *testing.T, local string) error {
		exec := func(script string) (string, string, int, error) {
			return runGuestScriptLocally(t, script, guestRepo, local)
		}
		return requireGuestCheckout(context.Background(), exec, &RepoEntity{Name: "app", GuestPath: guestRepo})
	}
	newDir := func(t *testing.T) string {
		d, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		return d
	}

	committed := newDir(t)
	gittest.Run(t, committed, "init", "-q")
	gittest.Run(t, committed, "commit", "-q", "--allow-empty", "-m", "first")
	require.NoError(t, check(t, committed))

	plain := newDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(plain, "README"), []byte("x"), 0o644))
	unborn := newDir(t)
	gittest.Run(t, unborn, "init", "-q")
	inside := filepath.Join(committed, "sub")
	require.NoError(t, os.Mkdir(inside, 0o755))
	// A worktree or submodule made on the Mac: its .git file points at
	// a path the guest does not have, so git cannot read it at all.
	elsewhere := newDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(elsewhere, ".git"), []byte("gitdir: /Users/me/main/.git/worktrees/x\n"), 0o644))
	for name, tc := range map[string]struct{ dir, want string }{
		"no repository":  {plain, "/home/devm/app holds files but no .git (a first clone cut short leaves this)"},
		"no commit":      {unborn, "/home/devm/app holds a .git with no commit checked out (a first clone cut short leaves this)"},
		"inside another": {inside, "/home/devm/app holds files but no .git"},
		// git's own words for this differ between git versions.
		"git can't read": {elsewhere, "git cannot read the checkout in /home/devm/app: fatal: "},
	} {
		err := check(t, tc.dir)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), tc.want, name)
	}
}

func appliedAt(url string) *AppliedRepos {
	return &AppliedRepos{URLs: map[string]string{"/home/devm/app": url}}
}

// withGuestScriptTimeout shortens the host's bound on a guest script
// for the test.
func withGuestScriptTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	orig := guestScriptTimeout
	guestScriptTimeout = d
	t.Cleanup(func() { guestScriptTimeout = orig })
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
func TestCloneRepoIfEmpty_HungSetOriginFailsAtTheHostsDeadline(t *testing.T) {
	withGuestScriptTimeout(t, 100*time.Millisecond)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	exec := func(script string) (string, string, int, error) {
		switch {
		case isEmptyCheck(script, "/home/devm/other"):
			return "/home/devm/other/README\n", "", 0, nil
		case isCheckoutCheck(script):
			return "checkout\n", "", 0, nil
		case strings.Contains(script, "remote set-url"):
			<-release
		}
		return "", "", 0, nil
	}
	err := runWithin(t, 10*time.Second, func() error {
		return cloneRepoIfEmpty(context.Background(), exec, &RepoEntity{
			Label: "other", GuestPath: "/home/devm/other", URL: "https://github.com/me/other.git",
		}, nil, "/etc/ssl/certs/devm-ca.crt")
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "repo other")
	var timedOut *GuestScriptTimeoutError
	assert.ErrorAs(t, err, &timedOut)
}

// A guest whose empty check never returns fails at the host's own
// deadline, naming the path.
func TestCloneRepoIfEmpty_HungEmptyCheckFailsAtTheHostsDeadline(t *testing.T) {
	withGuestScriptTimeout(t, 100*time.Millisecond)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	exec := func(string) (string, string, int, error) {
		<-release
		return "", "", 0, nil
	}
	err := runWithin(t, 10*time.Second, func() error {
		return cloneRepoIfEmpty(context.Background(), exec, &RepoEntity{
			Label: "other", GuestPath: "/home/devm/other", URL: "https://github.com/me/other.git",
		}, nil, "/etc/ssl/certs/devm-ca.crt")
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "/home/devm/other")
	var timedOut *GuestScriptTimeoutError
	assert.ErrorAs(t, err, &timedOut)
}

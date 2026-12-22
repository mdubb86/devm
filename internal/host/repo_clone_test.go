package host

import (
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/shellquote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeRunScript captures the script it's asked to run and returns the
// canned stdout/stderr/exitCode/err without touching a real guest.
func fakeRunScript(stdout, stderr string, exitCode int, err error) (exec guestexec.RunScript, captured *string) {
	captured = new(string)
	return func(script string) (string, string, int, error) {
		*captured = script
		return stdout, stderr, exitCode, err
	}, captured
}

func TestCloneRepoInGuest_HappyPath(t *testing.T) {
	exec, captured := fakeRunScript("", "", 0, nil)

	req := CloneRequest{
		URL:             "https://github.com/example/repo.git",
		SecretName:      "gh_token",
		GuestTargetPath: "/home/devm/work/repo",
		GuestCACertPath: "/etc/ssl/certs/devm-iron-proxy-ca.crt",
	}

	err := CloneRepoInGuest(exec, req)
	require.NoError(t, err)

	script := *captured
	assert.Contains(t, script, "sudo -u devm bash -c")
	// Guest egress is transparently routed through iron-proxy by softnet;
	// no HTTP_PROXY/HTTPS_PROXY needed. Iron-proxy MITMs :443 and secret-
	// substitutes the extraheader placeholder on the wire.
	assert.NotContains(t, script, "HTTP_PROXY")
	assert.NotContains(t, script, "HTTPS_PROXY")
	assert.Contains(t, script, "export GIT_SSL_CAINFO=/etc/ssl/certs/devm-iron-proxy-ca.crt")
	assert.Contains(t, script, "git clone")
	assert.Contains(t, script, "http.extraheader=")
	assert.Contains(t, script, "https://github.com/example/repo.git")
	assert.Contains(t, script, "/home/devm/work/repo")

	wantBlob := base64.StdEncoding.EncodeToString([]byte("x-access-token:__DEVM_SECRET_gh_token__"))
	assert.Contains(t, script, "Authorization: Basic "+wantBlob)
}

// TestCloneRepoInGuest_NoSecret_OmitsExtraheader pins the public-repo
// path: when SecretName is empty, the generated script must not carry
// an http.extraheader. Sending a well-formed Basic auth with a bogus
// token makes hosts like github.com reject the clone even for public
// reads, so the extraheader has to be omitted entirely.
func TestCloneRepoInGuest_NoSecret_OmitsExtraheader(t *testing.T) {
	execFn, captured := fakeRunScript("", "", 0, nil)

	req := CloneRequest{
		URL:             "https://github.com/octocat/Hello-World.git",
		SecretName:      "",
		GuestTargetPath: "/home/devm/work/repo",
		GuestCACertPath: "/etc/ssl/certs/devm-iron-proxy-ca.crt",
	}

	err := CloneRepoInGuest(execFn, req)
	require.NoError(t, err)

	script := *captured
	assert.NotContains(t, script, "http.extraheader")
	assert.NotContains(t, script, "Authorization")
	assert.Contains(t, script, "git clone")
	assert.Contains(t, script, "https://github.com/octocat/Hello-World.git")
	assert.Contains(t, script, "/home/devm/work/repo")
}

// runGuestScriptForReal executes the script CloneRepoInGuest built through
// a real bash, with fake `sudo` (drops "-u <user>" and execs the rest) and
// fake `git` (records its argv instead of cloning) on PATH. This proves the
// generated script is not just string-similar to the expected shape but
// actually parses and behaves the way a POSIX shell would when handed to
// `tart exec`.
func runGuestScriptForReal(t *testing.T, script string) (gitArgv []string) {
	t.Helper()
	fakeBinDir := t.TempDir()
	argvFile := filepath.Join(fakeBinDir, "argv.txt")

	require.NoError(t, os.WriteFile(filepath.Join(fakeBinDir, "sudo"), []byte(
		"#!/bin/sh\nif [ \"$1\" = \"-u\" ]; then shift 2; fi\nexec \"$@\"\n"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(fakeBinDir, "git"), []byte(
		"#!/bin/sh\nprintf '%s\\n' \"$@\" > "+argvFile+"\n"), 0o755))

	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+fakeBinDir+":"+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "generated script must be valid, executable shell: %s", out)

	raw, err := os.ReadFile(argvFile)
	require.NoError(t, err, "fake git was never invoked")
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	return lines
}

func TestCloneRepoInGuest_QuotesURLAndPath(t *testing.T) {
	pwnMarker := filepath.Join(t.TempDir(), "pwn")
	execFn, captured := fakeRunScript("", "", 0, nil)

	maliciousURL := "https://foo/$(touch " + pwnMarker + ").git"
	maliciousTarget := "/home/devm/work/repo; touch " + pwnMarker

	req := CloneRequest{
		URL:             maliciousURL,
		SecretName:      "gh_token",
		GuestTargetPath: maliciousTarget,
		GuestCACertPath: "/etc/ssl/certs/devm-iron-proxy-ca.crt",
	}

	err := CloneRepoInGuest(execFn, req)
	require.NoError(t, err)

	script := *captured
	// The literal, unexpanded text must be present in the script...
	assert.Contains(t, script, "$(touch")

	// ...but only as an inert argument: executing the real script for
	// real must not run the embedded command substitution or the
	// semicolon-appended command.
	argv := runGuestScriptForReal(t, script)
	require.Len(t, argv, 6, "clone argv: clone --quiet -c <header> <url> <target>")
	assert.Equal(t, maliciousURL, argv[4], "git must receive the URL literally, unexpanded")
	assert.Equal(t, maliciousTarget, argv[5], "git must receive the target path literally, unexpanded")

	_, statErr := os.Stat(pwnMarker)
	assert.True(t, os.IsNotExist(statErr), "injected command must never execute; marker file must not exist")
}

func TestCloneRepoInGuest_NonZeroExit(t *testing.T) {
	execFn, _ := fakeRunScript("", "fatal: repository not found", 128, nil)

	req := CloneRequest{
		URL:             "https://github.com/example/missing.git",
		SecretName:      "gh_token",
		GuestTargetPath: "/home/devm/work/repo",
		GuestCACertPath: "/etc/ssl/certs/devm-iron-proxy-ca.crt",
	}

	err := CloneRepoInGuest(execFn, req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "git clone")
	assert.Contains(t, err.Error(), "fatal: repository not found")
}

// reposYAML declares a primary repo and a secondary one, both with a
// URL.
const reposYAML = `project:
  name: %s
repos:
  app:
    url: https://example.com/app.git
    primary: true
  lib:
    url: https://example.com/lib.git
`

// useFakeClone records every clone repoClone asks for, in place of
// running one in the guest.
func useFakeClone(t *testing.T) *[]CloneRequest {
	t.Helper()
	var reqs []CloneRequest
	orig := cloneRepoInGuestFn
	cloneRepoInGuestFn = func(_ guestexec.RunScript, req CloneRequest) error {
		reqs = append(reqs, req)
		return nil
	}
	t.Cleanup(func() { cloneRepoInGuestFn = orig })
	return &reqs
}

// isEmptyCheck reports whether script is repoClone's check that path
// is empty.
func isEmptyCheck(script, path string) bool {
	return script == "find "+shellquote.Quote(path)+" -mindepth 1 -maxdepth 1 -print -quit\n"
}

// A repo whose volume is empty is cloned into it.
func TestRepoClone_ClonesEmpty(t *testing.T) {
	clones := useFakeClone(t)
	g := &fakeScriptGuest{answer: func(script string) (string, string, int) {
		if isEmptyCheck(script, "/home/devm/app") || isEmptyCheck(script, "/home/devm/lib") {
			return "", "", 0
		}
		return "", "unexpected script", 1
	}}
	ops, macCwd := volumeOpsForTest(t, "proj-clone", fmt.Sprintf(reposYAML, "proj-clone"), g)

	require.NoError(t, ops.repoClone(t.Context(), "proj-clone", macCwd))

	ca := guestGitCACertPath()
	assert.Equal(t, []CloneRequest{
		{URL: "https://example.com/app.git", GuestTargetPath: "/home/devm/app", GuestCACertPath: ca},
		{URL: "https://example.com/lib.git", GuestTargetPath: "/home/devm/lib", GuestCACertPath: ca},
	}, *clones)
	assert.Equal(t, []string{"root", "root"}, g.users)
}

// A repo whose volume already holds files keeps them: it is never
// cloned again, and its origin is set only when the approved URL is
// not the one the baseline applied.
func TestRepoClone_KeepsNonEmpty_SetsStaleOrigin(t *testing.T) {
	clones := useFakeClone(t)
	g := &fakeScriptGuest{answer: func(script string) (string, string, int) {
		switch {
		case isEmptyCheck(script, "/home/devm/app"):
			return "/home/devm/app/.git\n", "", 0
		case isEmptyCheck(script, "/home/devm/lib"):
			return "/home/devm/lib/README\n", "", 0
		case isCheckoutCheck(script):
			return "checkout\n", "", 0
		case strings.Contains(script, "remote set-url origin"):
			return "", "", 0
		}
		return "", "unexpected script", 1
	}}
	const project = "proj-keep"
	ops, macCwd := volumeOpsForTest(t, project, fmt.Sprintf(reposYAML, project), g)
	// The baseline applied app's URL as it is now and lib's as another.
	applied := parseTestConfig(t, strings.Replace(fmt.Sprintf(reposYAML, project), "lib.git", "old-lib.git", 1))
	require.NoError(t, WriteStateSnapshot(identity.Prod, project, StateSnapshot{Cfg: applied, MacCwd: macCwd}))

	require.NoError(t, ops.repoClone(t.Context(), project, macCwd))

	assert.Empty(t, *clones)
	var originSet []string
	for _, s := range g.scripts {
		if strings.Contains(s, "remote set-url origin") {
			originSet = append(originSet, s)
		}
	}
	require.Len(t, originSet, 1)
	assert.Contains(t, originSet[0], "/home/devm/lib")
	assert.Contains(t, originSet[0], "https://example.com/lib.git")
}

// isCheckoutCheck reports whether script is repoClone's check that a
// repo's non-empty volume holds a checkout.
func isCheckoutCheck(script string) bool {
	return strings.Contains(script, "rev-parse --show-toplevel") && strings.Contains(script, "HEAD^{commit}")
}

// A repo volume that holds files but no checkout with a commit, as a
// first clone killed mid-way leaves it, fails the stage with how to
// start it over: it is not cloned over, its origin is not touched and
// nothing in it is deleted.
func TestRepoClone_PartialCheckoutFailsLoudly(t *testing.T) {
	clones := useFakeClone(t)
	g := &fakeScriptGuest{answer: func(script string) (string, string, int) {
		switch {
		case isEmptyCheck(script, "/home/devm/app"):
			return "/home/devm/app/.git\n", "", 0
		case isCheckoutCheck(script):
			return "partial\n", "", 0
		}
		return "", "unexpected script", 1
	}}
	ops, macCwd := volumeOpsForTest(t, "proj-partial", fmt.Sprintf(reposYAML, "proj-partial"), g)

	err := ops.repoClone(t.Context(), "proj-partial", macCwd)

	require.EqualError(t, err, "repo clone: repo app: /home/devm/app holds a .git with no commit checked out (a first clone cut short leaves this); devm won't clone over it. "+
		"To clone it again, delete its image: remove repos.app from devm.yaml, run `devm approve` and `devm volume rm app`, then put the entry back and run `devm approve` and `devm start`")
	assert.Empty(t, *clones)
	assert.Len(t, g.scripts, 2, "only the two checks ran")
}

// The checkout check runs git as devm against the repo's own path, and
// git refusing to read the checkout is reported in its own words, never
// taken for a cut clone nor met with the delete-image recipe.
func TestRepoClone_CheckoutCheckFailureFails(t *testing.T) {
	useFakeClone(t)
	g := &fakeScriptGuest{answer: func(script string) (string, string, int) {
		switch {
		case isEmptyCheck(script, "/home/devm/app"):
			return "/home/devm/app/x\n", "", 0
		case isCheckoutCheck(script):
			return "", "fatal: detected dubious ownership in repository at '/home/devm/app'\n", 2
		}
		return "", "unexpected script", 1
	}}
	ops, macCwd := volumeOpsForTest(t, "proj-nogit", fmt.Sprintf(reposYAML, "proj-nogit"), g)

	err := ops.repoClone(t.Context(), "proj-nogit", macCwd)

	require.EqualError(t, err, "repo clone: repo app: git cannot read the checkout in /home/devm/app: fatal: detected dubious ownership in repository at '/home/devm/app'; devm changed nothing there")
	require.Len(t, g.scripts, 2)
	assert.Contains(t, g.scripts[1], "sudo -u devm git -C '/home/devm/app' rev-parse --show-toplevel")
	assert.Contains(t, g.scripts[1], `[ "$top" != '/home/devm/app' ]`)
}

// A repo volume the guest cannot list fails the stage rather than
// being taken for empty.
func TestRepoClone_UnreadableVolumeFails(t *testing.T) {
	clones := useFakeClone(t)
	g := &fakeScriptGuest{answer: func(string) (string, string, int) {
		return "", "find: '/home/devm/app': No such file or directory", 1
	}}
	ops, macCwd := volumeOpsForTest(t, "proj-unreadable", fmt.Sprintf(reposYAML, "proj-unreadable"), g)

	err := ops.repoClone(t.Context(), "proj-unreadable", macCwd)

	require.EqualError(t, err, "repo clone: repo app: check whether /home/devm/app is empty: exit 1: find: '/home/devm/app': No such file or directory")
	assert.Empty(t, *clones)
}

// A repo clones into the path its volume mounts at, its label's
// directory: both come from one formula.
func TestRepoClone_TargetIsTheMountPath(t *testing.T) {
	clones := useFakeClone(t)
	imgs := newFakeVolumeImages()
	useFakeVolumeImages(t, imgs)
	g := &fakeScriptGuest{answer: func(string) (string, string, int) { return "", "", 0 }}
	const yaml = "project:\n  name: proj-label\nrepos:\n  app:\n    url: https://example.com/app.git\n    primary: true\n    label: work\n"
	ops, macCwd := volumeOpsForTest(t, "proj-label", yaml, g)

	require.NoError(t, ops.repoClone(t.Context(), "proj-label", macCwd))

	cfg := parseTestConfig(t, yaml)
	disks, err := ensureVolumeDisks(t.Context(), identity.Prod, cfg, macCwd)
	require.NoError(t, err)
	require.NoError(t, recordBootDisks(identity.Prod, "proj-label", disks))
	_, mounts, err := bootVolumeMounts(identity.Prod, cfg, macCwd)
	require.NoError(t, err)
	require.Len(t, *clones, 1)
	assert.Equal(t, "/home/devm/work", mounts[0].GuestPath)
	assert.Equal(t, mounts[0].GuestPath, (*clones)[0].GuestTargetPath)
}

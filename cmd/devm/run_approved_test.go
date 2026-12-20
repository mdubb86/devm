package main

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	runApprovedYAML = "project:\n  name: p\nenv:\n  FOO: approved\n"
	runApprovedSH   = "build() { printf '%s' \"$FOO\" > \"$1\"; }\n"
	runGuestYAML    = "project:\n  name: p\nenv:\n  FOO: guest\n"
	runGuestSH      = "build() { printf '%s' guest > \"$1.guest\"; }\n"
)

// runProjectDir serves a test daemon and writes devm.yaml and devm.sh
// into a fresh project folder, returning it with a marker path outside
// it.
func runProjectDir(t *testing.T, devmYAML, devmSH string) (LocalProject, string) {
	t.Helper()
	project, marker, _ := runProjectDirLocks(t, devmYAML, devmSH)
	return project, marker
}

// runProjectDirLocks is runProjectDir, also returning the test host's
// project locks.
func runProjectDirLocks(t *testing.T, devmYAML, devmSH string) (LocalProject, string, *host.ProjectLocks) {
	t.Helper()
	locks := startResolveDaemon(t).Locks
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"), []byte(devmYAML), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.sh"), []byte(devmSH), 0o644))
	return LocalProject{Name: "p", MacCwd: dir}, filepath.Join(t.TempDir(), "marker"), locks
}

func approveRun(t *testing.T, devmYAML, devmSH string) {
	t.Helper()
	require.NoError(t, approve.NewStore(identity.Prod).Write("p", []byte(devmYAML), nil, []byte(devmSH), nil, nil, "user"))
}

// The approved function runs, with the approved env.
func TestRunProjectFunction_RunsTheApprovedFunction(t *testing.T) {
	project, marker := runProjectDir(t, runApprovedYAML, runApprovedSH)
	approveRun(t, runApprovedYAML, runApprovedSH)

	rc, err := runProjectFunction(t.Context(), identity.Prod, project, "build", []string{marker})

	require.NoError(t, err)
	assert.Equal(t, 0, rc)
	got, err := os.ReadFile(marker)
	require.NoError(t, err)
	assert.Equal(t, "approved", string(got))
}

// A devm.sh the guest rewrote is refused and nothing runs.
func TestRunProjectFunction_DivergedWorkingCopyRunsNothing(t *testing.T) {
	project, marker := runProjectDir(t, runApprovedYAML, runGuestSH)
	approveRun(t, runApprovedYAML, runApprovedSH)

	_, err := runProjectFunction(t.Context(), identity.Prod, project, "build", []string{marker})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "devm approve")
	assert.NoFileExists(t, marker+".guest")
	assert.NoFileExists(t, marker)
}

// A devm.yaml the guest rewrote is refused too: env, PATH and the
// function list come from it.
func TestRunProjectFunction_DivergedDevmYAMLRunsNothing(t *testing.T) {
	project, marker := runProjectDir(t, runGuestYAML, runApprovedSH)
	approveRun(t, runApprovedYAML, runApprovedSH)

	_, err := runProjectFunction(t.Context(), identity.Prod, project, "build", []string{marker})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "devm approve")
	assert.NoFileExists(t, marker)
}

// A project never approved is refused, as `devm start` refuses it.
func TestRunProjectFunction_NeverApprovedRunsNothing(t *testing.T) {
	project, marker := runProjectDir(t, runGuestYAML, runGuestSH)

	_, err := runProjectFunction(t.Context(), identity.Prod, project, "build", []string{marker})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "have not been approved yet")
	assert.NoFileExists(t, marker+".guest")
}

// A function no approved script defines fails with the daemon's text,
// as it is.
func TestRunProjectFunction_UnknownFunction(t *testing.T) {
	project, marker := runProjectDir(t, runApprovedYAML, runApprovedSH)
	approveRun(t, runApprovedYAML, runApprovedSH)

	_, err := runProjectFunction(t.Context(), identity.Prod, project, "deploy", []string{marker})

	require.EqualError(t, err, `function "deploy" not found; available: build`)
}

// What runs is the bytes the check approved: the guest rewriting the
// working copy after the check changes nothing.
func TestRunApprovedFunction_RewriteAfterTheCheckChangesNothing(t *testing.T) {
	project, marker := runProjectDir(t, runApprovedYAML, runApprovedSH)
	approveRun(t, runApprovedYAML, runApprovedSH)
	dir := t.TempDir()
	run, err := client.New(identity.Prod).RunFunction(t.Context(), &hostv1.RunFunctionRequest{
		Project: project.Name, Function: "build", MacCwd: project.MacCwd,
	}, func(string) { t.Error("waited on a free project") })
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(project.MacCwd, "devm.yaml"), []byte(runGuestYAML), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(project.MacCwd, "devm.sh"), []byte(runGuestSH), 0o644))
	rc, err := runApprovedFunction(run, dir, []string{marker})

	require.NoError(t, err)
	assert.Equal(t, 0, rc)
	got, err := os.ReadFile(marker)
	require.NoError(t, err)
	assert.Equal(t, "approved", string(got))
	assert.NoFileExists(t, marker+".guest")
}

// A failing function's exit code comes back, and the approved copies
// written for the run are removed.
func TestRunProjectFunction_ReturnsTheExitCodeAndCleansUp(t *testing.T) {
	sh := "build() { printf '%s' \"$(dirname \"${BASH_SOURCE[0]}\")\" > \"$1\"; return 7; }\n"
	project, marker := runProjectDir(t, runApprovedYAML, sh)
	approveRun(t, runApprovedYAML, sh)

	rc, err := runProjectFunction(t.Context(), identity.Prod, project, "build", []string{marker})

	require.NoError(t, err)
	assert.Equal(t, 7, rc)
	sourcedFrom, err := os.ReadFile(marker)
	require.NoError(t, err)
	assert.NotEqual(t, project.MacCwd, string(sourcedFrom), "devm.sh is sourced from the approved copy, not the working copy")
	assert.NoDirExists(t, string(sourcedFrom))
}

// The approved env is exported by the script, after bash has started:
// a variable that changes how bash starts (BASH_ENV) does not take
// effect, and the function still sees it and the CLI's own env.
func TestRunProjectFunction_ApprovedEnvIsExportedByTheScript(t *testing.T) {
	bashEnv := filepath.Join(t.TempDir(), "bash_env")
	ran := filepath.Join(t.TempDir(), "bash_env_ran")
	require.NoError(t, os.WriteFile(bashEnv, []byte("touch "+ran+"\n"), 0o644))
	yaml := "project:\n  name: p\nenv:\n  BASH_ENV: " + bashEnv + "\n  FOO: approved\n"
	sh := "build() { printf '%s %s %s' \"$FOO\" \"$BASH_ENV\" \"$DEVM_RUN_TEST_KEEP\" > \"$1\"; }\n"
	t.Setenv("DEVM_RUN_TEST_KEEP", "kept")
	project, marker := runProjectDir(t, yaml, sh)
	approveRun(t, yaml, sh)

	rc, err := runProjectFunction(t.Context(), identity.Prod, project, "build", []string{marker})

	require.NoError(t, err)
	assert.Equal(t, 0, rc)
	got, err := os.ReadFile(marker)
	require.NoError(t, err)
	assert.Equal(t, "approved "+bashEnv+" kept", string(got))
	assert.NoFileExists(t, ran, "BASH_ENV from the approved env ran as bash started")
}

// An approved env key that is not a variable name never reaches an
// export line: the config is refused before the function runs.
func TestRunProjectFunction_InvalidEnvKeyFails(t *testing.T) {
	yaml := "project:\n  name: p\nenv:\n  NOT-A-NAME: x\n"
	project, marker := runProjectDir(t, yaml, runApprovedSH)
	approveRun(t, yaml, runApprovedSH)

	_, err := runProjectFunction(t.Context(), identity.Prod, project, "build", []string{marker})

	require.Error(t, err)
	assert.Contains(t, err.Error(), `env: "NOT-A-NAME" is not a valid variable name`)
	assert.NoFileExists(t, marker)
}

// A script name that is not a plain file name is refused: it would
// write outside the run's directory.
func TestRunApprovedFunction_RefusesAPathAsAScriptName(t *testing.T) {
	for _, name := range []string{"../devm.sh", "a/devm.sh", "..", ".", ""} {
		dir := t.TempDir()
		_, err := runApprovedFunction(&hostv1.RunFunctionResponse{
			Script: []byte("true\n"),
			Files:  []*hostv1.ApprovedFile{{Name: name, Content: []byte("x")}},
		}, filepath.Join(dir, "run"), nil)
		require.Error(t, err, "%q", name)
		assert.Contains(t, err.Error(), "not a plain file name")
		assert.NoFileExists(t, filepath.Join(dir, "devm.sh"))
	}
}

// signalWriter records what is written and signals the first write once
// it is in the buffer, so a reader woken by wrote sees it.
type signalWriter struct {
	syncBuffer
	once  sync.Once
	wrote chan struct{}
}

func (w *signalWriter) Write(p []byte) (int, error) {
	n, err := w.syncBuffer.Write(p)
	w.once.Do(func() { close(w.wrote) })
	return n, err
}

// captureWaiting sends the waiting line to a signalWriter for the test.
func captureWaiting(t *testing.T) *signalWriter {
	t.Helper()
	out := &signalWriter{wrote: make(chan struct{})}
	orig := waitingOut
	waitingOut = out
	t.Cleanup(func() { waitingOut = orig })
	return out
}

// awaitWaiting waits for the waiting line, failing t (after unlock) when
// none comes.
func awaitWaiting(t *testing.T, out *signalWriter, unlock func()) {
	t.Helper()
	select {
	case <-out.wrote:
	case <-time.After(10 * time.Second):
		unlock()
		t.Fatal("no waiting line while the project lock was held")
	}
}

// A run while another command on the project holds its lock says what
// it is waiting for, then runs once the lock is free.
func TestRunProjectFunction_SaysWhatItIsWaitingFor(t *testing.T) {
	project, marker, locks := runProjectDirLocks(t, runApprovedYAML, runApprovedSH)
	approveRun(t, runApprovedYAML, runApprovedSH)
	out := captureWaiting(t)
	unlock := locks.Lock("p")

	done := make(chan error, 1)
	go func() {
		_, err := runProjectFunction(context.Background(), identity.Prod, project, "build", []string{marker})
		done <- err
	}()
	awaitWaiting(t, out, unlock)
	assert.Equal(t, "waiting: p is busy: another devm command on p is running\n", out.String())
	assert.NoFileExists(t, marker, "nothing runs while waiting")
	unlock()
	require.NoError(t, <-done)
	assert.FileExists(t, marker)
}

// A refusal that comes after the wait is shown as it would be without
// one.
func TestRunProjectFunction_RefusalAfterWaiting(t *testing.T) {
	project, marker, locks := runProjectDirLocks(t, runApprovedYAML, runGuestSH)
	approveRun(t, runApprovedYAML, runApprovedSH)
	out := captureWaiting(t)
	unlock := locks.Lock("p")

	done := make(chan error, 1)
	go func() {
		_, err := runProjectFunction(context.Background(), identity.Prod, project, "build", []string{marker})
		done <- err
	}()
	awaitWaiting(t, out, unlock)
	unlock()
	err := <-done
	var refusal *client.HostRefusal
	require.ErrorAs(t, err, &refusal)
	assert.Equal(t, approveRefusalText, refusal.Text)
}

// `devm run` needs the daemon, which holds the approval: with none
// listening it fails saying so.
func TestRunProjectFunction_DaemonDown(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sapi-run-down-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)

	_, err = runProjectFunction(t.Context(), identity.Prod, LocalProject{Name: "p", MacCwd: t.TempDir()}, "build", nil)
	var down *client.DaemonDownError
	require.ErrorAs(t, err, &down)
}

// approveRefusalText is what a command is told when the config files
// differ from the approval, two lines, as the daemon words it.
const approveRefusalText = "devm.yaml (or devm.me.yaml, devm.sh, devm.me.sh, or the folder's git origin) has changed since it was last approved.\n" +
	"Run `devm approve` in this terminal to review and approve the change."

package main

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// runTeardownCmd runs `devm teardown` with args.
func runTeardownCmd(t *testing.T, args ...string) error {
	t.Helper()
	t.Cleanup(func() {
		teardownSkipSnapshot = false
		teardownYes = false
	})
	teardownSkipSnapshot, teardownYes = false, false
	teardownCmd.SetContext(context.Background())
	require.NoError(t, teardownCmd.ParseFlags(args))
	return teardownCmd.RunE(teardownCmd, nil)
}

func TestTeardownCmd_SkipSnapshotFlag(t *testing.T) {
	projectDir(t, map[string]string{"devm.yaml": "project:\n  name: p\n"})
	call := captureRunStop(t)

	require.NoError(t, runTeardownCmd(t, "--yes", "--skip-snapshot"))

	require.True(t, call.called)
	assert.Equal(t, &hostv1.StopProjectRequest{Project: "p", Destroy: true, DropRoutes: true, SkipSnapshot: true}, call.req)
	assert.Equal(t, stopCommand{name: "teardown"}, call.cmd)
}

func TestTeardownCmd_SkipSnapshotDefaultsFalse(t *testing.T) {
	projectDir(t, map[string]string{"devm.yaml": "project:\n  name: p\n"})
	call := captureRunStop(t)

	require.NoError(t, runTeardownCmd(t, "--yes"))

	require.True(t, call.called)
	assert.Equal(t, &hostv1.StopProjectRequest{Project: "p", Destroy: true, DropRoutes: true}, call.req, "a teardown deletes the disk, drops the routes and takes its snapshots")
}

func TestTeardownCmd_InvalidConfigTearsDownTheProject(t *testing.T) {
	for label, body := range invalidConfigs {
		t.Run(label, func(t *testing.T) {
			projectDir(t, map[string]string{"devm.yaml": body})
			call := captureRunStop(t)

			require.NoError(t, runTeardownCmd(t, "--yes"))

			require.True(t, call.called, "teardown must reach the daemon despite the invalid config")
			assert.Equal(t, "drifted", call.req.GetProject())
		})
	}
}

// The teardown asks the daemon's preview before its prompt: a teardown
// the host would refuse (its on_teardown snapshot needs the stopped VM
// running) is refused before the user is asked, and nothing is done.
// Stdin is not a terminal, so reaching the prompt fails with "pass
// --yes" instead; with --skip-snapshot the preview has nothing to
// refuse and the prompt is reached.
func TestTeardown_ConfirmUsesPreview(t *testing.T) {
	_, ops := projectDir(t, map[string]string{"devm.yaml": "project:\n  name: p\n"})
	ops.Running = false
	writeAppliedSnapshots(t, "p")
	call := captureRunStop(t)

	err := runTeardownCmd(t)
	require.Error(t, err)
	assert.Equal(t, "the sandbox is stopped, so the pg snapshot can't be taken; run `devm start` first, or pass --skip-snapshot", err.Error())

	err = runTeardownCmd(t, "--skip-snapshot")
	require.Error(t, err)
	assert.Equal(t, "stdin is not a terminal; pass --yes to run non-interactively", err.Error())

	assert.False(t, call.called)
	assert.Empty(t, ops.Calls())
}

const teardownRefusalChildEnv = "DEVM_TEST_TEARDOWN_REFUSAL_CHILD"

// A refused teardown prints the host's refusal once, verbatim, with no
// prefix, and exits 1.
func TestTeardown_RefusalExits1Verbatim(t *testing.T) {
	if os.Getenv(teardownRefusalChildEnv) == "1" {
		_, ops := projectDir(t, map[string]string{"devm.yaml": "project:\n  name: p\n"})
		ops.Running = false
		writeAppliedSnapshots(t, "p")
		os.Args = []string{"devm", "teardown", "--yes"}
		main()
		t.Fatal("teardown returned instead of exiting")
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestTeardown_RefusalExits1Verbatim$")
	cmd.Env = append(os.Environ(), teardownRefusalChildEnv+"=1")
	stdout, err := cmd.Output()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "child must exit non-zero; stdout:\n%s", stdout)
	assert.Equal(t, 1, exitErr.ExitCode(), "stderr:\n%s", exitErr.Stderr)
	// The test's daemon runs in the child too; its log lines are not the
	// command's output.
	var shown []string
	for _, line := range strings.Split(strings.TrimSuffix(string(exitErr.Stderr), "\n"), "\n") {
		if !daemonLogLine.MatchString(line) {
			shown = append(shown, line)
		}
	}
	assert.Equal(t, []string{"the sandbox is stopped, so the pg snapshot can't be taken; run `devm start` first, or pass --skip-snapshot"}, shown)
	assert.Empty(t, stdout)
}

// daemonLogLine matches a line the log package writes.
var daemonLogLine = regexp.MustCompile(`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} `)

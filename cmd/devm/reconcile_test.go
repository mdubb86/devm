package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
)

var (
	restartReason  = hostv1.RecreateReason_RECREATE_REASON_RESTART
	teardownReason = hostv1.RecreateReason_RECREATE_REASON_TEARDOWN
)

// recreateResult is what the daemon reports for a running VM whose
// change only the recreate reason applies.
func recreateResult(reason hostv1.RecreateReason) *hostv1.ReconcileProjectResponse {
	return &hostv1.ReconcileProjectResponse{
		SandboxState:     hostv1.SandboxState_SANDBOX_STATE_RUNNING,
		RecreateRequired: []*hostv1.ReconcileChange{{Kind: "memory_change", Summary: "~ memory"}},
		RecreateReason:   reason.Enum(),
	}
}

// stubReconcile makes the reconcile command, run in a project dir with
// a daemon whose stops run through the returned ops, see res, and
// records whether a start ran. The stop runs as the command runs it
// unless the test stubs runStopFn too.
func stubReconcile(t *testing.T, res *hostv1.ReconcileProjectResponse) (ops *host.StopOpsForTest, started *bool) {
	t.Helper()
	return stubReconcileIn(t, "project:\n  name: p\n", res)
}

// stubReconcileIn is stubReconcile in a project whose devm.yaml is
// devmYAML.
func stubReconcileIn(t *testing.T, devmYAML string, res *hostv1.ReconcileProjectResponse) (ops *host.StopOpsForTest, started *bool) {
	t.Helper()
	_, ops = projectDir(t, map[string]string{"devm.yaml": devmYAML})
	origReconcile := runReconcileFn
	origStart := runStartFn
	t.Cleanup(func() {
		runReconcileFn = origReconcile
		runStartFn = origStart
		reconcileYes = false
		reconcileSkipSnapshot = false
		reconcileJSON = false
	})
	reconcileYes, reconcileSkipSnapshot, reconcileJSON = false, false, false
	runReconcileFn = func(_ context.Context, _ identity.Config, project LocalProject) (*hostv1.ReconcileProjectResponse, error) {
		if project.Name != "p" {
			return nil, fmt.Errorf("reconcile of %q, want p", project.Name)
		}
		return res, nil
	}
	started = new(bool)
	runStartFn = func(context.Context, identity.Config, LocalProject, io.Writer, <-chan os.Signal) (int, error) {
		*started = true
		return 0, nil
	}
	reconcileCmd.SetContext(context.Background())
	return ops, started
}

func TestReconcileCmd_SkipSnapshot_PropagatesToTheStop(t *testing.T) {
	_, started := stubReconcile(t, recreateResult(restartReason))
	call := captureRunStop(t)

	require.NoError(t, reconcileCmd.ParseFlags([]string{"--yes", "--skip-snapshot"}))
	require.NoError(t, reconcileCmd.RunE(reconcileCmd, nil))

	require.True(t, call.called)
	assert.Equal(t, &hostv1.StopProjectRequest{Project: "p", SkipSnapshot: true}, call.req, "a restart keeps the disk and the routes")
	assert.Equal(t, stopCommand{name: "reconcile", failurePrefix: "recreate (restart): "}, call.cmd)
	assert.True(t, *started, "recreate path must start the project after a successful stop")
}

func TestReconcileCmd_SkipSnapshotDefaultsFalse(t *testing.T) {
	_, started := stubReconcile(t, recreateResult(teardownReason))
	call := captureRunStop(t)

	require.NoError(t, reconcileCmd.ParseFlags([]string{"--yes"}))
	require.NoError(t, reconcileCmd.RunE(reconcileCmd, nil))

	require.True(t, call.called)
	assert.Equal(t, &hostv1.StopProjectRequest{Project: "p", Destroy: true}, call.req, "a recreate deletes the disk, keeps the routes and takes its snapshots")
	assert.True(t, *started)
}

// The recreate's stop and teardown run in the host, through the daemon,
// as `devm stop` and `devm teardown` do, keeping the project's routes;
// the start follows.
func TestReconcileRecreate_UsesHostStop(t *testing.T) {
	for reason, want := range map[hostv1.RecreateReason][]string{
		restartReason:  {"lock", "snapshot:pg:on_stop", "stopVM(destroy=false)", "unlock"},
		teardownReason: {"lock", "snapshot:pg:on_teardown", "step:stopping the vm"},
	} {
		t.Run(reason.String(), func(t *testing.T) {
			ops, started := stubReconcile(t, recreateResult(reason))
			writeAppliedSnapshots(t, "p")

			require.NoError(t, reconcileCmd.ParseFlags([]string{"--yes"}))
			out := captureStderr(t, func() {
				require.NoError(t, reconcileCmd.RunE(reconcileCmd, nil))
			})

			assert.Contains(t, out, "[devm] taking lifecycle snapshots\n")

			calls := ops.Calls()
			require.GreaterOrEqual(t, len(calls), len(want), calls)
			assert.Equal(t, want, calls[:len(want)])
			assert.NotContains(t, calls, "removeRoutes")
			assert.True(t, *started)
		})
	}
}

// A recreate that fails says it was the recreate, and that `devm
// reconcile`, the command the user ran, finishes it.
func TestReconcileRecreate_FailureNamesTheRecreate(t *testing.T) {
	ops, started := stubReconcile(t, recreateResult(teardownReason))
	ops.StepErr = map[string]error{"removing the baseline": errors.New("disk full")}

	require.NoError(t, reconcileCmd.ParseFlags([]string{"--yes", "--skip-snapshot"}))
	var err error
	captureStderr(t, func() { err = reconcileCmd.RunE(reconcileCmd, nil) })

	require.Error(t, err)
	assert.Equal(t, "recreate (teardown): disk full\nrun `devm reconcile` again to finish", err.Error())
	assert.False(t, *started)
}

// An applied config the host cannot read refuses the recreate before
// the prompt, and its text points at no other command.
func TestReconcileRecreate_UnreadableAppliedConfigRefuses(t *testing.T) {
	ops, started := stubReconcile(t, recreateResult(teardownReason))
	require.NoError(t, os.MkdirAll(filepath.Join(host.StateDir(identity.Prod), "p.json"), 0o700))

	require.NoError(t, reconcileCmd.ParseFlags(nil))
	err := reconcileCmd.RunE(reconcileCmd, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot read the config applied to p")
	assert.True(t, strings.HasSuffix(err.Error(), "; pass --skip-snapshot to go on without them"), err.Error())
	assert.NotContains(t, err.Error(), "devm teardown")
	assert.Empty(t, ops.Calls())
	assert.False(t, *started)
}

// failedStopChildEnv marks the re-executed test binary that runs
// TestReconcileCmd_FailedStopExitsWithStopRC's reconcile, which ends
// in os.Exit and so cannot run in the parent test process.
const failedStopChildEnv = "DEVM_TEST_RECONCILE_FAILED_STOP_CHILD"

// coldStartMarker is printed by the child's start stub; its presence in
// the child's output means the cold start was reached.
const coldStartMarker = "reconcile-test: cold start reached"

// TestReconcileCmd_FailedStopExitsWithStopRC pins that a recreate whose
// stop exits non-zero exits with that code and never reaches the cold
// start. The stub returns 3 so the test proves the code is passed
// through rather than a generic 1.
func TestReconcileCmd_FailedStopExitsWithStopRC(t *testing.T) {
	if os.Getenv(failedStopChildEnv) == "1" {
		runFailedStopReconcileChild(t)
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestReconcileCmd_FailedStopExitsWithStopRC$")
	cmd.Env = append(os.Environ(), failedStopChildEnv+"=1")
	out, err := cmd.CombinedOutput()

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "child must exit non-zero; output:\n%s", out)
	assert.Equal(t, 3, exitErr.ExitCode(), "reconcile must exit with the stop's rc; output:\n%s", out)
	assert.NotContains(t, string(out), coldStartMarker, "a failed stop must not be followed by a cold start")
}

func runFailedStopReconcileChild(t *testing.T) {
	stubReconcile(t, recreateResult(teardownReason))
	runStopFn = func(context.Context, identity.Config, stopCommand, *hostv1.StopProjectRequest, io.Writer, <-chan os.Signal) (int, error) {
		return 3, nil
	}
	runStartFn = func(context.Context, identity.Config, LocalProject, io.Writer, <-chan os.Signal) (int, error) {
		fmt.Println(coldStartMarker)
		return 0, nil
	}

	require.NoError(t, reconcileCmd.ParseFlags([]string{"--yes"}))
	err := reconcileCmd.RunE(reconcileCmd, nil)
	t.Fatalf("reconcile returned instead of exiting: err=%v", err)
}

func TestPlanRecreate(t *testing.T) {
	got, err := planRecreate(restartReason)
	require.NoError(t, err)
	assert.Equal(t, recreatePlan{flavor: "restart", prompt: "restart required — proceed?"}, got)

	got, err = planRecreate(teardownReason)
	require.NoError(t, err)
	assert.Equal(t, recreatePlan{flavor: "teardown", destroy: true, prompt: "recreate required — proceed?"}, got)

	_, err = planRecreate(hostv1.RecreateReason_RECREATE_REASON_UNSPECIFIED)
	require.Error(t, err)
}

func TestReconcileYesFlagHelp_NamesRestartAndRecreate(t *testing.T) {
	f := reconcileCmd.Flags().Lookup("yes")
	require.NotNil(t, f)
	assert.Equal(t, "Skip the restart/recreate confirmation prompt", f.Usage)
}

// A stopped VM with only pending changes exits cleanly: no prompt, no
// stop, no start.
func TestReconcileCmd_StoppedVMPendingOnly_ExitsCleanly(t *testing.T) {
	ops, started := stubReconcile(t, &hostv1.ReconcileProjectResponse{
		SandboxState: hostv1.SandboxState_SANDBOX_STATE_STOPPED,
		Pending:      []*hostv1.ReconcileChange{{Kind: "memory_change", Summary: "~ memory"}},
	})
	call := captureRunStop(t)
	ops.Running = false
	require.NoError(t, reconcileCmd.ParseFlags(nil))
	require.NoError(t, reconcileCmd.RunE(reconcileCmd, nil))
	assert.False(t, call.called, "no stop")
	assert.Empty(t, ops.Calls(), "no stop")
	assert.False(t, *started, "no start")
}

// A stopped VM that still has its disk keeps the recreate for a
// teardown change: --yes deletes the VM and starts a fresh one.
func TestReconcileCmd_StoppedVMTeardownChange_RecreatesWithYes(t *testing.T) {
	ops, started := stubReconcile(t, &hostv1.ReconcileProjectResponse{
		SandboxState:     hostv1.SandboxState_SANDBOX_STATE_STOPPED,
		RecreateRequired: []*hostv1.ReconcileChange{{Kind: "docker_enabled_change", Summary: "~ docker"}},
		RecreateReason:   teardownReason.Enum(),
	})
	ops.Running = false
	call := captureRunStop(t)
	require.NoError(t, reconcileCmd.ParseFlags([]string{"--yes"}))
	require.NoError(t, reconcileCmd.RunE(reconcileCmd, nil))
	require.True(t, call.called)
	assert.True(t, call.req.GetDestroy())
	assert.True(t, *started)
}

// A stopped VM's recreate would first take its on_teardown snapshots,
// which need a running guest: reconcile refuses before the prompt, and
// stops and deletes nothing.
func TestReconcileCmd_StoppedVMWithTeardownSnapshot_RefusesBeforePrompt(t *testing.T) {
	ops, started := stubReconcile(t, &hostv1.ReconcileProjectResponse{
		SandboxState:     hostv1.SandboxState_SANDBOX_STATE_STOPPED,
		RecreateRequired: []*hostv1.ReconcileChange{{Kind: "docker_enabled_change", Summary: "~ docker"}},
		RecreateReason:   teardownReason.Enum(),
	})
	ops.Running = false
	writeAppliedSnapshots(t, "p")
	call := captureRunStop(t)

	// Without --yes on a stdin that is not a terminal, reaching the
	// prompt would fail with "pass --yes" instead.
	require.NoError(t, reconcileCmd.ParseFlags(nil))
	err := reconcileCmd.RunE(reconcileCmd, nil)

	require.Error(t, err)
	assert.Equal(t, "the sandbox is stopped, so the pg snapshot can't be taken; run `devm start` first, or pass --skip-snapshot", err.Error())
	assert.False(t, call.called)
	assert.Empty(t, ops.Calls())
	assert.False(t, *started)
}

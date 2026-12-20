package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/schema"
)

// stopCall records one runStopFn call.
type stopCall struct {
	called bool
	cmd    stopCommand
	req    *hostv1.StopProjectRequest
}

// captureRunStop swaps runStopFn for a recorder that succeeds.
func captureRunStop(t *testing.T) *stopCall {
	t.Helper()
	orig := runStopFn
	t.Cleanup(func() { runStopFn = orig })
	c := &stopCall{}
	runStopFn = func(_ context.Context, _ identity.Config, cmd stopCommand, req *hostv1.StopProjectRequest, _ io.Writer, _ <-chan os.Signal) (int, error) {
		c.called, c.cmd, c.req = true, cmd, req
		return 0, nil
	}
	return c
}

// projectDir writes files into a fresh project dir and cds into it so
// the command's real project discovery runs, with a daemon that
// resolves the project and runs its stops through the returned ops.
func projectDir(t *testing.T, files map[string]string) (string, *host.StopOpsForTest) {
	t.Helper()
	ops := startResolveDaemon(t)
	dir := t.TempDir()
	for f, body := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, f), []byte(body), 0o644))
	}
	t.Chdir(dir)
	return dir, ops
}

// runStopCmd runs `devm stop` with args.
func runStopCmd(t *testing.T, args ...string) error {
	t.Helper()
	t.Cleanup(func() { stopSkipSnapshot = false })
	stopSkipSnapshot = false
	stopCmd.SetContext(context.Background())
	require.NoError(t, stopCmd.ParseFlags(args))
	return stopCmd.RunE(stopCmd, nil)
}

func TestStopCmd_SkipSnapshotFlag(t *testing.T) {
	projectDir(t, map[string]string{"devm.yaml": "project:\n  name: p\n"})
	call := captureRunStop(t)

	require.NoError(t, runStopCmd(t, "--skip-snapshot"))

	require.True(t, call.called)
	assert.Equal(t, &hostv1.StopProjectRequest{Project: "p", SkipSnapshot: true}, call.req)
	assert.Equal(t, stopCommand{name: "stop"}, call.cmd)
}

func TestStopCmd_SkipSnapshotDefaultsFalse(t *testing.T) {
	projectDir(t, map[string]string{"devm.yaml": "project:\n  name: p\n"})
	call := captureRunStop(t)

	require.NoError(t, runStopCmd(t))

	require.True(t, call.called)
	assert.Equal(t, &hostv1.StopProjectRequest{Project: "p"}, call.req, "a stop keeps its disk and its routes, and takes its snapshots")
}

// invalidConfigs are devm.yaml bodies config.Load rejects but whose
// project name is still readable: a field the schema dropped, and a
// value that no longer decodes into its field's type.
var invalidConfigs = map[string]string{
	"removed field": "project:\n  name: drifted\ninstall:\n  - echo hi\n",
	"type mismatch": "project:\n  name: drifted\ndocker: true\n",
}

func TestStopCmd_InvalidConfigStopsTheProject(t *testing.T) {
	for label, body := range invalidConfigs {
		t.Run(label, func(t *testing.T) {
			projectDir(t, map[string]string{
				"devm.yaml":    body,
				"devm.me.yaml": "project:\n  name: drifted-mine\n",
			})
			call := captureRunStop(t)

			require.NoError(t, runStopCmd(t))

			require.True(t, call.called, "stop must reach the daemon stop despite the invalid config")
			assert.Equal(t, "drifted-mine", call.req.GetProject(), "stop must act on the name start would have used")
		})
	}
}

// TestStopCmd_UnparseableYAMLFails pins the boundary: when devm.yaml is
// not YAML at all there is no project name to act on, so stop fails
// naming the file instead of guessing a VM.
func TestStopCmd_UnparseableYAMLFails(t *testing.T) {
	projectDir(t, map[string]string{"devm.yaml": "project: :\n  name: [\n"})
	call := captureRunStop(t)

	err := runStopCmd(t)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "devm.yaml")
	assert.False(t, call.called)
}

// TestStopCmd_UnreadableAppliedConfigRefuses pins that a stop that
// cannot tell which snapshots are applied refuses unless the operator
// passes --skip-snapshot.
func TestStopCmd_UnreadableAppliedConfigRefuses(t *testing.T) {
	projectDir(t, map[string]string{"devm.yaml": "project:\n  name: ok\n"})
	// A directory where the baseline file belongs cannot be read.
	require.NoError(t, os.MkdirAll(filepath.Join(host.StateDir(identity.Prod), "ok.json"), 0o700))
	call := captureRunStop(t)

	err := runStopCmd(t)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot read the config applied to ok")
	assert.Contains(t, err.Error(), "; pass --skip-snapshot to go on without them")
	assert.False(t, call.called)

	require.NoError(t, runStopCmd(t, "--skip-snapshot"))
	assert.True(t, call.called)
}

// writeAppliedSnapshots records, as project's provisioned baseline, a
// config declaring a pg snapshot taken on stop and on teardown.
func writeAppliedSnapshots(t *testing.T, project string) {
	t.Helper()
	on := true
	require.NoError(t, host.WriteStateSnapshot(identity.Prod, project, host.StateSnapshot{Cfg: schema.Config{
		Project: schema.Project{Name: project},
		Snapshots: schema.OrderedMap[schema.Snapshot]{
			Entries: map[string]schema.Snapshot{"pg": {OnStop: &on, OnTeardown: &on}},
			Order:   []string{"pg"},
		},
	}}))
}

// TestFolderCommands_RefuseANameTheFolderDoesNotBelongTo pins that a
// project.name the guest wrote into devm.yaml cannot redirect `devm
// stop`, `devm teardown` or `devm shell`/`devm start` to another of the
// user's projects: the folder's binding is checked before anything acts
// on a VM.
func TestFolderCommands_RefuseANameTheFolderDoesNotBelongTo(t *testing.T) {
	dir, ops := projectDir(t, map[string]string{"devm.yaml": "project:\n  name: other\n"})
	err := host.BindFolder(identity.Prod, "real", dir, func(err error) { t.Errorf("folder check skipped: %v", err) })
	require.NoError(t, err)
	call := captureRunStop(t)
	t.Cleanup(func() { teardownYes = false })
	teardownYes = true

	for name, run := range map[string]func() error{
		"stop":     func() error { stopCmd.SetContext(context.Background()); return stopCmd.RunE(stopCmd, nil) },
		"teardown": func() error { teardownCmd.SetContext(context.Background()); return teardownCmd.RunE(teardownCmd, nil) },
		"shell":    func() error { shellCmd.SetContext(context.Background()); return shellCmd.RunE(shellCmd, nil) },
		"start":    func() error { startCmd.SetContext(context.Background()); return startCmd.RunE(startCmd, nil) },
	} {
		err := run()
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "belongs to project real", name)
	}
	assert.False(t, call.called, "nothing may act on a VM")
	assert.Empty(t, ops.Calls(), "nothing may act on a VM")
}

// stopCommandFor is the command that runs req: `devm teardown` for a
// teardown, `devm stop` otherwise.
func stopCommandFor(req *hostv1.StopProjectRequest) stopCommand {
	return stopCommand{name: stopVerb(req)}
}

// runStopAsync runs runStop on req in the background against the test
// daemon, returning its outcome on the channel.
func runStopAsync(out io.Writer, req *hostv1.StopProjectRequest, sig <-chan os.Signal) <-chan startOutcome {
	done := make(chan startOutcome, 1)
	go func() {
		code, err := runStop(context.Background(), identity.Prod, stopCommandFor(req), req, out, sig)
		done <- startOutcome{code, err}
	}()
	return done
}

// A stop's steps, lines and warnings show as they arrive, and a
// stop that succeeds exits 0.
func TestStop_RendersHostEvents(t *testing.T) {
	ops := startResolveDaemon(t)
	writeAppliedSnapshots(t, "p")
	var out syncBuffer

	code, err := runStop(context.Background(), identity.Prod, stopCommandFor(&hostv1.StopProjectRequest{Project: "p"}), &hostv1.StopProjectRequest{Project: "p"}, &out, nil)

	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, "[devm] taking lifecycle snapshots\n[devm] stopping the vm\nStopped VM p. Disk preserved.\n", out.String())
	assert.Equal(t, []string{"lock", "snapshot:pg:on_stop", "stopVM(destroy=false)", "unlock"}, ops.Calls())
}

// A teardown's steps run in the host, the routes dropped first.
func TestStop_TeardownRendersSteps(t *testing.T) {
	ops := startResolveDaemon(t)
	var out syncBuffer

	code, err := runStop(context.Background(), identity.Prod, stopCommandFor(&hostv1.StopProjectRequest{Project: "p", Destroy: true, DropRoutes: true, SkipSnapshot: true}), &hostv1.StopProjectRequest{Project: "p", Destroy: true, DropRoutes: true, SkipSnapshot: true}, &out, nil)

	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, "[devm] removing routes\n"+
		"[devm] stopping the vm\n[devm] terminating sync sessions\n[devm] deleting the vm\n[devm] removing the baseline\n"+
		"[devm] removing the last start\n[devm] releasing the folder\n[devm] removing ssh keys\n[devm] removing leftover files\n",
		out.String())
	assert.Equal(t, "removeRoutes", ops.Calls()[1])
}

// A failed stop exits 1 with the host's error, and says how to finish
// it; the failed step is marked.
func TestStop_FailedSaysHowToFinish(t *testing.T) {
	ops := startResolveDaemon(t)
	ops.StepErr = map[string]error{"removing the baseline": errors.New("disk full")}
	var out syncBuffer

	code, err := runStop(context.Background(), identity.Prod, stopCommandFor(&hostv1.StopProjectRequest{Project: "p", Destroy: true, SkipSnapshot: true}), &hostv1.StopProjectRequest{Project: "p", Destroy: true, SkipSnapshot: true}, &out, nil)

	assert.Equal(t, 1, code)
	require.Error(t, err)
	assert.Equal(t, "disk full\nrun `devm teardown` again to finish", err.Error())
	assert.True(t, strings.HasSuffix(out.String(), "[devm] removing the baseline\n[devm] FAILED\n"), out.String())
}

// A refusal the stop meets is its error, verbatim, exit 1.
func TestStop_RefusalIsTheErrorVerbatim(t *testing.T) {
	ops := startResolveDaemon(t)
	ops.Running = false
	writeAppliedSnapshots(t, "p")
	var out syncBuffer

	code, err := runStop(context.Background(), identity.Prod, stopCommandFor(&hostv1.StopProjectRequest{Project: "p"}), &hostv1.StopProjectRequest{Project: "p"}, &out, nil)

	assert.Equal(t, 1, code)
	require.Error(t, err)
	assert.Equal(t, "the sandbox is stopped, so the pg snapshot can't be taken; run `devm start` first, or pass --skip-snapshot", err.Error())
	assert.Empty(t, out.String())
	assert.Equal(t, []string{"lock", "unlock"}, ops.Calls())
}

// blockStep makes ops's step label wait for release, closing entered
// when it starts.
func blockStep(ops *host.StopOpsForTest, label string) (entered, release chan struct{}) {
	entered, release = make(chan struct{}), make(chan struct{})
	ops.OnStep = func(l string) {
		if l == label {
			close(entered)
			<-release
		}
	}
	return entered, release
}

// The first Ctrl-C asks the host to stop after the step it is on, and
// the teardown ends INTERRUPTED, saying what ran and how to finish it.
func TestStop_FirstCtrlCInterruptsAfterTheStep(t *testing.T) {
	ops := startResolveDaemon(t)
	entered, release := blockStep(ops, "terminating sync sessions")
	out := newShownWriter("[devm] terminating sync sessions\n")
	sig := make(chan os.Signal, 2)
	done := runStopAsync(out, &hostv1.StopProjectRequest{Project: "p", Destroy: true, SkipSnapshot: true}, sig)

	waitClosed(t, entered, "the second step")
	waitClosed(t, out.shown, "the second step on show")
	answered := make(chan struct{})
	afterCancelAnswer = func() { close(answered) }
	t.Cleanup(func() { afterCancelAnswer = func() {} })
	sig <- os.Interrupt
	waitClosed(t, answered, "the cancel's answer")
	close(release)

	o := waitOutcome(t, done)
	require.NoError(t, o.err)
	assert.Equal(t, 130, o.code)
	assert.Equal(t, "[devm] stopping the vm\n[devm] terminating sync sessions\n"+
		"stopping the teardown of p after the step it is on (Ctrl-C again to stop waiting)\n"+
		"the teardown of p stopped after: stopping the vm, terminating sync sessions\n"+
		"run `devm teardown` again to finish\n", out.String())
	assert.NotContains(t, ops.Calls(), "step:deleting the vm")
}

// The second Ctrl-C stops waiting and says the host goes on; the
// teardown still stops at the next step.
func TestStop_FirstCtrlCCancels_SecondStopsWaiting(t *testing.T) {
	ops := startResolveDaemon(t)
	entered, release := blockStep(ops, "terminating sync sessions")
	unlocked := make(chan struct{})
	ops.OnUnlock = func() { close(unlocked) }
	out := newShownWriter("[devm] terminating sync sessions\n")
	sig := make(chan os.Signal, 2)
	done := runStopAsync(out, &hostv1.StopProjectRequest{Project: "p", Destroy: true, SkipSnapshot: true}, sig)

	waitClosed(t, entered, "the second step")
	waitClosed(t, out.shown, "the second step on show")
	answered := make(chan struct{})
	afterCancelAnswer = func() { close(answered) }
	t.Cleanup(func() { afterCancelAnswer = func() {} })
	sig <- os.Interrupt
	waitClosed(t, answered, "the cancel's answer")
	sig <- os.Interrupt

	o := waitOutcome(t, done)
	require.NoError(t, o.err)
	assert.Equal(t, 130, o.code)
	assert.Equal(t, "[devm] stopping the vm\n[devm] terminating sync sessions\n"+
		"stopping the teardown of p after the step it is on (Ctrl-C again to stop waiting)\n"+
		"stopped waiting; the host is still finishing teardown of p; `devm status` shows its state\n", out.String())

	close(release)
	waitClosed(t, unlocked, "the host to end the teardown")
	assert.NotContains(t, ops.Calls(), "step:deleting the vm", "the cancel reached the host")
}

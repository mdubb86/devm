package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/wire"
)

// interruptedStart records a start of startTestProject that was running
// when the daemon died, mid-provisioning with its applying record
// written.
func interruptedStart(t *testing.T, f *startFixture, stage *string) wire.LastStart {
	t.Helper()
	ls := wire.LastStart{State: "running", Stage: stage, StartedAt: time.Now().Add(-time.Minute).UTC().Truncate(time.Second)}
	require.NoError(t, WriteLastStart(f.ident, startTestProject, ls))
	require.NoError(t, WriteApplyingConfig(f.ident, startTestProject, f.ops.cfg))
	return ls
}

func assertRecovered(t *testing.T, f *startFixture, was wire.LastStart) {
	t.Helper()
	ls, err := ReadLastStart(f.ident, startTestProject)
	require.NoError(t, err)
	require.NotNil(t, ls)
	assert.Equal(t, "failed", ls.State)
	assert.Equal(t, was.Stage, ls.Stage)
	require.NotNil(t, ls.Error)
	assert.Equal(t, "daemon restarted", *ls.Error)
	assert.True(t, was.StartedAt.Equal(ls.StartedAt))
	require.NotNil(t, ls.FinishedAt)

	applying, err := ReadApplyingConfig(f.ident, startTestProject)
	require.NoError(t, err)
	assert.Nil(t, applying, "the applying record is cleared")
}

func TestRecoverWithBaselineKeepsDisk(t *testing.T) {
	f := newStartFixture(t)
	f.writeBaseline(t)
	stage := "provisioning"
	was := interruptedStart(t, f, &stage)

	recovered, err := recoverInterruptedStarts(context.Background(), f.runner)
	require.NoError(t, err)
	assert.Equal(t, []string{startTestProject}, recovered)

	assert.Equal(t, []string{"endProvisioning", "flushProject(teardown)", "stopVM(destroy=false)"}, f.log.list())
	assertRecovered(t, f, was)
	baseline, err := ReadStateSnapshot(f.ident, startTestProject)
	require.NoError(t, err)
	assert.NotNil(t, baseline, "the baseline is kept with the disk")
}

func TestRecoverWithoutBaselineTearsDown(t *testing.T) {
	f := newStartFixture(t)
	was := interruptedStart(t, f, nil)

	recovered, err := recoverInterruptedStarts(context.Background(), f.runner)
	require.NoError(t, err)
	assert.Equal(t, []string{startTestProject}, recovered)

	assert.Equal(t, []string{"endProvisioning", "flushProject(teardown)", "stopVM(destroy=true)", "terminateSessions", "deleteVM"}, f.log.list())
	assertRecovered(t, f, was)
}

// A project whose cleanup failed may still have its VM running on its
// IP: it is not reported as cleaned up, so boot still re-binds its
// listeners. Its start is recorded as failed all the same.
func TestRecoverDoesNotReportAFailedCleanup(t *testing.T) {
	f := newStartFixture(t)
	errs := captureDaemonErrors(t)
	f.writeBaseline(t)
	f.ops.stopErr = errors.New("supervisor stop failed")
	stage := "provisioning"
	was := interruptedStart(t, f, &stage)

	recovered, err := recoverInterruptedStarts(context.Background(), f.runner)
	require.NoError(t, err)
	assert.Empty(t, recovered)
	assertRecovered(t, f, was)
	assert.Contains(t, errs.String(), "start recovery: proj: cleanup incomplete")
}

func TestRecoverIgnoresFinishedRecords(t *testing.T) {
	f := newStartFixture(t)
	finished := time.Now().UTC().Truncate(time.Second)
	records := map[string]wire.LastStart{}
	for _, state := range []string{"succeeded", "failed", "cancelled"} {
		ls := wire.LastStart{State: state, StartedAt: finished.Add(-time.Minute), FinishedAt: &finished}
		records["proj-"+state] = ls
		require.NoError(t, WriteLastStart(f.ident, "proj-"+state, ls))
	}
	// A project folder with no last-start record, and a file beside the
	// project folders.
	require.NoError(t, os.MkdirAll(filepath.Join(f.ident.RuntimeDir(), "proj-never"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(f.ident.RuntimeDir(), "stray.json"), []byte("{}"), 0o644))

	recovered, err := recoverInterruptedStarts(context.Background(), f.runner)
	require.NoError(t, err)
	assert.Empty(t, recovered)

	assert.Empty(t, f.log.list())
	for project, want := range records {
		got, err := ReadLastStart(f.ident, project)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, want.State, got.State, project)
		assert.Nil(t, got.Error, project)
	}
}

// A fresh install has no runtime dir and no project dirs yet: there is
// nothing to recover, and nothing is logged as a failure.
func TestRecoverOnFreshInstallIsQuiet(t *testing.T) {
	f := newStartFixture(t)
	errs := captureDaemonErrors(t)
	require.NoError(t, os.RemoveAll(f.ident.RuntimeDir()))

	recovered, err := recoverInterruptedStarts(context.Background(), f.runner)
	require.NoError(t, err)
	assert.Empty(t, recovered)
	assert.Empty(t, f.log.list())
	assert.Empty(t, errs.String())
}

// Boot re-binds the listeners of every adopted project except one whose
// interrupted start recovery just cleaned up: its IP is released, and
// listening on it again would let another project's start take an IP
// still in use.
func TestRecoveredProjectsAreNotRebound(t *testing.T) {
	assert.Equal(t, []string{"a", "c"}, projectsToRebind([]string{"a", "b", "c"}, []string{"b"}))
	assert.Equal(t, []string{"a", "b"}, projectsToRebind([]string{"a", "b"}, nil))
	assert.Empty(t, projectsToRebind([]string{"a"}, []string{"a"}))
}

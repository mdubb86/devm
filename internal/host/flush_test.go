package host

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/guesthost"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/mutagen/mutagentest"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func flushProjectSessions() []mutagen.SyncSession {
	return []mutagen.SyncSession{
		mutagentest.Labelled("myproj", "app", mutagen.SyncSession{ID: "s1", Name: "devm-myproj-app", Status: "watching", BetaHost: guesthost.For("myproj")}),
		mutagentest.Labelled("myproj", "data", mutagen.SyncSession{ID: "s2", Name: "devm-myproj-data", Status: "watching", Paused: true, BetaHost: guesthost.For("myproj")}),
	}
}

// fakeTartListing is a tart whose `list` reports project running or not.
func fakeTartListing(t *testing.T, project string, running bool) *tart.Tart {
	t.Helper()
	state := "stopped"
	if running {
		state = "running"
	}
	bin := filepath.Join(t.TempDir(), "tart-fake")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\necho '[{\"Name\":\""+project+"\",\"State\":\""+state+"\"}]'\n"), 0o755))
	tr := tart.New()
	tr.Path = bin
	return tr
}

// flushProjectOps returns ProjectOps whose flushes go through sc, with
// tr as its tart, and its project locks.
func flushProjectOps(t *testing.T, sc *scriptedCLI, tr *tart.Tart) (*ProjectOps, *ProjectLocks) {
	t.Helper()
	orig := flushCLIFn
	t.Cleanup(func() { flushCLIFn = orig })
	flushCLIFn = func(identity.Config) (*mutagen.CLI, error) { return sc.build(), nil }
	locks := NewProjectLocks()
	return NewProjectOps(identity.Prod, nil, tr, 0, locks, nil, nil, nil, nil), locks
}

func TestFlushProject_InitialSyncFlushesEveryUnpausedSession(t *testing.T) {
	sc := &scriptedCLI{listSessions: flushProjectSessions()}
	ops, _ := flushProjectOps(t, sc, nil)
	require.NoError(t, ops.flushProject(context.Background(), "myproj", FlushForInitialSync))
	assert.Equal(t, []string{"s1"}, sc.flushCalls)
}

func TestFlushProject_InitialSyncFailureFails(t *testing.T) {
	sc := &scriptedCLI{listSessions: flushProjectSessions(), flushErrs: map[string]string{"s1": "boom"}}
	ops, _ := flushProjectOps(t, sc, nil)
	err := ops.flushProject(context.Background(), "myproj", FlushForInitialSync)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom")
}

func TestFlushProject_BeforeTeardownAsksTart(t *testing.T) {
	sc := &scriptedCLI{listSessions: flushProjectSessions()}
	ops, _ := flushProjectOps(t, sc, fakeTartListing(t, "myproj", true))
	require.NoError(t, ops.flushProject(context.Background(), "myproj", FlushBeforeTeardownPurpose))
	assert.Equal(t, []string{"s1"}, sc.flushCalls)

	sc = &scriptedCLI{listSessions: flushProjectSessions()}
	ops, _ = flushProjectOps(t, sc, fakeTartListing(t, "myproj", false))
	require.NoError(t, ops.flushProject(context.Background(), "myproj", FlushBeforeTeardownPurpose))
	assert.Empty(t, sc.flushCalls, "a VM that is not running has no guest to flush with")
}

func TestFlushProject_UnknownPurposeIsRefused(t *testing.T) {
	sc := &scriptedCLI{listSessions: flushProjectSessions()}
	ops, _ := flushProjectOps(t, sc, nil)
	err := ops.flushProject(context.Background(), "myproj", "whatever")
	var bad *BadRequestError
	require.ErrorAs(t, err, &bad)
	assert.Empty(t, sc.flushCalls)
}

func TestFlushProject_WaitsForTheProjectLock(t *testing.T) {
	sc := &scriptedCLI{listSessions: flushProjectSessions()}
	ops, locks := flushProjectOps(t, sc, nil)
	unlock := locks.Lock("myproj")
	done := make(chan error, 1)
	go func() { done <- ops.flushProject(context.Background(), "myproj", FlushForInitialSync) }()
	select {
	case err := <-done:
		t.Fatalf("the flush ran while another request held the project lock (err=%v)", err)
	case <-time.After(300 * time.Millisecond):
	}
	sc.mu.Lock()
	assert.Empty(t, sc.flushCalls, "no flush while the lock is held")
	sc.mu.Unlock()
	unlock()
	require.NoError(t, <-done)
	assert.Equal(t, []string{"s1"}, sc.flushCalls)
}

// When tart cannot be asked, a failed start's flush before its teardown
// is tried anyway, and tart's failure is logged.
func TestFlushProject_BeforeTeardownFlushesWhenTartFails(t *testing.T) {
	errs := captureDaemonErrors(t)
	bin := filepath.Join(t.TempDir(), "tart-fake")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\necho boom >&2\nexit 1\n"), 0o755))
	tr := tart.New()
	tr.Path = bin
	sc := &scriptedCLI{listSessions: flushProjectSessions()}
	ops, _ := flushProjectOps(t, sc, tr)
	require.NoError(t, ops.flushProject(context.Background(), "myproj", FlushBeforeTeardownPurpose))
	assert.Equal(t, []string{"s1"}, sc.flushCalls)
	assert.Contains(t, errs.String(), "start myproj: tart list")
}

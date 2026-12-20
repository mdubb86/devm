package host

import (
	"archive/tar"
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeExecStdinTart returns a *tart.Tart that drains stdin and exits 0
// on `exec -i` (the transport used to pipe the bundle in).
func fakeExecStdinTart(t *testing.T) *tart.Tart {
	t.Helper()
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{DrainStdin: true})
	return tr
}

// appliedTestCfg is a baseline config for project name as a start
// records it: with the bytes it was parsed from.
func appliedTestCfg(name string) schema.Config {
	return schema.Config{Project: schema.Project{Name: name}, Files: schema.ConfigFiles{DevmYAML: []byte("project:\n  name: " + name + "\n")}}
}

func TestRefreshGuestBundle_UpdatesStateSnapshotFingerprint(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})

	// Seed a stored snapshot with an older fingerprint.
	require.NoError(t, WriteStateSnapshot(cfg, "proj", StateSnapshot{
		Cfg:               appliedTestCfg("proj"),
		MacCwd:            t.TempDir(),
		BundleFingerprint: "old-fp",
	}))

	tr := fakeExecStdinTart(t)
	summary, err := RefreshGuestBundle(context.Background(), cfg, cache, tr, "proj")
	require.NoError(t, err)

	assert.Equal(t, "proj", summary.ProjectID)
	assert.Equal(t, "old-fp", summary.OldFingerprint)
	assert.Equal(t, "new-fp", summary.NewFingerprint)

	// Snapshot was persisted with the new fingerprint.
	stored, err := ReadStateSnapshot(cfg, "proj")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "new-fp", stored.BundleFingerprint)
}

func TestRefreshGuestBundle_MissingSnapshotReturns412ish(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})

	tr := fakeExecStdinTart(t)
	_, err := RefreshGuestBundle(context.Background(), cfg, cache, tr, "no-such-proj")
	require.Error(t, err, "no snapshot → error (VM was never provisioned; cold-start writes the initial snapshot)")
}

func TestRefreshGuestBundle_MissingSnapshotErrorSatisfiesSentinel(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	tr := fakeExecStdinTart(t)

	_, err := RefreshGuestBundle(context.Background(), cfg, cache, tr, "nonexistent")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrNoStateSnapshot),
		"missing-snapshot error must satisfy errors.Is(ErrNoStateSnapshot) so callers can dispatch precisely")
}

func TestRefreshGuestBundle_TartPipeFailureDoesNotStampFingerprint(t *testing.T) {
	// A tart binary that exits 1 on exec must NOT leave the
	// snapshot's BundleFingerprint updated — otherwise a later
	// reconcile would think refresh succeeded and skip it.
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})

	require.NoError(t, WriteStateSnapshot(cfg, "proj", StateSnapshot{
		Cfg:               appliedTestCfg("proj"),
		MacCwd:            t.TempDir(),
		BundleFingerprint: "old-fp",
	}))

	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{Exit: 1})

	_, err := RefreshGuestBundle(context.Background(), cfg, cache, tr, "proj")
	require.Error(t, err, "tart failure must surface as an error")

	stored, err := ReadStateSnapshot(cfg, "proj")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "old-fp", stored.BundleFingerprint, "failed refresh must NOT stamp new fingerprint")
}

func TestRefreshBundleHandler_HappyPathReturns200WithSummary(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})

	require.NoError(t, WriteStateSnapshot(cfg, "proj", StateSnapshot{
		Cfg:               appliedTestCfg("proj"),
		MacCwd:            t.TempDir(),
		BundleFingerprint: "old-fp",
	}))
	tr := fakeExecStdinTart(t)

	h := handleRefreshBundleForProject(cfg, cache, tr, NewProjectLocks(), &StartStopRegistry{}, "proj")
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/refresh-bundle", nil)
	h.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Contains(t, rr.Body.String(), "bundle refreshed")
	assert.Contains(t, rr.Body.String(), "old-fp")
	assert.Contains(t, rr.Body.String(), "new-fp")
}

func TestRefreshBundleHandler_MethodNotPostReturns405(t *testing.T) {
	h := handleRefreshBundleForProject(identity.Prod, NewStateCache(), &tart.Tart{}, NewProjectLocks(), &StartStopRegistry{}, "proj")
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/refresh-bundle", nil)
	h.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusMethodNotAllowed, rr.Code)
}

func TestRefreshBundleHandler_MissingSnapshotReturns412(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	tr := fakeExecStdinTart(t)

	h := handleRefreshBundleForProject(cfg, cache, tr, NewProjectLocks(), &StartStopRegistry{}, "no-such-proj")
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/refresh-bundle", nil)
	h.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusPreconditionFailed, rr.Code)
	assert.Contains(t, rr.Body.String(), "VM must be started")
}

// The guest triggers /refresh-bundle and the handler holds the project
// lock while the guest runs install.sh, so a guest that never returns
// is killed at the host's deadline and the lock is released.
func TestRefreshBundleHandler_HungGuestEndsAtTheHostDeadline(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	require.NoError(t, WriteStateSnapshot(cfg, "proj", StateSnapshot{
		Cfg:               appliedTestCfg("proj"),
		MacCwd:            t.TempDir(),
		BundleFingerprint: "old-fp",
	}))
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{Hang: true})
	prev := guestRefreshTimeout
	guestRefreshTimeout = 2 * time.Second
	t.Cleanup(func() { guestRefreshTimeout = prev })
	logged := captureDaemonErrors(t)

	locks := NewProjectLocks()
	h := handleRefreshBundleForProject(cfg, cache, tr, locks, &StartStopRegistry{}, "proj")
	rr := httptest.NewRecorder()
	// The request's own context never ends: the guest keeps the
	// connection open.
	start := time.Now()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/refresh-bundle", nil))

	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), context.DeadlineExceeded.Error())
	assert.Less(t, time.Since(start), 30*time.Second)
	unlock, ok := locks.TryLock("proj")
	require.True(t, ok, "the project lock is released")
	unlock()
	stored, err := ReadStateSnapshot(cfg, "proj")
	require.NoError(t, err)
	assert.Equal(t, "old-fp", stored.BundleFingerprint)
	assert.Contains(t, logged.String(), "refresh-bundle", "the daemon logs the failure, not only the guest's response")
	assert.Contains(t, logged.String(), context.DeadlineExceeded.Error())
}

// A guest that hangs up mid-refresh ended it itself: the daemon notes
// it, and logs no error.
func TestRefreshBundleHandler_GuestHangupIsNotAnError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	require.NoError(t, WriteStateSnapshot(cfg, "proj", StateSnapshot{
		Cfg:               appliedTestCfg("proj"),
		MacCwd:            t.TempDir(),
		BundleFingerprint: "old-fp",
	}))
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{Hang: true})
	errs := captureDaemonErrors(t)
	logged := captureLog(t)

	ctx, hangUp := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, hangUp)
	h := handleRefreshBundleForProject(cfg, cache, tr, NewProjectLocks(), &StartStopRegistry{}, "proj")
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/refresh-bundle", nil).WithContext(ctx))

	assert.Empty(t, errs.String())
	assert.Contains(t, logged.String(), "the guest hung up")
	stored, err := ReadStateSnapshot(cfg, "proj")
	require.NoError(t, err)
	assert.Equal(t, "old-fp", stored.BundleFingerprint)
}

// A refresh the guest asks for never waits for the project lock: with
// it held (a devm command, or another guest refresh) the guest is told
// to retry, so no number of guest requests can queue ahead of the user.
func TestRefreshBundle_RefusedWhileLockHeld(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	require.NoError(t, WriteStateSnapshot(identity.Prod, "proj", StateSnapshot{
		Cfg:               appliedTestCfg("proj"),
		MacCwd:            t.TempDir(),
		BundleFingerprint: "old-fp",
	}))
	logPath := filepath.Join(t.TempDir(), "tart-log")
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{LogPath: logPath, DrainStdin: true})
	locks := NewProjectLocks()
	unlock := locks.Lock("proj")
	defer unlock()

	rr := httptest.NewRecorder()
	require.NoError(t, runWithin(t, 5*time.Second, func() error {
		handleRefreshBundleForProject(identity.Prod, cache, tr, locks, &StartStopRegistry{}, "proj").ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/refresh-bundle", nil))
		return nil
	}))
	assert.Equal(t, http.StatusConflict, rr.Code)
	assert.Contains(t, rr.Body.String(), "busy")
	_, statErr := os.Stat(logPath)
	assert.True(t, os.IsNotExist(statErr), "nothing is piped into the guest")
}

// Every devm command is one host call holding the project lock for its
// duration, so between two commands, with the lock free and no start
// running, the guest's refresh goes ahead.
func TestRefreshBundle_AllowedBetweenCommands(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	require.NoError(t, WriteStateSnapshot(identity.Prod, "proj", StateSnapshot{Cfg: appliedTestCfg("proj"), MacCwd: t.TempDir(), BundleFingerprint: "old-fp"}))
	tr, piped := capturingTart(t)
	locks := NewProjectLocks()
	refresh := handleRefreshBundleForProject(identity.Prod, cache, tr, locks, &StartStopRegistry{}, "proj")
	guestRefresh := func() *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		refresh.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/refresh-bundle", nil))
		return rr
	}

	unlock := locks.Lock("proj")
	assert.Equal(t, http.StatusConflict, guestRefresh().Code, "refused during the command")
	unlock()

	rr := guestRefresh()
	assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.FileExists(t, piped, "the bundle was piped into the guest")
	stored, err := ReadStateSnapshot(identity.Prod, "proj")
	require.NoError(t, err)
	assert.Equal(t, "new-fp", stored.BundleFingerprint)
}

// The guest's refusal says whether a start is running or one was
// interrupted, and what to do about the second.
func TestRefreshBundleHandler_NamesAnInterruptedStart(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	require.NoError(t, WriteStateSnapshot(identity.Prod, "proj", StateSnapshot{Cfg: appliedTestCfg("proj"), MacCwd: t.TempDir(), BundleFingerprint: "old-fp"}))
	require.NoError(t, WriteApplyingConfig(identity.Prod, "proj", appliedTestCfg("proj")))
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{DrainStdin: true})
	starts := &StartStopRegistry{}
	h := handleRefreshBundleForProject(identity.Prod, cache, tr, NewProjectLocks(), starts, "proj")

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/refresh-bundle", nil))
	assert.Equal(t, http.StatusConflict, rr.Code)
	assert.Contains(t, rr.Body.String(), "was interrupted")
	assert.Contains(t, rr.Body.String(), "devm start")

	err := starts.beginStart("proj", func() {}, noRecord)
	require.NoError(t, err)
	defer starts.endStart("proj")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/refresh-bundle", nil))
	assert.Equal(t, http.StatusConflict, rr.Code)
	assert.Contains(t, rr.Body.String(), "is running")
}

// templateBaseline records project "proj" as applied with one template,
// whose applied rendering is applied, and returns the project folder.
func templateBaseline(t *testing.T, applied map[string]string) string {
	t.Helper()
	macCwd := t.TempDir()
	require.NoError(t, WriteStateSnapshot(identity.Prod, "proj", StateSnapshot{
		Cfg: schema.Config{
			Project: schema.Project{Name: "proj"},
			Files:   appliedTestCfg("proj").Files,
			Services: schema.OrderedMapOf(map[string]schema.Service{
				"web": {Port: 80, Templates: []schema.Template{{Source: "app.conf.tmpl", Output: "/etc/app.conf"}}},
			}),
		},
		TemplateContents:  applied,
		MacCwd:            macCwd,
		BundleFingerprint: "old-fp",
	}))
	return macCwd
}

// capturingTart is a tart stand-in that saves what is piped to it.
func capturingTart(t *testing.T) (*tart.Tart, string) {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "stdin")
	bin := filepath.Join(dir, "tart")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\ncat > "+out+"\n"), 0o755))
	tr := tart.New()
	tr.Path = bin
	return tr, out
}

// The refresh ships the template installers as they were applied
// (the baseline's TemplateContents), never a render of the project
// folder as it is now: a source edited or removed since the last
// reconcile changes nothing, as for every other part of the bundle.
func TestRefreshGuestBundle_ShipsTheAppliedTemplateRendering(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	macCwd := templateBaseline(t, map[string]string{"00-web-app.conf.sh": "APPLIED-RENDER"})
	// Edited since the last reconcile; and in the second run, removed.
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "app.conf.tmpl"), []byte("UNAPPLIED-EDIT\n"), 0o644))

	for _, removed := range []bool{false, true} {
		if removed {
			require.NoError(t, os.Remove(filepath.Join(macCwd, "app.conf.tmpl")))
		}
		tr, piped := capturingTart(t)
		_, err := RefreshGuestBundle(context.Background(), identity.Prod, cache, tr, "proj")
		require.NoError(t, err, "source removed: %v", removed)
		entries := tarEntries(t, piped)
		assert.Equal(t, "APPLIED-RENDER", entries["templates/00-web-app.conf.sh"])
		for name, body := range entries {
			assert.NotContains(t, body, "UNAPPLIED-EDIT", "%s carries the unapplied edit", name)
		}
	}
}

// A baseline whose recorded renderings do not cover its templates
// cannot be refreshed from applied bytes, so the refresh refuses.
func TestRefreshGuestBundle_RefusesABaselineWithoutItsTemplateRenderings(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	templateBaseline(t, nil)

	_, err := RefreshGuestBundle(context.Background(), identity.Prod, cache, fakeExecStdinTart(t), "proj")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "devm reconcile")
}

// tarEntries reads the tar at path into name -> body.
func tarEntries(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	out := map[string]string{}
	r := tar.NewReader(f)
	for {
		h, err := r.Next()
		if err == io.EOF {
			return out
		}
		require.NoError(t, err)
		body, err := io.ReadAll(r)
		require.NoError(t, err)
		out[h.Name] = string(body)
	}
}

// A baseline that does not name its project folder cannot render the
// bundle (templates and the commands manifest depend on it), so the
// refresh refuses rather than render against the daemon's own folder.
func TestRefreshGuestBundle_RefusesABaselineWithoutItsFolder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	require.NoError(t, WriteStateSnapshot(cfg, "proj", StateSnapshot{
		Cfg:               appliedTestCfg("proj"),
		BundleFingerprint: "old-fp",
	}))

	_, err := RefreshGuestBundle(context.Background(), cfg, cache, fakeExecStdinTart(t), "proj")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "devm reconcile")
}

// A baseline recorded before it held its config files would ship a
// bundle without devm.sh, and install.sh would delete the guest's copy,
// which every snapshot hook sources. The refresh refuses it, and pipes
// nothing; a reconcile records the files.
func TestRefreshGuestBundle_RefusesABaselineWithoutItsFiles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := identity.Prod
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	require.NoError(t, WriteStateSnapshot(cfg, "proj", StateSnapshot{
		Cfg:               schema.Config{Project: schema.Project{Name: "proj"}},
		MacCwd:            t.TempDir(),
		BundleFingerprint: "old-fp",
	}))
	logPath := filepath.Join(t.TempDir(), "tart-log")
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{LogPath: logPath, DrainStdin: true})

	_, err := RefreshGuestBundle(context.Background(), cfg, cache, tr, "proj")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "devm reconcile")
	_, statErr := os.Stat(logPath)
	assert.True(t, os.IsNotExist(statErr), "nothing is piped into the guest")
}

// While a start provisions the project (its config-being-applied record
// exists), a guest refresh is refused: the start writes a new baseline
// the refresh must not race.
func TestRefreshBundleHandler_RefusedWhileAStartIsInProgress(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	require.NoError(t, WriteStateSnapshot(identity.Prod, "proj", StateSnapshot{Cfg: appliedTestCfg("proj"), MacCwd: t.TempDir(), BundleFingerprint: "old-fp"}))
	require.NoError(t, WriteApplyingConfig(identity.Prod, "proj", appliedTestCfg("proj")))
	logPath := filepath.Join(t.TempDir(), "tart-log")
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{LogPath: logPath, DrainStdin: true})

	rr := httptest.NewRecorder()
	handleRefreshBundleForProject(identity.Prod, cache, tr, NewProjectLocks(), &StartStopRegistry{}, "proj").ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/refresh-bundle", nil))
	assert.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "start")
	_, statErr := os.Stat(logPath)
	assert.True(t, os.IsNotExist(statErr), "nothing is piped into the guest")
}

// A start runs in the daemon whether or not its CLI is still there:
// the refresh is refused for as long as the start is registered, before
// it has written its config-being-applied record too.
func TestRefreshBundleHandler_RefusedWhileAStartIsRegistered(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	require.NoError(t, WriteStateSnapshot(identity.Prod, "proj", StateSnapshot{Cfg: appliedTestCfg("proj"), MacCwd: t.TempDir(), BundleFingerprint: "old-fp"}))
	logPath := filepath.Join(t.TempDir(), "tart-log")
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{LogPath: logPath, DrainStdin: true})
	starts := &StartStopRegistry{}
	err := starts.beginStart("proj", func() {}, noRecord)
	require.NoError(t, err)

	rr := httptest.NewRecorder()
	handleRefreshBundleForProject(identity.Prod, cache, tr, NewProjectLocks(), starts, "proj").ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/refresh-bundle", nil))
	assert.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	assert.Equal(t, "refresh-bundle: a devm start of proj is running; try again once it finishes\n", rr.Body.String())
	_, statErr := os.Stat(logPath)
	assert.True(t, os.IsNotExist(statErr), "nothing is piped into the guest")
}

// A baseline written while a refresh pipes (a start's, which holds no
// lock across its steps) is not overwritten by the refresh's
// fingerprint update of the baseline it read.
func TestRefreshGuestBundle_DoesNotOverwriteABaselineWrittenDuringIt(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "new-fp"})
	old := appliedTestCfg("proj")
	require.NoError(t, WriteStateSnapshot(identity.Prod, "proj", StateSnapshot{Cfg: old, MacCwd: t.TempDir(), BundleFingerprint: "old-fp"}))
	startedPath, started := openTestFIFO(t, "started")
	releasePath, release := openTestFIFO(t, "release")
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{EnvKey: "HOME", EnvPath: startedPath, DrainStdin: true, WaitPath: releasePath})

	done := make(chan error, 1)
	go func() {
		_, err := RefreshGuestBundle(context.Background(), identity.Prod, cache, tr, "proj")
		done <- err
	}()
	_, err := bufio.NewReader(started).ReadString('\n')
	require.NoError(t, err)
	newCfg := appliedTestCfg("proj")
	newCfg.Files.DevmSH = []byte("x() { :; }\n")
	newer := StateSnapshot{Cfg: newCfg, MacCwd: t.TempDir(), BundleFingerprint: "start-fp"}
	require.NoError(t, WriteStateSnapshot(identity.Prod, "proj", newer))
	_, err = release.WriteString("go\n")
	require.NoError(t, err)

	require.Error(t, <-done, "the refresh reports that it did not record its fingerprint")
	got, err := ReadStateSnapshot(identity.Prod, "proj")
	require.NoError(t, err)
	assert.Equal(t, "start-fp", got.BundleFingerprint)
	assert.Equal(t, newCfg.Files.DevmSH, got.Cfg.Files.DevmSH, "the start's baseline stands")
}

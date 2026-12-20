package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/snapshot"
	"github.com/mdubb86/devm/internal/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedArchive writes a zero-byte <ts>.zst + its meta sidecar + points
// latest at it, mirroring the on-disk shape Capture would leave. The
// handler tests use this to exercise list/prune/show without spinning
// real captures (each of which consumes one second of wall-clock from
// the archive-name resolution).
func seedArchive(t *testing.T, dir, ts, hookName string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ts+".zst"), []byte{0}, 0o644))
	require.NoError(t, snapshot.WriteMeta(dir, ts, snapshot.Meta{
		TS: ts, HookName: hookName, ArchiveName: hookName, Source: wire.SnapshotSourceCLI, SizeBytes: 1,
	}))
	require.NoError(t, snapshot.UpdateLatest(dir, ts))
}

// fakeHookRunner is a drop-in HookRunner the handler tests inject via
// newHookRunnerFn. RunBackup writes a fixed payload to w; RunRestore
// drains stdin into a sink so a restore test can inspect what bytes
// arrived.
type fakeHookRunner struct {
	backupPayload []byte
	backupExit    int
	backupErr     error

	restoreSink *bytes.Buffer
	restoreExit int
	restoreErr  error

	lastEntry string
}

func (f *fakeHookRunner) RunBackup(_ context.Context, entry string, w io.Writer) (int, error) {
	f.lastEntry = entry
	if f.backupErr != nil {
		return f.backupExit, f.backupErr
	}
	if len(f.backupPayload) > 0 {
		if _, err := w.Write(f.backupPayload); err != nil {
			return 0, err
		}
	}
	return f.backupExit, nil
}

func (f *fakeHookRunner) RunRestore(_ context.Context, entry string, stdin io.Reader) (int, error) {
	f.lastEntry = entry
	if f.restoreSink != nil {
		if _, err := io.Copy(f.restoreSink, stdin); err != nil {
			return 0, err
		}
	}
	if f.restoreErr != nil {
		return f.restoreExit, f.restoreErr
	}
	return f.restoreExit, nil
}

// Pre/post lifecycle hooks and HookExists are the path-mode surface
// added in Task 5/6/8. Stream-mode handler tests don't exercise them;
// the panics stop a future change from silently going through this
// stub.
func (f *fakeHookRunner) RunPreBackup(_ context.Context, entry string, env map[string]string) (string, int, error) {
	panic("fakeHookRunner.RunPreBackup: not used in these tests")
}
func (f *fakeHookRunner) RunPostBackup(_ context.Context, entry string, env map[string]string) (int, error) {
	panic("fakeHookRunner.RunPostBackup: not used in these tests")
}
func (f *fakeHookRunner) RunPreRestore(_ context.Context, entry string, env map[string]string) (int, error) {
	panic("fakeHookRunner.RunPreRestore: not used in these tests")
}
func (f *fakeHookRunner) RunPostRestore(_ context.Context, entry string, env map[string]string) (int, error) {
	panic("fakeHookRunner.RunPostRestore: not used in these tests")
}
func (f *fakeHookRunner) HookExists(_ context.Context, entry string) (snapshot.HookPresence, error) {
	panic("fakeHookRunner.HookExists: not used in these tests")
}

// snapshotHandlerFixture builds a project directory with a devm.yaml
// that declares two snapshot entries, their hooks in devm.sh, and
// wires the project's MacCwd into a cache so handlers can resolve it.
// identity.Config points at a per-test $HOME so EntryDir() lands under
// t.TempDir(). Returns the identity + cache + project name + MacCwd +
// the mux the handler tests hit.
type snapshotFixture struct {
	t         *testing.T
	cfg       identity.Config
	cache     *StateCache
	project   string
	macCwd    string
	mux       *http.ServeMux
	runner    *fakeHookRunner
	starts    *StartStopRegistry
	entryDirA string
	entryDirB string
}

func newSnapshotFixture(t *testing.T, entries ...string) *snapshotFixture {
	t.Helper()
	if len(entries) == 0 {
		entries = []string{"pg", "redis"}
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := identity.Config{Name: "devm-test"}
	cache := NewStateCache()

	project := "demo"
	macCwd := filepath.Join(t.TempDir(), "proj")
	require.NoError(t, os.MkdirAll(macCwd, 0o755))

	// devm.sh declares the hook functions. Each entry needs
	// backup_<name> and restore_<name> or Validate rejects the config.
	var sh bytes.Buffer
	for _, e := range entries {
		sh.WriteString("backup_" + e + "() { echo ok; }\n")
		sh.WriteString("restore_" + e + "() { cat > /dev/null; }\n")
	}
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.sh"), sh.Bytes(), 0o644))

	// devm.yaml declares the entries. Use on_stop: false so no extra
	// knobs collide with Validate, and snapshots are ad-hoc only.
	var ym bytes.Buffer
	ym.WriteString("project:\n  name: " + project + "\n")
	ym.WriteString("snapshots:\n")
	for _, e := range entries {
		ym.WriteString("  " + e + ":\n    on_stop: false\n")
	}
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), ym.Bytes(), 0o644))

	cache.AddProject(project)
	cache.SetMacCwd(project, macCwd)
	recordApplied(t, cfg, project, macCwd)

	runner := &fakeHookRunner{
		backupPayload: []byte("hello"),
		restoreSink:   &bytes.Buffer{},
	}
	prev := newHookRunnerFn
	newHookRunnerFn = func(_ *tart.Tart, _ string) snapshot.HookRunner { return runner }
	t.Cleanup(func() { newHookRunnerFn = prev })

	mux := http.NewServeMux()
	registerSnapshotRoutes(mux, &snapshotCalls{ident: cfg}, project)

	entryDirA := mustEntryDir(t, cfg, project, entries[0])
	entryDirB := ""
	if len(entries) >= 2 {
		entryDirB = mustEntryDir(t, cfg, project, entries[1])
	}

	return &snapshotFixture{
		t:         t,
		cfg:       cfg,
		starts:    &StartStopRegistry{},
		cache:     cache,
		project:   project,
		macCwd:    macCwd,
		mux:       mux,
		runner:    runner,
		entryDirA: entryDirA,
		entryDirB: entryDirB,
	}
}

// doJSON POSTs or GETs the handler and returns the recorder.
func (f *snapshotFixture) doJSON(method, target string, body any) *httptest.ResponseRecorder {
	f.t.Helper()
	var r *http.Request
	if body == nil {
		r = httptest.NewRequest(method, target, nil)
	} else {
		b, err := json.Marshal(body)
		require.NoError(f.t, err)
		r = httptest.NewRequest(method, target, bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	f.mux.ServeHTTP(rr, r)
	return rr
}

func TestSnapshotHandler_Create_HappyPath(t *testing.T) {
	f := newSnapshotFixture(t)
	rr := f.doJSON(http.MethodPost, "/snapshot/create", map[string]any{
		"entry": "pg", "source": "cli",
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Header().Get("Content-Type"), "application/json")

	var got snapshot.Meta
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	assert.Equal(t, wire.SnapshotSourceCLI, got.Source)
	assert.NotEmpty(t, got.TS)
	assert.Equal(t, "backup_pg", got.HookName)
	assert.Equal(t, "pg", f.runner.lastEntry)

	// Archive on disk.
	_, err := os.Stat(filepath.Join(f.entryDirA, got.TS+".zst"))
	require.NoError(t, err)
}

func TestSnapshotHandler_Create_DefaultsTimeoutTo10Min(t *testing.T) {
	f := newSnapshotFixture(t)

	// Fixture's devm.yaml declares `pg` with no `timeout:` set, so the
	// handler must fall back to the 10-minute default documented in
	// internal/skills/schema.md's `snapshots` section.
	var seen snapshot.CaptureConfig
	prev := captureFn
	captureFn = func(_ context.Context, cc snapshot.CaptureConfig) (snapshot.Meta, error) {
		seen = cc
		return snapshot.Meta{
			TS:          "20260316T120000Z",
			HookName:    "backup_" + cc.EntryName,
			ArchiveName: cc.EntryName,
			Source:      cc.Source,
		}, nil
	}
	t.Cleanup(func() { captureFn = prev })

	rr := f.doJSON(http.MethodPost, "/snapshot/create", map[string]any{
		"entry": "pg", "source": "cli",
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, 10*time.Minute, seen.StepTimeout)
	assert.Equal(t, 30*time.Second, seen.PreTimeout)
	assert.Equal(t, 30*time.Second, seen.PostTimeout)
}

func TestSnapshotHandler_Create_HonorsEntryTimeout(t *testing.T) {
	// Separate fixture that declares an explicit `timeout:` so the
	// resolver's entry branch is exercised alongside the default
	// branch covered by the test above.
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := identity.Config{Name: "devm-test"}
	cache := NewStateCache()
	project := "demo"
	macCwd := filepath.Join(t.TempDir(), "proj")
	require.NoError(t, os.MkdirAll(macCwd, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.sh"),
		[]byte("backup_pg() { echo ok; }\nrestore_pg() { cat > /dev/null; }\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"),
		[]byte("project:\n  name: "+project+"\nsnapshots:\n  pg:\n    timeout:\n      step: 45s\n"), 0o644))
	cache.AddProject(project)
	cache.SetMacCwd(project, macCwd)
	recordApplied(t, cfg, project, macCwd)

	runner := &fakeHookRunner{backupPayload: []byte("hi"), restoreSink: &bytes.Buffer{}}
	prevHR := newHookRunnerFn
	newHookRunnerFn = func(_ *tart.Tart, _ string) snapshot.HookRunner { return runner }
	t.Cleanup(func() { newHookRunnerFn = prevHR })

	var seen snapshot.CaptureConfig
	prev := captureFn
	captureFn = func(_ context.Context, cc snapshot.CaptureConfig) (snapshot.Meta, error) {
		seen = cc
		return snapshot.Meta{TS: "20260316T120000Z", HookName: "backup_" + cc.EntryName}, nil
	}
	t.Cleanup(func() { captureFn = prev })

	mux := http.NewServeMux()
	registerSnapshotRoutes(mux, &snapshotCalls{ident: cfg}, project)
	req := httptest.NewRequest(http.MethodPost, "/snapshot/create",
		strings.NewReader(`{"entry":"pg","source":"cli"}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, 45*time.Second, seen.StepTimeout)
}

func TestSnapshotHandler_Create_RejectsUnknownEntry(t *testing.T) {
	f := newSnapshotFixture(t)
	rr := f.doJSON(http.MethodPost, "/snapshot/create", map[string]any{
		"entry": "nope", "source": "cli",
	})
	assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "nope")
}

func TestSnapshotHandler_Create_RejectsUnknownSource(t *testing.T) {
	f := newSnapshotFixture(t)
	rr := f.doJSON(http.MethodPost, "/snapshot/create", map[string]any{
		"entry": "pg", "source": "ad-hoc",
	})
	assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
}

func TestSnapshotHandler_Restore_DefaultsToLatest(t *testing.T) {
	f := newSnapshotFixture(t)
	// Seed one archive via Create.
	rr := f.doJSON(http.MethodPost, "/snapshot/create", map[string]any{
		"entry": "pg", "source": "cli",
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	// ts omitted → handler resolves "latest" and feeds the archive to
	// the restore hook.
	rr = f.doJSON(http.MethodPost, "/snapshot/restore", map[string]any{
		"entry": "pg",
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, "pg", f.runner.lastEntry)
	// The seeded backup payload is what should have reached the
	// restore hook's stdin (zstd-encoded and decoded back).
	assert.Equal(t, "hello", f.runner.restoreSink.String())
	// Response names what happened so install hooks can distinguish
	// "actually restored" from "nothing to restore."
	var body restoreResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	assert.True(t, body.Restored)
}

// TestSnapshotHandler_Restore_NothingToRestore pins the first-boot
// case the install-hook pattern relies on: no archive exists yet, so
// the handler returns 200 with {"restored": false} instead of 500.
func TestSnapshotHandler_Restore_NothingToRestore(t *testing.T) {
	f := newSnapshotFixture(t)
	rr := f.doJSON(http.MethodPost, "/snapshot/restore", map[string]any{
		"entry": "pg",
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var body restoreResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	assert.False(t, body.Restored, "with no archive on disk restore must report false")
	assert.Empty(t, f.runner.restoreSink.String(), "the restore hook must not have been called")
}

func TestSnapshotHandler_List_AllEntries(t *testing.T) {
	f := newSnapshotFixture(t, "pg", "redis")
	// One archive per declared entry.
	for _, e := range []string{"pg", "redis"} {
		rr := f.doJSON(http.MethodPost, "/snapshot/create", map[string]any{
			"entry": e, "source": "cli",
		})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	}
	// entry omitted → list all declared entries' latest.
	rr := f.doJSON(http.MethodGet, "/snapshot/list", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var metas []snapshot.Meta
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &metas))
	require.Len(t, metas, 2)
	// Both declared entries present (order is newest first, order
	// across entries is implementation-defined but each must appear).
	hooks := map[string]bool{}
	for _, m := range metas {
		hooks[m.HookName] = true
	}
	assert.True(t, hooks["backup_pg"])
	assert.True(t, hooks["backup_redis"])
}

func TestSnapshotHandler_List_FlagsOrphansForDirsNotInYaml(t *testing.T) {
	// Fixture declares "pg" and "redis"; seed an archive under each,
	// then seed one more under "ghost" — a dir on disk whose entry
	// name is NOT in the current yaml. The no-entry listing must
	// return a synthetic row for "ghost" with Orphan=true.
	f := newSnapshotFixture(t, "pg", "redis")
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	seedArchive(t, f.entryDirA, snapshot.NewTimestamp(base), "backup_pg")
	seedArchive(t, f.entryDirB, snapshot.NewTimestamp(base.Add(time.Second)), "backup_redis")
	ghostDir := mustEntryDir(t, f.cfg, f.project, "ghost")
	ghostTS := snapshot.NewTimestamp(base.Add(2 * time.Second))
	seedArchive(t, ghostDir, ghostTS, "backup_ghost")

	rr := f.doJSON(http.MethodGet, "/snapshot/list", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var metas []snapshot.Meta
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &metas))

	var orphans []snapshot.Meta
	known := map[string]snapshot.Meta{}
	for _, m := range metas {
		if m.Orphan {
			orphans = append(orphans, m)
			continue
		}
		known[m.HookName] = m
	}
	assert.True(t, known["backup_pg"].TS != "", "yaml-declared pg must appear")
	assert.True(t, known["backup_redis"].TS != "", "yaml-declared redis must appear")
	require.Len(t, orphans, 1, "ghost dir not in yaml must appear as orphan")
	assert.Equal(t, "ghost", orphans[0].ArchiveName)
	assert.Equal(t, ghostTS, orphans[0].TS, "orphan row carries its latest archive's ts")
}

func TestSnapshotHandler_List_SingleEntry(t *testing.T) {
	f := newSnapshotFixture(t)
	// Seed two archives with distinct timestamps (Capture granularity
	// is one second; the test sidesteps the sleep by writing the
	// on-disk shape directly).
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	seedArchive(t, f.entryDirA, snapshot.NewTimestamp(base), "backup_pg")
	seedArchive(t, f.entryDirA, snapshot.NewTimestamp(base.Add(5*time.Second)), "backup_pg")

	rr := f.doJSON(http.MethodGet, "/snapshot/list?entry=pg", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var metas []snapshot.Meta
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &metas))
	// Both archives returned, newest first (strings descending).
	require.Len(t, metas, 2)
	assert.True(t, metas[0].TS >= metas[1].TS, "newest first; got %q then %q", metas[0].TS, metas[1].TS)
}

func TestSnapshotHandler_Prune_RespectsKeep(t *testing.T) {
	f := newSnapshotFixture(t)
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		seedArchive(t, f.entryDirA, snapshot.NewTimestamp(base.Add(time.Duration(i)*time.Second)), "backup_pg")
	}
	rr := f.doJSON(http.MethodPost, "/snapshot/prune", map[string]any{
		"entry": "pg", "keep": 1,
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var resp struct {
		Removed []string `json:"removed"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	require.Len(t, resp.Removed, 2)
	// Only one archive left on disk.
	entries, err := os.ReadDir(f.entryDirA)
	require.NoError(t, err)
	count := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".zst") {
			count++
		}
	}
	assert.Equal(t, 1, count)
}

func TestSnapshotHandler_Show_HappyPath(t *testing.T) {
	f := newSnapshotFixture(t)
	rr := f.doJSON(http.MethodPost, "/snapshot/create", map[string]any{
		"entry": "pg", "source": "cli",
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var created snapshot.Meta
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &created))

	// ts omitted → latest.
	rr = f.doJSON(http.MethodGet, "/snapshot/show?entry=pg", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var got snapshot.Meta
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	assert.Equal(t, created, got)

	// Explicit ts.
	rr = f.doJSON(http.MethodGet, "/snapshot/show?entry=pg&ts="+created.TS, nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	assert.Equal(t, created, got)
}

func TestSnapshotHandler_MethodNotAllowed(t *testing.T) {
	f := newSnapshotFixture(t)
	// POST on a GET endpoint.
	rr := f.doJSON(http.MethodPost, "/snapshot/list", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rr.Code)
	// GET on a POST endpoint.
	rr = f.doJSON(http.MethodGet, "/snapshot/create", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rr.Code)
}

func TestSnapshotHandler_Clear_HappyPath(t *testing.T) {
	f := newSnapshotFixture(t)
	// Seed one archive via Create so the dir exists and has files.
	rr := f.doJSON(http.MethodPost, "/snapshot/create", map[string]any{
		"entry": "pg", "source": "cli",
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	rr = f.doJSON(http.MethodPost, "/snapshot/clear", map[string]any{
		"entry": "pg",
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var body clearResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	assert.Equal(t, 1, body.Removed)

	// The entry dir is gone so discoverOrphans does not pick it up
	// after a clear of a yaml-undeclared entry.
	_, err := os.Stat(f.entryDirA)
	assert.ErrorIs(t, err, fs.ErrNotExist)
}

func TestSnapshotHandler_Clear_AcceptsOrphanEntry(t *testing.T) {
	// The clear endpoint skips requireEntry so an operator can clean up
	// an entry that's been removed from devm.yaml. Pin that: an entry
	// name the yaml does NOT declare still succeeds, and its on-disk
	// dir is emptied if present.
	f := newSnapshotFixture(t)
	orphanDir := mustEntryDir(t, f.cfg, f.project, "orphan")
	require.NoError(t, os.MkdirAll(orphanDir, 0o755))
	ts := "2026-11-17T1000-00"
	require.NoError(t, os.WriteFile(filepath.Join(orphanDir, ts+".zst"), []byte("x"), 0o644))
	require.NoError(t, snapshot.WriteMeta(orphanDir, ts, snapshot.Meta{TS: ts}))

	rr := f.doJSON(http.MethodPost, "/snapshot/clear", map[string]any{
		"entry": "orphan",
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var body clearResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	assert.Equal(t, 1, body.Removed)
}

func TestSnapshotHandler_Clear_RejectsEmptyEntry(t *testing.T) {
	f := newSnapshotFixture(t)
	rr := f.doJSON(http.MethodPost, "/snapshot/clear", map[string]any{})
	assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
}

func TestSnapshotHandler_Clear_MissingDirReturnsZero(t *testing.T) {
	f := newSnapshotFixture(t)
	rr := f.doJSON(http.MethodPost, "/snapshot/clear", map[string]any{
		"entry": "pg",
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var body clearResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	assert.Equal(t, 0, body.Removed)
}

// TestSnapshotHandler_Create_PathMode_WiresPathAndTarRunner pins the
// path-mode wiring the handler adds at Task 11: when an entry declares
// `path:`, CaptureConfig.Path and CaptureConfig.TarRunner are both
// non-nil so Capture takes the path-mode branch.
func TestSnapshotHandler_Create_PathMode_WiresPathAndTarRunner(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgID := identity.Config{Name: "devm-test"}
	cache := NewStateCache()
	project := "demo"
	macCwd := filepath.Join(t.TempDir(), "proj")
	require.NoError(t, os.MkdirAll(macCwd, 0o755))
	// No devm.sh backup_<name> required — path mode skips the hook.
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"),
		[]byte("project:\n  name: "+project+"\nsnapshots:\n  pg:\n    path: /var/lib/postgresql\n"), 0o644))
	cache.AddProject(project)
	cache.SetMacCwd(project, macCwd)
	recordApplied(t, cfgID, project, macCwd)

	prevHR := newHookRunnerFn
	newHookRunnerFn = func(_ *tart.Tart, _ string) snapshot.HookRunner { return &fakeHookRunner{} }
	t.Cleanup(func() { newHookRunnerFn = prevHR })

	tarStub := &stubTarRunner{}
	prevTR := newTarRunnerFn
	newTarRunnerFn = func(_ *tart.Tart, _ string) snapshot.TarRunner { return tarStub }
	t.Cleanup(func() { newTarRunnerFn = prevTR })

	var seen snapshot.CaptureConfig
	prev := captureFn
	captureFn = func(_ context.Context, cc snapshot.CaptureConfig) (snapshot.Meta, error) {
		seen = cc
		return snapshot.Meta{TS: "2026-11-16T0300-00"}, nil
	}
	t.Cleanup(func() { captureFn = prev })

	mux := http.NewServeMux()
	registerSnapshotRoutes(mux, &snapshotCalls{ident: cfgID}, project)
	req := httptest.NewRequest(http.MethodPost, "/snapshot/create",
		strings.NewReader(`{"entry":"pg","source":"cli"}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	require.NotNil(t, seen.Path, "yaml declared path: must flow to CaptureConfig.Path")
	assert.Equal(t, "/var/lib/postgresql", *seen.Path)
	assert.NotNil(t, seen.TarRunner, "CaptureConfig.TarRunner must be wired for path mode")
}

// TestSnapshotHandler_Restore_PathMode_WiresPathAndForce pins the
// path-mode restore wiring: Path, TarRunner, and the Force flag from
// the request body all reach RestoreConfig.
func TestSnapshotHandler_Restore_PathMode_WiresPathAndForce(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgID := identity.Config{Name: "devm-test"}
	cache := NewStateCache()
	project := "demo"
	macCwd := filepath.Join(t.TempDir(), "proj")
	require.NoError(t, os.MkdirAll(macCwd, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"),
		[]byte("project:\n  name: "+project+"\nsnapshots:\n  pg:\n    path: /var/lib/postgresql\n"), 0o644))
	cache.AddProject(project)
	cache.SetMacCwd(project, macCwd)
	recordApplied(t, cfgID, project, macCwd)

	// Seed an archive on disk so Restore finds something.
	dir := mustEntryDir(t, cfgID, project, "pg")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	ts := "2026-11-17T1000-00"
	require.NoError(t, os.WriteFile(filepath.Join(dir, ts+".zst"), []byte("x"), 0o644))
	require.NoError(t, snapshot.WriteMeta(dir, ts, snapshot.Meta{
		TS: ts, Mode: wire.SnapshotModePath, CapturedPath: "/var/lib/postgresql", IsDir: true, Status: wire.SnapshotStatusOk,
	}))
	require.NoError(t, snapshot.UpdateLatest(dir, ts))

	stubHook := &pathRestoreHookStub{}
	prevHR := newHookRunnerFn
	newHookRunnerFn = func(_ *tart.Tart, _ string) snapshot.HookRunner { return stubHook }
	t.Cleanup(func() { newHookRunnerFn = prevHR })

	stubTar := &stubTarRunner{}
	prevTR := newTarRunnerFn
	newTarRunnerFn = func(_ *tart.Tart, _ string) snapshot.TarRunner { return stubTar }
	t.Cleanup(func() { newTarRunnerFn = prevTR })

	mux := http.NewServeMux()
	registerSnapshotRoutes(mux, &snapshotCalls{ident: cfgID}, project)
	req := httptest.NewRequest(http.MethodPost, "/snapshot/restore",
		strings.NewReader(`{"entry":"pg","force":true}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	// TarRunner saw path mode (RunRestoreTar was invoked with the
	// declared path).
	assert.Equal(t, "/var/lib/postgresql", stubTar.lastRestorePath)
	assert.True(t, stubTar.lastRestoreIsDir)
}

// stubTarRunner is a no-op snapshot.TarRunner the handler tests inject
// via newTarRunnerFn when a capture/restore reaches the path-mode
// branch. Fields record the last call.
type stubTarRunner struct {
	lastBackupSource string
	lastBackupBase   string
	lastBackupIsDir  bool
	lastRestorePath  string
	lastRestoreIsDir bool
}

func (s *stubTarRunner) RunBackupTar(_ context.Context, _ /*entryName*/, source, declaredBasename string, isDir bool, w io.Writer) (int, error) {
	s.lastBackupSource = source
	s.lastBackupBase = declaredBasename
	s.lastBackupIsDir = isDir
	// Emit a byte so downstream zstd writer has something to close
	// cleanly; a true no-op is also fine but keeping it symmetric with
	// the backup side is clearer.
	_, _ = w.Write([]byte{0})
	return 0, nil
}
func (s *stubTarRunner) RunRestoreTar(_ context.Context, _ /*entryName*/, declaredPath string, isDir bool, stdin io.Reader) (int, error) {
	s.lastRestorePath = declaredPath
	s.lastRestoreIsDir = isDir
	// Drain stdin to prevent the zstd pipeline above from stalling.
	_, _ = io.Copy(io.Discard, stdin)
	return 0, nil
}

// StatPath reports the handler-test path as an existing directory with
// no symlink resolution: handler tests don't care about stat details,
// just that the handler wires TarRunner through to Capture.
func (s *stubTarRunner) StatPath(_ context.Context, _ /*entryName*/, guestPath string) (bool, bool, string, error) {
	return true, true, guestPath, nil
}

// pathRestoreHookStub implements snapshot.HookRunner for path-mode
// restore tests. HookExists reports no hooks (so no pre/post fire); the
// four stream-mode methods aren't reached on this code path.
type pathRestoreHookStub struct{}

func (pathRestoreHookStub) RunBackup(context.Context, string, io.Writer) (int, error) {
	panic("not used")
}
func (pathRestoreHookStub) RunRestore(context.Context, string, io.Reader) (int, error) {
	panic("not used")
}
func (pathRestoreHookStub) RunPreBackup(context.Context, string, map[string]string) (string, int, error) {
	return "", 0, nil
}
func (pathRestoreHookStub) RunPostBackup(context.Context, string, map[string]string) (int, error) {
	return 0, nil
}
func (pathRestoreHookStub) RunPreRestore(context.Context, string, map[string]string) (int, error) {
	return 0, nil
}
func (pathRestoreHookStub) RunPostRestore(context.Context, string, map[string]string) (int, error) {
	return 0, nil
}
func (pathRestoreHookStub) HookExists(context.Context, string) (snapshot.HookPresence, error) {
	return snapshot.HookPresence{}, nil
}

func TestSnapshotHandler_PerProjectPin_IgnoresBodyProject(t *testing.T) {
	// The guest-API listener's routes are pinned to its project and
	// ignore a "project" in the body.
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := identity.Config{Name: "devm-test"}
	cache := NewStateCache()
	project := "pinned"
	macCwd := filepath.Join(t.TempDir(), "proj")
	require.NoError(t, os.MkdirAll(macCwd, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.sh"),
		[]byte("backup_pg() { echo ok; }\nrestore_pg() { cat > /dev/null; }\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"),
		[]byte("project:\n  name: "+project+"\nsnapshots:\n  pg:\n    on_stop: false\n"), 0o644))
	cache.AddProject(project)
	cache.SetMacCwd(project, macCwd)
	recordApplied(t, cfg, project, macCwd)

	runner := &fakeHookRunner{backupPayload: []byte("hi"), restoreSink: &bytes.Buffer{}}
	prev := newHookRunnerFn
	newHookRunnerFn = func(_ *tart.Tart, _ string) snapshot.HookRunner { return runner }
	t.Cleanup(func() { newHookRunnerFn = prev })

	mux := http.NewServeMux()
	registerSnapshotRoutes(mux, &snapshotCalls{ident: cfg}, project)

	// Body names "someone-else", handler must use the pinned project.
	req := httptest.NewRequest(http.MethodPost, "/snapshot/create",
		strings.NewReader(`{"project":"someone-else","entry":"pg","source":"cli"}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	// Archive landed under the PINNED project, not "someone-else".
	dir := mustEntryDir(t, cfg, project, "pg")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	count := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".zst") {
			count++
		}
	}
	assert.Equal(t, 1, count)
}

// TestSnapshotHandler_Restore_DefaultsTimeouts pins I-3: the restore
// handler must thread per-phase timeouts into RestoreConfig. An unset
// yaml `timeout:` block falls back to schema defaults (same shape the
// create handler already applies).
func TestSnapshotHandler_Restore_DefaultsTimeouts(t *testing.T) {
	f := newSnapshotFixture(t)

	var seen snapshot.RestoreConfig
	prev := restoreFn
	restoreFn = func(_ context.Context, rc snapshot.RestoreConfig) (bool, error) {
		seen = rc
		return true, nil
	}
	t.Cleanup(func() { restoreFn = prev })

	rr := f.doJSON(http.MethodPost, "/snapshot/restore", map[string]any{
		"entry": "pg",
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, 30*time.Second, seen.PreTimeout, "pre falls back to schema default")
	assert.Equal(t, 10*time.Minute, seen.StepTimeout, "step falls back to schema default")
	assert.Equal(t, 30*time.Second, seen.PostTimeout, "post falls back to schema default")
}

// TestSnapshotHandler_Restore_HonorsEntryTimeouts pins the yaml-honoring
// side of I-3: an entry that sets `timeout.step:` etc flows into the
// RestoreConfig the handler hands to snapshot.Restore.
func TestSnapshotHandler_Restore_HonorsEntryTimeouts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgID := identity.Config{Name: "devm-test"}
	cache := NewStateCache()
	project := "demo"
	macCwd := filepath.Join(t.TempDir(), "proj")
	require.NoError(t, os.MkdirAll(macCwd, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.sh"),
		[]byte("backup_pg() { echo ok; }\nrestore_pg() { cat > /dev/null; }\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"),
		[]byte("project:\n  name: "+project+"\nsnapshots:\n  pg:\n    timeout:\n      pre: 7s\n      step: 1m\n      post: 15s\n"), 0o644))
	cache.AddProject(project)
	cache.SetMacCwd(project, macCwd)
	recordApplied(t, cfgID, project, macCwd)

	var seen snapshot.RestoreConfig
	prev := restoreFn
	restoreFn = func(_ context.Context, rc snapshot.RestoreConfig) (bool, error) {
		seen = rc
		return true, nil
	}
	t.Cleanup(func() { restoreFn = prev })

	mux := http.NewServeMux()
	registerSnapshotRoutes(mux, &snapshotCalls{ident: cfgID}, project)
	req := httptest.NewRequest(http.MethodPost, "/snapshot/restore",
		strings.NewReader(`{"entry":"pg"}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	assert.Equal(t, 7*time.Second, seen.PreTimeout)
	assert.Equal(t, time.Minute, seen.StepTimeout)
	assert.Equal(t, 15*time.Second, seen.PostTimeout)
}

// TestSnapshotHandler_GuestListener_RejectsMacLifecycleSources pins that
// the guest cannot label a snapshot as taken by the Mac's stop or
// teardown: on the guest-API listener only the guest's own sources (cli,
// cron) are accepted.
func TestSnapshotHandler_GuestListener_RejectsMacLifecycleSources(t *testing.T) {
	f := newSnapshotFixture(t)
	post := func(source string) *httptest.ResponseRecorder {
		return f.doJSON(http.MethodPost, "/snapshot/create", map[string]any{"entry": "pg", "source": source})
	}
	for _, src := range []wire.SnapshotSource{wire.SnapshotSourceOnStop, wire.SnapshotSourceOnTeardown} {
		rr := post(string(src))
		assert.Equal(t, http.StatusBadRequest, rr.Code, "source %s: %s", src, rr.Body.String())
		assert.Contains(t, rr.Body.String(), "not accepted from the guest")
	}
	entries, err := os.ReadDir(f.entryDirA)
	if !os.IsNotExist(err) {
		require.NoError(t, err)
	}
	for _, e := range entries {
		assert.False(t, strings.HasSuffix(e.Name(), ".zst"), "a refused capture must not land: %s", e.Name())
	}
	for _, src := range []wire.SnapshotSource{wire.SnapshotSourceCLI, wire.SnapshotSourceCron} {
		rr := post(string(src))
		assert.Equal(t, http.StatusOK, rr.Code, "source %s: %s", src, rr.Body.String())
	}
}

// badEntryNames are entry names that would build a path outside the
// entry's own directory under <RuntimeDir>/<project>/snapshots/.
var badEntryNames = []string{"../../../../../Documents", "../approved-snapshot", "a/b", ".", "..", "/abs", ""}

// TestSnapshotHandler_Clear_RefusesUnsafeEntry pins that /snapshot/clear
// never deletes outside the entry's own directory.
func TestSnapshotHandler_Clear_RefusesUnsafeEntry(t *testing.T) {
	f := newSnapshotFixture(t)
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	docs := filepath.Join(home, "Documents", "keep.txt")
	approved := filepath.Join(f.cfg.RuntimeDir(), f.project, "approved-snapshot", "devm.yaml")
	for _, p := range []string{docs, approved} {
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700))
		require.NoError(t, os.WriteFile(p, []byte("x"), 0o600))
	}
	for _, entry := range badEntryNames {
		rr := f.doJSON(http.MethodPost, "/snapshot/clear", map[string]any{"entry": entry})
		assert.Equal(t, http.StatusBadRequest, rr.Code, "entry %q: %s", entry, rr.Body.String())
	}
	assert.FileExists(t, docs)
	assert.FileExists(t, approved)
}

// TestSnapshotHandler_UnsafeEntryRefusedOnEveryRoute pins the same
// guard on the routes that take an entry name.
func TestSnapshotHandler_UnsafeEntryRefusedOnEveryRoute(t *testing.T) {
	f := newSnapshotFixture(t)
	for _, entry := range badEntryNames {
		if entry == "" {
			continue
		}
		q := url.Values{"entry": {entry}}.Encode()
		for _, c := range []struct {
			method, target string
			body           map[string]any
		}{
			{http.MethodPost, "/snapshot/create", map[string]any{"entry": entry, "source": "cli"}},
			{http.MethodPost, "/snapshot/restore", map[string]any{"entry": entry}},
			{http.MethodPost, "/snapshot/prune", map[string]any{"entry": entry, "keep": 1}},
			{http.MethodGet, "/snapshot/show?" + q, nil},
			{http.MethodGet, "/snapshot/list?" + q, nil},
		} {
			rr := f.doJSON(c.method, c.target, c.body)
			assert.Equal(t, http.StatusBadRequest, rr.Code, "%s entry %q: %s", c.target, entry, rr.Body.String())
		}
	}
}

// TestSnapshotHandler_TraversalTSRefused pins that restore and show parse
// ts as a snapshot timestamp before building any path from it.
func TestSnapshotHandler_TraversalTSRefused(t *testing.T) {
	f := newSnapshotFixture(t)
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(home, "secret.meta.json"), []byte(`{"ts":"leaked"}`), 0o600))
	for _, ts := range []string{"../../../../../../secret", "../x", "a/b", "nope"} {
		rr := f.doJSON(http.MethodPost, "/snapshot/restore", map[string]any{"entry": "pg", "ts": ts})
		assert.Equal(t, http.StatusBadRequest, rr.Code, "restore ts %q: %s", ts, rr.Body.String())
		q := url.Values{"entry": {"pg"}, "ts": {ts}}.Encode()
		rr = f.doJSON(http.MethodGet, "/snapshot/show?"+q, nil)
		assert.Equal(t, http.StatusBadRequest, rr.Code, "show ts %q: %s", ts, rr.Body.String())
		assert.NotContains(t, rr.Body.String(), "leaked")
	}
}

// mustEntryDir is snapshot.EntryDir for names the test knows are valid.
func mustEntryDir(t testing.TB, ident identity.Config, projectID, entryName string) string {
	t.Helper()
	dir, err := snapshot.EntryDir(ident, projectID, entryName)
	require.NoError(t, err)
	return dir
}

// TestDiscoverOrphans_InvalidNameReportedNotFatal pins that a directory
// under the snapshots root whose name devm cannot manage is reported
// on its own, with a by-hand removal instruction, while the rest of the
// scan — and the list built on it — keeps working.
func TestDiscoverOrphans_InvalidNameReportedNotFatal(t *testing.T) {
	f := newSnapshotFixture(t, "pg")
	root := filepath.Join(f.cfg.RuntimeDir(), f.project, "snapshots")
	for _, d := range []string{"_planted", "ghost"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, d), 0o755))
	}

	orphans, err := discoverOrphans(f.cfg, f.project, map[string]bool{"pg": true})
	require.NoError(t, err)
	byName := map[string]snapshot.Meta{}
	for _, m := range orphans {
		byName[m.ArchiveName] = m
	}
	require.Len(t, byName, 2)
	assert.True(t, byName["_planted"].InvalidName)
	assert.False(t, byName["ghost"].InvalidName)

	warning := orphanWarning(f.cfg, f.project, byName["_planted"])
	assert.Contains(t, warning, "remove it by hand")
	assert.Contains(t, warning, "rm -r '"+filepath.Join(root, "_planted")+"'")
	assert.Contains(t, orphanWarning(f.cfg, f.project, byName["ghost"]), "devm snapshot clear ghost")

	rr := f.doJSON(http.MethodGet, "/snapshot/list", nil)
	assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
}

// TestDiscoverOrphans_DeclaredNameMatchesIgnoringCase pins that an
// entry renamed only in case is not reported as an orphan of itself —
// on the Mac's default filesystem both names are one directory, and
// clearing the "orphan" would delete the live entry's archives.
func TestDiscoverOrphans_DeclaredNameMatchesIgnoringCase(t *testing.T) {
	f := newSnapshotFixture(t, "pg")
	require.NoError(t, os.MkdirAll(f.entryDirA, 0o755))
	orphans, err := discoverOrphans(f.cfg, f.project, map[string]bool{"PG": true})
	require.NoError(t, err)
	assert.Empty(t, orphans)
}

// recordApplied records the config at macCwd as project's applied
// config, as a start would.
func recordApplied(t *testing.T, cfg identity.Config, project, macCwd string) {
	t.Helper()
	loaded, err := config.Load(macCwd)
	require.NoError(t, err)
	require.NoError(t, WriteStateSnapshot(cfg, project, StateSnapshot{Cfg: loaded, MacCwd: macCwd}))
}

// TestSnapshotRoutes_ReadTheAppliedConfig pins that the snapshot routes
// follow the config applied to the sandbox, not the working copy the
// guest can write: an entry added only in the working copy is not
// declared, and one removed only there still is.
func TestSnapshotRoutes_ReadTheAppliedConfig(t *testing.T) {
	f := newSnapshotFixture(t, "pg")
	require.NoError(t, os.WriteFile(filepath.Join(f.macCwd, "devm.sh"),
		[]byte("backup_extra() { echo ok; }\nrestore_extra() { cat > /dev/null; }\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(f.macCwd, "devm.yaml"),
		[]byte("project:\n  name: "+f.project+"\nsnapshots:\n  extra:\n    on_stop: false\n"), 0o644))

	rr := f.doJSON(http.MethodPost, "/snapshot/create", map[string]any{"entry": "extra", "source": "cli"})
	assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "not declared")

	rr = f.doJSON(http.MethodPost, "/snapshot/create", map[string]any{"entry": "pg", "source": "cli"})
	assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
}

// TestSnapshotRoutes_RefuseWithoutAppliedConfig pins that every snapshot
// route, clear included, refuses when the project has no applied config.
func TestSnapshotRoutes_RefuseWithoutAppliedConfig(t *testing.T) {
	f := newSnapshotFixture(t, "pg")
	seedArchive(t, f.entryDirA, snapshot.NewTimestamp(time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)), "backup_pg")
	require.NoError(t, os.Remove(filepath.Join(StateDir(f.cfg), f.project+".json")))

	q := url.Values{"entry": {"pg"}}.Encode()
	for _, c := range []struct {
		method, target string
		body           map[string]any
	}{
		{http.MethodPost, "/snapshot/create", map[string]any{"entry": "pg", "source": "cli"}},
		{http.MethodPost, "/snapshot/restore", map[string]any{"entry": "pg"}},
		{http.MethodPost, "/snapshot/prune", map[string]any{"entry": "pg", "keep": 1}},
		{http.MethodPost, "/snapshot/clear", map[string]any{"entry": "pg"}},
		{http.MethodGet, "/snapshot/show?" + q, nil},
		{http.MethodGet, "/snapshot/list?" + q, nil},
	} {
		rr := f.doJSON(c.method, c.target, c.body)
		assert.Equal(t, http.StatusPreconditionFailed, rr.Code, "%s: %s", c.target, rr.Body.String())
		assert.Contains(t, rr.Body.String(), "no applied config", c.target)
	}
	stamps, err := snapshot.ListTimestamps(f.entryDirA)
	require.NoError(t, err)
	assert.Len(t, stamps, 1, "a refused clear deletes nothing")
}

// TestSnapshotRoutes_ConfigBeingAppliedWinsWhilePresent pins that an
// install() hook can restore an entry the start being provisioned adds,
// and that orphan detection agrees with the routes.
func TestSnapshotRoutes_ConfigBeingAppliedWinsWhilePresent(t *testing.T) {
	f := newSnapshotFixture(t, "pg")
	base, err := ReadStateSnapshot(f.cfg, f.project)
	require.NoError(t, err)
	applying := base.Cfg
	applying.Snapshots = schema.OrderedMap[schema.Snapshot]{
		Entries: map[string]schema.Snapshot{"extra": {}},
		Order:   []string{"extra"},
	}
	require.NoError(t, WriteApplyingConfig(f.cfg, f.project, applying))
	require.NoError(t, os.MkdirAll(f.entryDirA, 0o755))

	rr := f.doJSON(http.MethodPost, "/snapshot/restore", map[string]any{"entry": "extra"})
	assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	orphans, err := discoverDeclaredOrphans(f.cfg, f.project)
	require.NoError(t, err)
	require.Len(t, orphans, 1, "pg is not in the config being applied")
	assert.Equal(t, "pg", orphans[0].ArchiveName)
}

// TestOrphanWarning_RemovalCommandIsShellQuoted pins that the by-hand
// removal command survives being pasted into a shell: $, backticks,
// backslashes and quotes in the directory name are not expanded.
func TestOrphanWarning_RemovalCommandIsShellQuoted(t *testing.T) {
	t.Setenv("HOME", "/h")
	cfg := identity.Config{Name: "devm-test"}
	w := orphanWarning(cfg, "p", snapshot.Meta{ArchiveName: "a'$(x)`y`\\z", Orphan: true, InvalidName: true})
	dir := filepath.Join(cfg.RuntimeDir(), "p", "snapshots")
	assert.Contains(t, w, "rm -r '"+dir+"/a'\\''$(x)`y`\\z'")
}

// A guest's capture or restore of an entry another run holds answers
// 409 at once: guest requests never queue for the entry's flock, which
// would park a daemon thread each.
func TestSnapshotHandler_GuestRequestForABusyEntryIsRefused(t *testing.T) {
	f := newSnapshotFixture(t)
	// An archive to restore, so the restore gets as far as the lock.
	rr := f.doJSON(http.MethodPost, "/snapshot/create", map[string]any{"entry": "pg", "source": "cli"})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	unlock, err := snapshot.Lock(f.entryDirA)
	require.NoError(t, err)
	defer unlock()
	logged := captureDaemonErrors(t)

	for _, route := range []string{"/snapshot/create", "/snapshot/restore"} {
		rr := httptest.NewRecorder()
		require.NoError(t, runWithin(t, 5*time.Second, func() error {
			f.mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, route, strings.NewReader(`{"entry":"pg","source":"cli"}`)))
			return nil
		}))
		assert.Equal(t, http.StatusConflict, rr.Code, "%s: %s", route, rr.Body.String())
		assert.Contains(t, rr.Body.String(), "busy")
	}
	assert.Empty(t, logged.String(), "a busy entry is an expected answer, not a daemon failure")
}

// The guest's restore of an archive that drifted from its entry answers
// 500 with the refusal's text, as it always has, and logs no failure.
func TestSnapshotHandler_GuestRestoreDriftKeepsItsAnswer(t *testing.T) {
	f := newSnapshotFixture(t)
	require.NoError(t, os.MkdirAll(f.entryDirA, 0o755))
	ts := "2026-11-17T1000-00"
	require.NoError(t, os.WriteFile(filepath.Join(f.entryDirA, ts+".zst"), []byte{0}, 0o644))
	require.NoError(t, snapshot.WriteMeta(f.entryDirA, ts, snapshot.Meta{TS: ts, Mode: wire.SnapshotModePath, CapturedPath: "/var/lib/pg", IsDir: true}))
	require.NoError(t, snapshot.UpdateLatest(f.entryDirA, ts))
	logged := captureDaemonErrors(t)

	rr := f.doJSON(http.MethodPost, "/snapshot/restore", map[string]any{"entry": "pg"})
	assert.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())
	assert.Equal(t, "snapshot restore pg: archive is path-mode; yaml now declares stream. Run 'devm snapshot clear pg' to start fresh, or use --force.", readSnapshotErrorBody(t, rr))
	assert.Empty(t, logged.String(), "a drift refusal is not a daemon failure")
}

// A guest call that fails is logged once, with the entry and ts it was
// working on; the guest gets the failure's text.
func TestSnapshotHandler_GuestFailureIsLoggedOnce(t *testing.T) {
	f := newSnapshotFixture(t)
	prev := restoreFn
	restoreFn = func(context.Context, snapshot.RestoreConfig) (bool, error) {
		return false, errors.New("snapshot: restore: hook exit 3")
	}
	t.Cleanup(func() { restoreFn = prev })
	logged := captureDaemonErrors(t)

	rr := f.doJSON(http.MethodPost, "/snapshot/restore", map[string]any{"entry": "pg", "ts": "2026-11-17T1000-00"})
	assert.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())
	want := `restore project=demo entry=pg ts="2026-11-17T1000-00": snapshot: restore: hook exit 3`
	assert.Equal(t, want, readSnapshotErrorBody(t, rr))
	assert.Equal(t, 1, strings.Count(logged.String(), "goroutine stack:"), logged.String())
	assert.Contains(t, logged.String(), "snapshot: "+want)
}

func readSnapshotErrorBody(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	return body.Error
}

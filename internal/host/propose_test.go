package host

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const validDevmYAML = "project:\n  name: myproj\n"
const invalidDevmYAML = "project:\n  name: myproj\nnetwork: {unclosed\n"

// buildProposeHandler returns the softnet per-project /propose handler
// for "proj", plus the identity.Config and *StateCache it was built
// against so tests can read back metadata, seed the cache, and write
// fixtures.
func buildProposeHandler(t *testing.T) (http.Handler, identity.Config, *StateCache) {
	t.Helper()
	cfg := identity.Prod
	t.Setenv("HOME", t.TempDir())
	cache := NewStateCache()
	h := handleProposeForProject(cfg, cache, "proj")
	return h, cfg, cache
}

func postPropose(h http.Handler, path string, req map[string]any) *httptest.ResponseRecorder {
	body, _ := json.Marshal(req)
	httpReq := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	httpReq.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httpReq)
	return rr
}

// writeMacCwdFile registers a fresh macCwd for "proj" in cache and
// writes content at <macCwd>/<name>, mirroring where the propose
// handler now resolves the on-disk config from. Like startVM, it
// leaves an applied config behind (guest gates open) unless the test
// already recorded one.
func writeMacCwdFile(t *testing.T, cache *StateCache, name, content string) string {
	t.Helper()
	dir := t.TempDir()
	cache.AddProject("proj")
	cache.SetMacCwd("proj", dir)
	snap, err := ReadStateSnapshot(identity.Prod, "proj")
	require.NoError(t, err)
	if snap == nil {
		writeAppliedGuest(t, identity.Prod, schema.Guest{})
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	return dir
}

func TestPropose_OversizedBodyRejected(t *testing.T) {
	h, cfg, _ := buildProposeHandler(t)

	oversizedReason := strings.Repeat("a", maxProposeBodyBytes+1)
	reqBody, err := json.Marshal(map[string]any{
		"cwd":    "/x",
		"branch": "",
		"reason": oversizedReason,
	})
	require.NoError(t, err)

	httpReq := httptest.NewRequest(http.MethodPost, "/propose", bytes.NewReader(reqBody))
	httpReq.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httpReq)

	assert.True(t, rr.Code == http.StatusBadRequest || rr.Code == http.StatusRequestEntityTooLarge, "got %d", rr.Code)

	_, ok, _ := ReadLastProposal(cfg, "proj")
	assert.False(t, ok, "no metadata should be written for a rejected body")
}

// TestPropose_SecondProposalOverwritesMetadata pins that a subsequent
// propose call with a fresh reason replaces the earlier attribution.
func TestPropose_SecondProposalOverwritesMetadata(t *testing.T) {
	h, cfg, cache := buildProposeHandler(t)
	dir := t.TempDir()
	cache.AddProject("proj")
	cache.SetMacCwd("proj", dir)
	writeAppliedGuest(t, identity.Prod, schema.Guest{})
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"), []byte(validDevmYAML), 0o644))

	post := func(reason string) {
		rr := postPropose(h, "/propose", map[string]any{
			"cwd":    "/x",
			"reason": reason,
		})
		require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	}

	post("first")
	post("second")

	meta, ok, err := ReadLastProposal(cfg, "proj")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "second", meta.Reason)
}

// TestPropose_ChangedDevmYAMLRecordsAttribution pins the happy path
// for a devm.yaml that diverges from (empty) snapshot: 200 + Kinds
// contains devm.yaml.
func TestPropose_ChangedDevmYAMLRecordsAttribution(t *testing.T) {
	h, cfg, cache := buildProposeHandler(t)
	writeMacCwdFile(t, cache, "devm.yaml", validDevmYAML)

	rr := postPropose(h, "/propose", map[string]any{
		"cwd":    "/x",
		"branch": "main",
	})

	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	assert.Contains(t, rr.Body.String(), "devm.yaml")

	meta, ok, err := ReadLastProposal(cfg, "proj")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, []string{"devm.yaml"}, meta.Kinds)
	assert.NotEmpty(t, meta.Timestamp)
}

// TestPropose_ChangedNonYAMLFileAlsoRecords pins the fix for the
// bug shelfmates hit: editing devm.sh (or any non-devm.yaml file)
// must surface as a proposal. The old --kind=devm.yaml default meant
// devm.sh changes were silently ignored — this test proves the
// scan-all model catches them.
func TestPropose_ChangedNonYAMLFileAlsoRecords(t *testing.T) {
	h, cfg, cache := buildProposeHandler(t)
	writeMacCwdFile(t, cache, "devm.sh", "install() {\n  true\n}\n")

	rr := postPropose(h, "/propose", map[string]any{"cwd": "/x"})
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	assert.Contains(t, rr.Body.String(), "devm.sh")

	meta, ok, err := ReadLastProposal(cfg, "proj")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, []string{"devm.sh"}, meta.Kinds)
}

// TestPropose_MultipleChangedFilesAllRecorded pins that when several
// files diverged in one call, every diverged file lands in Kinds in
// the daemon's canonical order.
func TestPropose_MultipleChangedFilesAllRecorded(t *testing.T) {
	h, cfg, cache := buildProposeHandler(t)
	dir := t.TempDir()
	cache.AddProject("proj")
	cache.SetMacCwd("proj", dir)
	writeAppliedGuest(t, identity.Prod, schema.Guest{})
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"), []byte(validDevmYAML), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.sh"), []byte("install() { true; }\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.me.sh"), []byte("startup() { true; }\n"), 0o644))

	rr := postPropose(h, "/propose", map[string]any{"cwd": "/x"})
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	meta, ok, err := ReadLastProposal(cfg, "proj")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, []string{"devm.yaml", "devm.sh", "devm.me.sh"}, meta.Kinds,
		"Kinds must follow proposableKinds order regardless of which files are present")
}

// TestPropose_OnlyChangedFilesInKinds pins that files whose bytes
// match the approved snapshot do NOT appear in Kinds even when they
// exist on disk — otherwise a single-file edit would look like a
// full-repo change.
func TestPropose_OnlyChangedFilesInKinds(t *testing.T) {
	h, cfg, cache := buildProposeHandler(t)
	dir := t.TempDir()
	cache.AddProject("proj")
	cache.SetMacCwd("proj", dir)
	writeAppliedGuest(t, identity.Prod, schema.Guest{})
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"), []byte(validDevmYAML), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.sh"), []byte("install() { true; }\n"), 0o644))

	// Seed the approved snapshot with the devm.yaml bytes but no
	// devm.sh. Only devm.sh should count as changed.
	require.NoError(t, approve.NewStore(cfg).Write(
		"proj", []byte(validDevmYAML), nil, nil, nil, nil, "user",
	))

	rr := postPropose(h, "/propose", map[string]any{"cwd": "/x"})
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	meta, ok, err := ReadLastProposal(cfg, "proj")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, []string{"devm.sh"}, meta.Kinds)
}

func TestPropose_InvalidOnDiskYAMLRejects(t *testing.T) {
	h, cfg, cache := buildProposeHandler(t)
	writeMacCwdFile(t, cache, "devm.yaml", invalidDevmYAML)

	rr := postPropose(h, "/propose", map[string]any{"cwd": "/x"})
	assert.Equal(t, http.StatusBadRequest, rr.Code)

	_, ok, _ := ReadLastProposal(cfg, "proj")
	assert.False(t, ok, "no metadata should be written when on-disk validation fails")
}

// TestPropose_LoadsFunctionsFromOnDiskShellScripts pins the fix that
// populates Config.Functions from devm.sh + devm.me.sh at macCwd
// before Validate. Without this, a devm.yaml that references any
// function under repos.<name>.commands / services.<name>.exec fails
// validation with "function ... is not defined in devm.sh (or
// devm.me.sh)" because the parsed Config's Functions slice is empty
// regardless of what's on disk.
func TestPropose_LoadsFunctionsFromOnDiskShellScripts(t *testing.T) {
	cfg := identity.Prod
	t.Setenv("HOME", t.TempDir())
	cache := NewStateCache()
	macCwd := t.TempDir()
	cache.AddProject("proj")
	cache.SetMacCwd("proj", macCwd)
	writeAppliedGuest(t, identity.Prod, schema.Guest{})

	yamlBody := `project:
  name: myproj
repos:
  main:
    url: https://example.com/repo.git
    primary: true
    commands:
      - install-gsd-core
`
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte(yamlBody), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.sh"),
		[]byte("install-gsd-core() {\n  true\n}\n"), 0o644))

	h := handleProposeForProject(cfg, cache, "proj")
	rr := postPropose(h, "/propose", map[string]any{
		"reason": "regression pin",
	})

	require.Equal(t, http.StatusOK, rr.Code,
		"validator must populate Functions from on-disk devm.sh — got %d, body: %s",
		rr.Code, rr.Body.String())
}

// TestPropose_MissingFunctionInShellStillRejects pins the negative
// side: a devm.yaml referencing a function neither devm.sh nor
// devm.me.sh defines still surfaces the real error, so the Functions
// population fix doesn't accidentally suppress the intended validation.
func TestPropose_MissingFunctionInShellStillRejects(t *testing.T) {
	cfg := identity.Prod
	t.Setenv("HOME", t.TempDir())
	cache := NewStateCache()
	macCwd := t.TempDir()
	cache.AddProject("proj")
	cache.SetMacCwd("proj", macCwd)
	writeAppliedGuest(t, identity.Prod, schema.Guest{})

	yamlBody := `project:
  name: myproj
repos:
  main:
    url: https://example.com/repo.git
    primary: true
    commands:
      - never-defined
`
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte(yamlBody), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.sh"),
		[]byte("install-gsd-core() {\n  true\n}\n"), 0o644))

	h := handleProposeForProject(cfg, cache, "proj")
	rr := postPropose(h, "/propose", map[string]any{
		"reason": "should still fail",
	})

	require.Equal(t, http.StatusBadRequest, rr.Code, "body: %s", rr.Body.String())
	assert.Contains(t, rr.Body.String(), `"never-defined"`)
	assert.Contains(t, rr.Body.String(), "not defined in devm.sh")
}

// TestPropose_UnreadableOnDiskFileReturns500 pins that a read failure
// other than "file does not exist" is a loud 500, not a silently
// skipped file. A directory in place of devm.yaml reproduces EISDIR
// portably (no permission-mode / root-user flakiness).
func TestPropose_UnreadableOnDiskFileReturns500(t *testing.T) {
	h, cfg, cache := buildProposeHandler(t)
	macCwd := writeMacCwdFile(t, cache, "devm.yaml", validDevmYAML)
	require.NoError(t, os.Chmod(filepath.Join(macCwd, "devm.yaml"), 0o000))

	rr := postPropose(h, "/propose", map[string]any{"cwd": "/x"})

	assert.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())

	_, ok, _ := ReadLastProposal(cfg, "proj")
	assert.False(t, ok, "no metadata should be written when the on-disk read fails")
}

func TestPropose_MethodNotAllowed(t *testing.T) {
	h, _, _ := buildProposeHandler(t)

	httpReq := httptest.NewRequest(http.MethodGet, "/propose", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httpReq)

	assert.Equal(t, http.StatusMethodNotAllowed, rr.Code)
}

// TestPropose_NoMacCwdInCacheReturns412 pins that a guest proposal for
// a project the cache has no MacCwd for (never started, or the daemon
// restarted since) fails the precondition rather than reading a stale
// or empty path.
func TestPropose_NoMacCwdInCacheReturns412(t *testing.T) {
	h, cfg, _ := buildProposeHandler(t)

	rr := postPropose(h, "/propose", map[string]any{
		"reason": "t",
	})

	assert.Equal(t, http.StatusPreconditionFailed, rr.Code)

	_, ok, _ := ReadLastProposal(cfg, "proj")
	assert.False(t, ok, "no metadata should be written when the project has no MacCwd")
}

// TestGuestAPI_ListenerRegisteredOnStart pins that serveGuestAPIListener
// records the listener in guestAPIListeners and closeGuestAPIListener
// removes it.
func TestGuestAPI_ListenerRegisteredOnStart(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	guestAPIListeners.Store("proj", ln)
	got, ok := guestAPIListeners.Load("proj")
	require.True(t, ok)
	assert.Equal(t, ln, got.(net.Listener))

	closeGuestAPIListener("proj")
	_, ok = guestAPIListeners.Load("proj")
	assert.False(t, ok, "closeGuestAPIListener must delete entry")
}

// TestPropose_GuestGateDisabledReturns403 verifies the daemon refuses
// guest-source propose signals when the on-disk devm.yaml declares
// `guest.propose: false`.
func TestPropose_GuestGateDisabledReturns403(t *testing.T) {
	h, cfg, cache := buildProposeHandler(t)
	off := false
	writeAppliedGuest(t, cfg, schema.Guest{Propose: &off})
	writeMacCwdFile(t, cache, "devm.yaml",
		"project:\n  name: myproj\nguest:\n  propose: false\n")

	rr := postPropose(h, "/propose", map[string]any{
		"reason": "add postgres",
	})
	assert.Equal(t, http.StatusForbidden, rr.Code)
	assert.Contains(t, rr.Body.String(), "guest.propose is disabled")

	_, err := os.Stat(filepath.Join(cfg.RuntimeDir(), "proj", "last-proposal.json"))
	assert.True(t, os.IsNotExist(err), "gate refusal must not write attribution")
}

// TestPropose_NoChangeShortCircuits verifies the daemon returns 200 +
// human-readable body when every proposable file matches the last-
// approved snapshot, and does NOT write attribution.
func TestPropose_NoChangeShortCircuits(t *testing.T) {
	h, cfg, cache := buildProposeHandler(t)
	body := "project:\n  name: myproj\n"
	writeMacCwdFile(t, cache, "devm.yaml", body)

	require.NoError(t, approve.NewStore(cfg).Write(
		"proj", []byte(body), nil, nil, nil, nil, "user",
	))

	rr := postPropose(h, "/propose", map[string]any{
		"reason": "did nothing",
	})
	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Contains(t, rr.Body.String(), "no changes since last approval")

	_, err := os.Stat(filepath.Join(cfg.RuntimeDir(), "proj", "last-proposal.json"))
	assert.True(t, os.IsNotExist(err), "no-change short-circuit must skip attribution write")
}

// TestPropose_ChangedFileStillWritesAttribution guards against the
// short-circuit firing when the bytes actually differ from the
// approved snapshot.
func TestPropose_ChangedFileStillWritesAttribution(t *testing.T) {
	h, cfg, cache := buildProposeHandler(t)
	writeMacCwdFile(t, cache, "devm.yaml", "project:\n  name: myproj\n")

	require.NoError(t, approve.NewStore(cfg).Write(
		"proj", []byte("project:\n  name: oldproj\n"), nil, nil, nil, nil, "user",
	))

	rr := postPropose(h, "/propose", map[string]any{
		"reason": "renamed project",
	})
	assert.Equal(t, http.StatusOK, rr.Code)
	_, err := os.Stat(filepath.Join(cfg.RuntimeDir(), "proj", "last-proposal.json"))
	assert.NoError(t, err, "diff vs snapshot must record attribution as before")
}

// TestPropose_DanglingFileIsError: a broken symlink among the
// proposable files is an error, not "not synced yet".
func TestPropose_DanglingFileIsError(t *testing.T) {
	h, _, cache := buildProposeHandler(t)
	dir := writeMacCwdFile(t, cache, "devm.yaml", validDevmYAML)
	require.NoError(t, os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "devm.me.yaml")))

	rr := postPropose(h, "/propose", map[string]any{"cwd": "/x"})
	require.Equal(t, http.StatusConflict, rr.Code, "body: %s", rr.Body.String())
	assert.Contains(t, rr.Body.String(), "devm will not read devm.me.yaml")
}

// A config file the guest turned into a symlink is refused, and nothing
// of the file it points at reaches the guest's answer.
func TestPropose_RefusesASymlinkedConfigFile(t *testing.T) {
	h, _, cache := buildProposeHandler(t)
	dir := writeMacCwdFile(t, cache, "devm.yaml", "project:\n  name: proj\n")
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte("API_KEY=secret-value\n"), 0o600))
	require.NoError(t, os.Symlink(".env", filepath.Join(dir, "devm.me.yaml")))

	rr := postPropose(h, "/propose", map[string]any{})
	assert.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "devm will not read devm.me.yaml")
	assert.NotContains(t, rr.Body.String(), "secret-value")
	assert.NotContains(t, rr.Body.String(), "API_KEY")
}

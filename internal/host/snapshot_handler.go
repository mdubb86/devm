// snapshot_handler runs the per-entry capture / restore / list / prune
// / show / clear calls internal/snapshot defines, for the host's
// snapshot calls (host_snapshot.go) and the guest API's /snapshot/*
// routes. A call checks the entry name against the project's applied
// config, hands off to internal/snapshot and answers what it did.
//
// The guest-API routes are pinned to their listener's project; gdevm
// reads their JSON.
package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectdir"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/snapshot"
	"github.com/mdubb86/devm/internal/wire"
)

// maxSnapshotBodyBytes caps a snapshot request body. All bodies are
// small JSON blobs; 64 KiB is well above any legitimate payload and
// stops a runaway caller from streaming unbounded JSON.
const maxSnapshotBodyBytes = 64 << 10

// captureFn is the test seam for snapshot.Capture. Tests substitute
// it to observe the CaptureConfig a call constructs without actually
// running a backup.
var captureFn = snapshot.Capture

// restoreFn is the test seam for snapshot.Restore. Tests substitute
// it to observe the RestoreConfig a call constructs.
var restoreFn = snapshot.Restore

// createRequest is the JSON body of the guest's POST /snapshot/create.
type createRequest struct {
	Entry  string `json:"entry"`
	Source string `json:"source"`
}

// restoreRequest is the JSON body of the guest's POST /snapshot/restore.
type restoreRequest struct {
	Entry string `json:"entry"`
	TS    string `json:"ts"`
	// Force bypasses the mode/path drift refusal.
	Force bool `json:"force"`
}

// restoreResponse is the JSON body of POST /snapshot/restore's reply.
// Restored distinguishes "archive found and replayed" from "nothing to
// restore yet" — install hooks on first boot see the latter without a
// failure.
type restoreResponse struct {
	Restored bool `json:"restored"`
}

// clearRequest is the JSON body of the guest's POST /snapshot/clear.
type clearRequest struct {
	Entry string `json:"entry"`
}

// clearResponse is the reply body of POST /snapshot/clear.
type clearResponse struct {
	Removed int `json:"removed"`
}

// pruneRequest is the JSON body of the guest's POST /snapshot/prune.
type pruneRequest struct {
	Entry string `json:"entry"`
	Keep  int    `json:"keep"`
}

// pruneResponse is the JSON body of POST /snapshot/prune's reply.
type pruneResponse struct {
	Removed []string `json:"removed"`
}

// validSources are the sources a capture may be labelled with.
// Anything else is a programming error on the caller side; refuse
// loudly rather than silently coercing.
var validSources = map[wire.SnapshotSource]bool{
	wire.SnapshotSourceCLI:        true,
	wire.SnapshotSourceOnStop:     true,
	wire.SnapshotSourceOnTeardown: true,
	wire.SnapshotSourceCron:       true,
}

// guestSnapshotSources is the subset of validSources the guest-API
// listener accepts. on_stop and on_teardown label captures the Mac's
// lifecycle takes, so the guest may not claim them.
var guestSnapshotSources = map[wire.SnapshotSource]bool{
	wire.SnapshotSourceCLI:  true,
	wire.SnapshotSourceCron: true,
}

// snapshotCallError is a snapshot call refused for what it asked or for
// the project's state, with text, the answer the caller is shown:
// guestStatus is the guest API's HTTP status for it, hostCode the
// host's.
type snapshotCallError struct {
	guestStatus int
	hostCode    codes.Code
	text        string
}

func (e *snapshotCallError) Error() string { return e.text }

// badSnapshotRequest refuses a call for what it asked.
func badSnapshotRequest(text string) error {
	return &snapshotCallError{guestStatus: http.StatusBadRequest, hostCode: codes.InvalidArgument, text: text}
}

// entryBusyRefusal refuses a capture or restore of an entry another
// one holds; err is snapshot.ErrEntryBusy. Only a guest's call, which
// never waits for the entry, is refused so: the Mac's calls wait.
func entryBusyRefusal(err error) error {
	return &snapshotCallError{guestStatus: http.StatusConflict, hostCode: codes.FailedPrecondition, text: err.Error()}
}

// driftRefusal refuses a restore whose archive does not match the
// entry's declared mode or path; err is a *snapshot.DriftError. The
// guest API answers it 500, as it always has.
func driftRefusal(err error) error {
	return &snapshotCallError{guestStatus: http.StatusInternalServerError, hostCode: codes.FailedPrecondition, text: err.Error()}
}

// snapshotCalls runs projects' snapshot calls against their applied
// config. A call that fails for any reason but a refusal says in its
// error what it was doing; whoever answers the caller logs it.
type snapshotCalls struct {
	ident identity.Config
	tr    *tart.Tart
}

// appliedConfig returns the config applied to the project's sandbox
// (GuestFacingConfig: the config a start is provisioning, so an
// install() hook can restore, else the provisioned baseline) — the same
// source the guest gates read. The working-copy devm.yaml is never
// read: the guest can write it through the config sync. No record means
// the project was never started on this daemon, and the call is
// refused.
func (c *snapshotCalls) appliedConfig(project string) (*schema.Config, error) {
	applied, err := GuestFacingConfig(c.ident, project)
	if err != nil {
		return nil, fmt.Errorf("read applied config for %s: %w", project, err)
	}
	if applied == nil {
		return nil, &snapshotCallError{
			guestStatus: http.StatusPreconditionFailed,
			hostCode:    codes.FailedPrecondition,
			text:        fmt.Sprintf("project %q has no applied config recorded; run `devm start` on the Mac", project),
		}
	}
	return applied, nil
}

// checkSnapshotEntryName refuses an entry that is empty or is not a
// valid snapshot name — the name becomes a directory under the runtime
// dir, so this runs before any path is built from it.
func checkSnapshotEntryName(entry string) error {
	if entry == "" {
		return badSnapshotRequest("entry is required")
	}
	if err := schema.CheckSnapshotName(entry); err != nil {
		return badSnapshotRequest(err.Error())
	}
	return nil
}

// checkSnapshotTS refuses a ts that is set and is not a snapshot
// timestamp — ts becomes part of an archive path. Empty means latest.
func checkSnapshotTS(ts string) error {
	if ts == "" {
		return nil
	}
	if err := snapshot.CheckTS(ts); err != nil {
		return badSnapshotRequest(err.Error())
	}
	return nil
}

// checkDeclaredEntry refuses an entry cfg.Snapshots does not declare.
func checkDeclaredEntry(cfg *schema.Config, entry string) error {
	if err := checkSnapshotEntryName(entry); err != nil {
		return err
	}
	if _, ok := cfg.Snapshots.Get(entry); !ok {
		return &snapshotCallError{
			guestStatus: http.StatusBadRequest,
			hostCode:    codes.FailedPrecondition,
			text:        fmt.Sprintf("entry %q is not declared in devm.yaml snapshots:", entry),
		}
	}
	return nil
}

// resolveKeep returns the effective keep count for a pruning
// post-capture: the request's explicit value if set, otherwise the
// entry's declared `keep` field, or zero if neither is set (meaning
// "do not prune").
func resolveKeep(cfg *schema.Config, entry string) int {
	snap, ok := cfg.Snapshots.Get(entry)
	if !ok || snap.Keep == nil {
		return 0
	}
	return *snap.Keep
}

// resolvePhaseTimeouts returns the (pre, step, post) deadlines for one
// snapshot entry, falling back to the schema's documented defaults for
// any phase the yaml did not set. Validate has already confirmed any
// declared value parses as a Go duration.
func resolvePhaseTimeouts(cfg *schema.Config, entry string) (pre, step, post time.Duration) {
	pre = schema.DefaultPreTimeout
	step = schema.DefaultStepTimeout
	post = schema.DefaultPostTimeout
	snap, ok := cfg.Snapshots.Get(entry)
	if !ok || snap.Timeout == nil {
		return
	}
	if d, ok := snap.Timeout.PreDuration(); ok {
		pre = d
	}
	if d, ok := snap.Timeout.StepDuration(); ok {
		step = d
	}
	if d, ok := snap.Timeout.PostDuration(); ok {
		post = d
	}
	return
}

// create captures project's entry, labelled src. A guest's capture
// (fromGuest) may only be labelled cli or cron, and never queues behind
// another capture or restore of the entry.
func (c *snapshotCalls) create(ctx context.Context, project, entry string, src wire.SnapshotSource, fromGuest bool) (snapshot.Meta, error) {
	if !validSources[src] {
		return snapshot.Meta{}, badSnapshotRequest(fmt.Sprintf("invalid source %q", src))
	}
	if fromGuest && !guestSnapshotSources[src] {
		return snapshot.Meta{}, badSnapshotRequest(
			fmt.Sprintf("source %q is not accepted from the guest — it labels a capture the Mac's stop or teardown took", src))
	}
	scfg, err := c.appliedConfig(project)
	if err != nil {
		return snapshot.Meta{}, err
	}
	if err := checkDeclaredEntry(scfg, entry); err != nil {
		return snapshot.Meta{}, err
	}
	meta, err := captureFn(ctx, captureConfig(c.ident, c.tr, project, scfg, entry, src, fromGuest))
	if errors.Is(err, snapshot.ErrEntryBusy) {
		return snapshot.Meta{}, entryBusyRefusal(err)
	}
	if err != nil {
		return snapshot.Meta{}, fmt.Errorf("create project=%s entry=%s: %w", project, entry, err)
	}
	daemonlog.Infof(ctx, "snapshot: create: project=%s entry=%s ts=%s size=%d", project, entry, meta.TS, meta.SizeBytes)
	return meta, nil
}

// captureConfig is how a capture of project's entry, declared in scfg,
// from src runs. noWait refuses rather than queues behind another
// capture or restore of the entry.
func captureConfig(cfg identity.Config, tr *tart.Tart, project string, scfg *schema.Config, entry string, src wire.SnapshotSource, noWait bool) snapshot.CaptureConfig {
	snap, _ := scfg.Snapshots.Get(entry)
	pre, step, post := resolvePhaseTimeouts(scfg, entry)
	capCfg := snapshot.CaptureConfig{
		Ident:       cfg,
		ProjectID:   project,
		EntryName:   entry,
		Source:      src,
		NoWait:      noWait,
		HookRunner:  newHookRunnerFn(tr, project),
		Keep:        resolveKeep(scfg, entry),
		PreTimeout:  pre,
		StepTimeout: step,
		PostTimeout: post,
	}
	if snap.Path != nil {
		capCfg.Path = snap.Path
		capCfg.TarRunner = newTarRunnerFn(tr, project)
	}
	return capCfg
}

// restore replays project's entry from the archive at ts, the latest
// when empty, and reports whether there was one. force replays it
// though its mode or path differs from the entry's. A guest's restore
// (fromGuest) never queues behind another capture or restore of the
// entry.
func (c *snapshotCalls) restore(ctx context.Context, project, entry, ts string, force, fromGuest bool) (bool, error) {
	if err := checkSnapshotTS(ts); err != nil {
		return false, err
	}
	scfg, err := c.appliedConfig(project)
	if err != nil {
		return false, err
	}
	if err := checkDeclaredEntry(scfg, entry); err != nil {
		return false, err
	}
	snap, _ := scfg.Snapshots.Get(entry)
	pre, step, post := resolvePhaseTimeouts(scfg, entry)
	rcfg := snapshot.RestoreConfig{
		Ident:       c.ident,
		ProjectID:   project,
		EntryName:   entry,
		TS:          ts,
		HookRunner:  newHookRunnerFn(c.tr, project),
		Entries:     scfg.Snapshots,
		Force:       force,
		NoWait:      fromGuest,
		PreTimeout:  pre,
		StepTimeout: step,
		PostTimeout: post,
	}
	if snap.Path != nil {
		rcfg.Path = snap.Path
		rcfg.TarRunner = newTarRunnerFn(c.tr, project)
	}
	restored, err := restoreFn(ctx, rcfg)
	var drift *snapshot.DriftError
	switch {
	case errors.Is(err, snapshot.ErrEntryBusy):
		return false, entryBusyRefusal(err)
	case errors.As(err, &drift):
		return false, driftRefusal(err)
	case err != nil:
		return false, fmt.Errorf("restore project=%s entry=%s ts=%q: %w", project, entry, ts, err)
	}
	if restored {
		daemonlog.Infof(ctx, "snapshot: restore: project=%s entry=%s ts=%q", project, entry, ts)
	} else {
		daemonlog.Infof(ctx, "snapshot: restore: project=%s entry=%s nothing to restore", project, entry)
	}
	return restored, nil
}

// list returns every archive of project's entry, or with entry empty
// each declared entry's latest archive and the orphans; newest first.
func (c *snapshotCalls) list(project, entry string) ([]snapshot.Meta, error) {
	scfg, err := c.appliedConfig(project)
	if err != nil {
		return nil, err
	}
	metas := []snapshot.Meta{}
	if entry != "" {
		if err := checkDeclaredEntry(scfg, entry); err != nil {
			return nil, err
		}
		got, err := listEntry(c.ident, project, entry)
		if err != nil {
			return nil, fmt.Errorf("list project=%s entry=%s: %w", project, entry, err)
		}
		metas = append(metas, got...)
	} else {
		for _, name := range scfg.Snapshots.Order {
			m, err := latestMeta(c.ident, project, name)
			if err != nil {
				return nil, fmt.Errorf("list latest project=%s entry=%s: %w", project, name, err)
			}
			if m == nil {
				continue
			}
			metas = append(metas, *m)
		}
		orphans, err := discoverOrphans(c.ident, project, declaredSnapshotNames(scfg))
		if err != nil {
			return nil, fmt.Errorf("list orphans project=%s: %w", project, err)
		}
		metas = append(metas, orphans...)
	}
	sort.Slice(metas, func(i, j int) bool { return metas[i].TS > metas[j].TS })
	return metas, nil
}

// prune removes all but the newest keep archives of project's entry,
// and returns the stamps it removed.
func (c *snapshotCalls) prune(ctx context.Context, project, entry string, keep int) ([]string, error) {
	if keep <= 0 {
		return nil, badSnapshotRequest(fmt.Sprintf("keep must be positive, got %d", keep))
	}
	scfg, err := c.appliedConfig(project)
	if err != nil {
		return nil, err
	}
	if err := checkDeclaredEntry(scfg, entry); err != nil {
		return nil, err
	}
	dir, err := snapshot.EntryDir(c.ident, project, entry)
	if err != nil {
		return nil, badSnapshotRequest(err.Error())
	}
	removed, err := snapshot.Prune(dir, keep)
	if err != nil {
		return nil, fmt.Errorf("prune project=%s entry=%s keep=%d: %w", project, entry, keep, err)
	}
	if removed == nil {
		removed = []string{}
	}
	daemonlog.Infof(ctx, "snapshot: prune: project=%s entry=%s keep=%d removed=%d", project, entry, keep, len(removed))
	return removed, nil
}

// show returns the meta of project's entry's archive at ts, the latest
// when empty.
func (c *snapshotCalls) show(project, entry, ts string) (snapshot.Meta, error) {
	scfg, err := c.appliedConfig(project)
	if err != nil {
		return snapshot.Meta{}, err
	}
	if err := checkDeclaredEntry(scfg, entry); err != nil {
		return snapshot.Meta{}, err
	}
	dir, err := snapshot.EntryDir(c.ident, project, entry)
	if err != nil {
		return snapshot.Meta{}, badSnapshotRequest(err.Error())
	}
	if err := checkSnapshotTS(ts); err != nil {
		return snapshot.Meta{}, err
	}
	if ts == "" {
		latest, err := snapshot.LatestTS(dir)
		if err != nil {
			return snapshot.Meta{}, fmt.Errorf("show latest project=%s entry=%s: %w", project, entry, err)
		}
		if latest == "" {
			return snapshot.Meta{}, &snapshotCallError{
				guestStatus: http.StatusNotFound,
				hostCode:    codes.NotFound,
				text:        fmt.Sprintf("no archive for entry %q", entry),
			}
		}
		ts = latest
	}
	meta, err := snapshot.ReadMeta(dir, ts)
	if err != nil {
		return snapshot.Meta{}, fmt.Errorf("show project=%s entry=%s ts=%s: %w", project, entry, ts, err)
	}
	// ReadMeta returns {Source: unknown} on a missing sidecar, even
	// when the archive is also absent — distinguish here.
	if meta.TS == "" {
		meta.TS = ts
	}
	return meta, nil
}

// clear removes every archive and sidecar under project's entry's
// directory, and returns how many archives it removed. Unlike the other
// calls, the entry need not be declared: the operator explicitly wants
// to clean up archives for an entry that may have been removed from
// devm.yaml (orphaned by a rename or deletion). Refusing on the yaml
// declaration would leave orphans unreachable without hand-editing the
// filesystem. The name must still be a valid snapshot name, so the
// delete can only ever reach that entry's own directory.
func (c *snapshotCalls) clear(ctx context.Context, project, entry string) (int, error) {
	if err := checkSnapshotEntryName(entry); err != nil {
		return 0, err
	}
	// A project with no applied config is refused like on every other
	// call.
	if _, err := c.appliedConfig(project); err != nil {
		return 0, err
	}
	removed, err := snapshot.Clear(c.ident, project, entry)
	if err != nil {
		return 0, fmt.Errorf("clear project=%s entry=%s: %w", project, entry, err)
	}
	daemonlog.Infof(ctx, "snapshot: clear: project=%s entry=%s removed=%d", project, entry, removed)
	return removed, nil
}

// writeSnapshotError sends an {"error": "..."} JSON body with the
// given status code.
func writeSnapshotError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// writeSnapshotCallError answers a guest call's failure: a refusal with
// its status, anything else as the daemon's own failure, logged.
func writeSnapshotCallError(ctx context.Context, w http.ResponseWriter, err error) {
	var refused *snapshotCallError
	if errors.As(err, &refused) {
		writeSnapshotError(w, refused.guestStatus, refused.text)
		return
	}
	daemonlog.Errorf(ctx, "snapshot: %v", err)
	writeSnapshotError(w, http.StatusInternalServerError, err.Error())
}

// writeSnapshotJSON sends 200 with body as JSON.
func writeSnapshotJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(body)
}

// decodeJSONBody reads w's body (capped) into dst. On decode failure
// writes a 400 error body and returns false — callers stop on false.
func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxSnapshotBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		writeSnapshotError(w, http.StatusBadRequest, fmt.Sprintf("decode body: %v", err))
		return false
	}
	return true
}

// registerSnapshotRoutes mounts the six guest-API snapshot routes on
// mux, for project's guest.
func registerSnapshotRoutes(mux *http.ServeMux, calls *snapshotCalls, project string) {
	mux.HandleFunc("/snapshot/create", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeSnapshotError(w, http.StatusMethodNotAllowed, "POST only")
			return
		}
		var req createRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		meta, err := calls.create(r.Context(), project, req.Entry, wire.SnapshotSource(req.Source), true)
		if err != nil {
			writeSnapshotCallError(r.Context(), w, err)
			return
		}
		writeSnapshotJSON(w, meta)
	})
	// A guest restore is not refused while a start runs: install hooks
	// restore their data from inside the start.
	mux.HandleFunc("/snapshot/restore", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeSnapshotError(w, http.StatusMethodNotAllowed, "POST only")
			return
		}
		var req restoreRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		restored, err := calls.restore(r.Context(), project, req.Entry, req.TS, req.Force, true)
		if err != nil {
			writeSnapshotCallError(r.Context(), w, err)
			return
		}
		writeSnapshotJSON(w, restoreResponse{Restored: restored})
	})
	mux.HandleFunc("/snapshot/list", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeSnapshotError(w, http.StatusMethodNotAllowed, "GET only")
			return
		}
		metas, err := calls.list(project, r.URL.Query().Get("entry"))
		if err != nil {
			writeSnapshotCallError(r.Context(), w, err)
			return
		}
		writeSnapshotJSON(w, metas)
	})
	mux.HandleFunc("/snapshot/prune", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeSnapshotError(w, http.StatusMethodNotAllowed, "POST only")
			return
		}
		var req pruneRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		removed, err := calls.prune(r.Context(), project, req.Entry, req.Keep)
		if err != nil {
			writeSnapshotCallError(r.Context(), w, err)
			return
		}
		writeSnapshotJSON(w, pruneResponse{Removed: removed})
	})
	mux.HandleFunc("/snapshot/show", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeSnapshotError(w, http.StatusMethodNotAllowed, "GET only")
			return
		}
		meta, err := calls.show(project, r.URL.Query().Get("entry"), r.URL.Query().Get("ts"))
		if err != nil {
			writeSnapshotCallError(r.Context(), w, err)
			return
		}
		writeSnapshotJSON(w, meta)
	})
	mux.HandleFunc("/snapshot/clear", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeSnapshotError(w, http.StatusMethodNotAllowed, "POST only")
			return
		}
		var req clearRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}
		removed, err := calls.clear(r.Context(), project, req.Entry)
		if err != nil {
			writeSnapshotCallError(r.Context(), w, err)
			return
		}
		writeSnapshotJSON(w, clearResponse{Removed: removed})
	})
}

// listEntry returns every archive's Meta under one entry's directory,
// each decoded through ReadMeta. Archive-without-sidecar entries get
// Source=unknown but still appear so operators see the bytes they can
// restore.
func listEntry(cfg identity.Config, projectID, entry string) ([]snapshot.Meta, error) {
	dir, err := snapshot.EntryDir(cfg, projectID, entry)
	if err != nil {
		return nil, err
	}
	stamps, err := snapshot.ListTimestamps(dir)
	if err != nil {
		return nil, err
	}
	out := make([]snapshot.Meta, 0, len(stamps))
	for _, ts := range stamps {
		m, err := snapshot.ReadMeta(dir, ts)
		if err != nil {
			return nil, err
		}
		if m.TS == "" {
			m.TS = ts
		}
		out = append(out, m)
	}
	return out, nil
}

// discoverDeclaredOrphans is discoverOrphans against the entries the
// snapshot calls honour (GuestFacingConfig), so reconcile, status and
// the snapshot list agree on what is orphaned. A project with no applied
// config has nothing declared to compare against: (nil, nil).
func discoverDeclaredOrphans(cfg identity.Config, projectID string) ([]snapshot.Meta, error) {
	applied, err := GuestFacingConfig(cfg, projectID)
	if err != nil || applied == nil {
		return nil, err
	}
	return discoverOrphans(cfg, projectID, declaredSnapshotNames(applied))
}

// declaredSnapshotNames is the set of entry names c declares.
func declaredSnapshotNames(c *schema.Config) map[string]bool {
	declared := make(map[string]bool, len(c.Snapshots.Order))
	for _, name := range c.Snapshots.Order {
		declared[name] = true
	}
	return declared
}

// discoverOrphans scans the project's snapshots directory for entry
// dirs whose names are not in `declared` (yaml's current snapshots:
// order). For each orphan, it returns a Meta with Orphan=true and
// ArchiveName set to the entry name; other fields are filled from the
// latest sidecar on disk when one exists, so operators see what bytes
// are still restorable. A missing root dir is not an error — a project
// that has never captured anything has nothing to orphan. Reconcile
// and status surface the same orphan set the snapshot list returns
// through it.
func discoverOrphans(cfg identity.Config, projectID string, declared map[string]bool) ([]snapshot.Meta, error) {
	root := filepath.Join(cfg.RuntimeDir(), projectID, projectdir.Snapshots)
	ents, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read snapshots root %s: %w", root, err)
	}
	// The Mac's default filesystem ignores case, so a declared name
	// matches its directory in any case.
	declaredFolded := make(map[string]bool, len(declared))
	for name := range declared {
		declaredFolded[strings.ToLower(name)] = true
	}
	var out []snapshot.Meta
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if declaredFolded[strings.ToLower(name)] {
			continue
		}
		if schema.CheckSnapshotName(name) != nil {
			// Not a name devm can build a path from: report it, unread,
			// for removal by hand.
			out = append(out, snapshot.Meta{ArchiveName: name, Orphan: true, InvalidName: true})
			continue
		}
		m, err := latestMeta(cfg, projectID, name)
		if err != nil {
			return nil, err
		}
		if m == nil {
			m = &snapshot.Meta{}
		}
		m.ArchiveName = name
		m.Orphan = true
		out = append(out, *m)
	}
	return out, nil
}

// latestMeta returns the Meta for <dir>/latest, or nil if no archive
// exists for the entry.
func latestMeta(cfg identity.Config, projectID, entry string) (*snapshot.Meta, error) {
	dir, err := snapshot.EntryDir(cfg, projectID, entry)
	if err != nil {
		return nil, err
	}
	ts, err := snapshot.LatestTS(dir)
	if err != nil {
		return nil, err
	}
	if ts == "" {
		return nil, nil
	}
	m, err := snapshot.ReadMeta(dir, ts)
	if err != nil {
		return nil, err
	}
	if m.TS == "" {
		m.TS = ts
	}
	return &m, nil
}

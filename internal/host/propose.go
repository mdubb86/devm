// propose is the daemon-side entry point for "propose" requests — a
// signal that <macCwd>/<kind> changed, carrying attribution only. The
// actual bytes reach the daemon through the project's mutagen sync
// session (see devm.yaml/devm.me.yaml sync setup in vm.go); this
// handler never reads or writes the config file itself. It optionally
// re-validates the file already on disk at <macCwd>/<kind> (macCwd
// resolved from the state cache's ProjectRow) — schema.CheckUnknownKeys
// + a strict (KnownFields) decode + schema.Config.Validate, the same
// checks internal/config.Load applies to devm.yaml — and always
// records attribution to <RuntimeDir>/<projectID>/last-proposal.json.
// The Approve gate (Piece 1) fires on the next gated command as if a
// human had edited the file.
//
// Two callers share the recorder below (recordProposal), each passing
// the source it stands for — the request never names one:
//
//   - A per-project HTTP listener (spawned at startVM) serves
//     POST /propose for the guest. Softnet forwards guest TCP
//     192.168.127.1:81 to this listener — see internal/softnet/egress.go's
//     Propose branch and ProjectOps.startVM.
//   - The host call Propose (host_vm.go) serves the Mac CLI.
package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"gopkg.in/yaml.v3"
)

// maxProposeBodyBytes caps a propose request body. Bodies are
// metadata-only JSON now that bytes flow through mutagen sync; 1 MiB
// is generous headroom against a runaway or malicious caller.
const maxProposeBodyBytes = 1 << 20 // 1 MiB

// proposeRequest carries attribution only. Which side issued the
// signal is never read from the body: it is fixed by the caller that
// received the request (see proposeSource).
type proposeRequest struct {
	Cwd    string `json:"cwd"`
	Branch string `json:"branch"`
	Reason string `json:"reason"`
}

// proposeSource is the side a proposal came from, decided by the
// caller: the per-project guest-API listener is the guest, the host call
// the CLI reaches over the daemon's user-permission-gated Unix socket is
// the Mac.
type proposeSource string

const (
	proposeFromGuest proposeSource = "guest"
	proposeFromMac   proposeSource = "mac"
)

// proposableKinds is the ordered list of files a proposal can attribute
// to. The daemon scans every one against its last-approved snapshot on
// each propose call — the caller does not name a file.
var proposableKinds = []string{"devm.yaml", "devm.me.yaml", "devm.sh", "devm.me.sh"}

// recordProposal scans every proposable file at the project's macCwd
// (resolved from cache) against the last-approved snapshot. Files that
// diverged are attributed on last-proposal.json via WriteLastProposal;
// nothing to attribute means "no changes since last approval". If
// devm.yaml is among the changed files it's validated first — a
// malformed devm.yaml surfaces as a 400 that names the file and error,
// even when other files also changed. Missing files (mutagen sync
// hasn't landed them) are simply not in the changed set — the signal
// still records for whatever HAS landed. Returns the HTTP status +
// body callers should write, and any internal (non-4xx) error for the
// caller to log.
func recordProposal(ctx context.Context, cfg identity.Config, cache *StateCache, projectName string, source proposeSource, req proposeRequest) (statusCode int, body string, err error) {
	row, _ := cache.ProjectRow(projectName)
	macCwd := row.MacCwd
	if macCwd == "" && source == proposeFromMac && req.Cwd != "" {
		// Mac-side propose may run before startVM (the cache's
		// MacCwd is empty until then). The CLI walked up cwd to find
		// devm.yaml and passes that path in req.Cwd — trust it. The
		// Unix socket is user-permission gated, so this isn't
		// arbitrary network input. A guest's req.Cwd is a guest path
		// and attribution only.
		macCwd = req.Cwd
	}
	if macCwd == "" {
		return http.StatusPreconditionFailed,
			fmt.Sprintf("propose: project %q not started; run `devm start` from its directory first", projectName),
			nil
	}

	// Guest-source propose is gated by `guest.propose:` in the applied
	// config. Refuse with 403 if the gate is off or the applied config
	// cannot be loaded to check it — same behavior regardless of which
	// files the scan below finds to be changed.
	if source == proposeFromGuest {
		applied, gerr := loadGuestGates(cfg, projectName)
		if gerr != nil {
			return http.StatusForbidden, guestGateUnreadableMsg("propose", gerr),
				fmt.Errorf("guest.propose gate for %s: refusing, applied config unreadable: %w", projectName, gerr)
		}
		if !applied.GuestProposeAllowed() {
			return http.StatusForbidden,
				"propose: guest.propose is disabled in the applied devm.yaml — the Mac side is not accepting proposal signals from the guest",
				nil
		}
	}

	// Load the on-disk bytes for each kind once. A file missing from
	// the sync isn't an error — it just can't be in the changed set.
	onDisk := make(map[string][]byte, len(proposableKinds))
	for _, kind := range proposableKinds {
		b, present, readErr := config.ReadOptional(filepath.Join(macCwd, kind))
		switch {
		case errors.Is(readErr, config.ErrRefusedConfigFile):
			// The message names the Mac path; the guest gets the file's
			// name only.
			return http.StatusConflict, fmt.Sprintf("propose: devm will not read %s (not a regular file, or over %d bytes); replace it", kind, config.MaxConfigFileBytes), nil
		case readErr != nil:
			return http.StatusInternalServerError,
				fmt.Sprintf("propose: read on-disk %s: %v", kind, readErr),
				fmt.Errorf("propose: read on-disk %s for %s: %w", kind, projectName, readErr)
		case present:
			onDisk[kind] = b
		default:
			// Not on disk yet — sync may not have landed. Skip it
			// silently; the signal still records any other changes.
		}
	}

	// Validate devm.yaml eagerly if it's present, whether or not it
	// ends up in the changed set. A schema-invalid devm.yaml is worth
	// surfacing on every propose call — a change elsewhere doesn't
	// excuse a broken yaml.
	if yamlBytes, ok := onDisk["devm.yaml"]; ok {
		if verr := schema.CheckUnknownKeys(yamlBytes); verr != nil {
			return http.StatusBadRequest, fmt.Sprintf("propose: devm.yaml: %v", verr), nil
		}
		var parsed schema.Config
		if verr := yamlDecodeStrict(yamlBytes, &parsed); verr != nil {
			return http.StatusBadRequest, fmt.Sprintf("propose: devm.yaml parse: %v", verr), nil
		}
		// Populate Functions from on-disk devm.sh + devm.me.sh before
		// Validate — otherwise validateFunctionReferences sees an
		// empty set and rejects every repos.<name>.commands /
		// services.<name>.exec entry as "not defined in devm.sh".
		// Matches config.Load's ordering (funcs then Validate).
		funcs, ferr := config.LoadFunctions(macCwd)
		if ferr != nil {
			return http.StatusInternalServerError, fmt.Sprintf("propose: load functions: %v", ferr),
				fmt.Errorf("propose: load functions for %s: %w", projectName, ferr)
		}
		parsed.Functions = funcs
		if verr := parsed.Validate(); verr != nil {
			return http.StatusBadRequest, fmt.Sprintf("propose: devm.yaml validate: %v", verr), nil
		}
	}

	// Diff each on-disk file against the approved snapshot. Kinds
	// that diverged make up the attribution set.
	changed := make([]string, 0, len(proposableKinds))
	for _, kind := range proposableKinds {
		bytesOnDisk, ok := onDisk[kind]
		if !ok {
			continue
		}
		same, err := onDiskMatchesApprovedSnapshot(cfg, projectName, kind, bytesOnDisk)
		if err != nil {
			return http.StatusInternalServerError,
				fmt.Sprintf("propose: compare %s to approved snapshot: %v", kind, err),
				fmt.Errorf("propose: compare %s for %s: %w", kind, projectName, err)
		}
		if !same {
			changed = append(changed, kind)
		}
	}

	if len(changed) == 0 {
		return http.StatusOK, "propose: no changes since last approval — nothing to review\n", nil
	}

	if werr := WriteLastProposal(cfg, projectName, ProposalMetadata{
		Cwd:       req.Cwd,
		Branch:    req.Branch,
		Reason:    req.Reason,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Source:    string(source),
		Kinds:     changed,
	}); werr != nil {
		return http.StatusInternalServerError, fmt.Sprintf("propose: metadata: %v", werr),
			fmt.Errorf("propose: metadata for %s: %w", projectName, werr)
	}
	daemonlog.Infof(ctx, "propose: %s: recorded a proposal from the %s (changed: %s)", projectName, source, strings.Join(changed, ", "))

	return http.StatusOK, fmt.Sprintf("propose: recorded — changed: %s; approve it on the Mac with `devm approve`\n", strings.Join(changed, ", ")), nil
}

// onDiskMatchesApprovedSnapshot reports whether the on-disk bytes for
// kind match the same-kind bytes in the project's last-approved
// snapshot. Returns false when no snapshot exists yet (first-run
// projects always have "changes to review" until the first approve).
func onDiskMatchesApprovedSnapshot(cfg identity.Config, projectName, kind string, onDisk []byte) (bool, error) {
	snap, hasSnap, err := approve.NewStore(cfg).Read(projectName)
	if err != nil {
		return false, err
	}
	if !hasSnap {
		return false, nil
	}
	var stored []byte
	switch kind {
	case "devm.yaml":
		stored = snap.DevmYAML
	case "devm.me.yaml":
		stored = snap.MeYAML
	case "devm.sh":
		stored = snap.DevmSH
	case "devm.me.sh":
		stored = snap.DevmMeSH
	default:
		return false, nil
	}
	return bytes.Equal(onDisk, stored), nil
}

// yamlDecodeStrict runs yaml.v3 with KnownFields(true) so any unknown
// key — top-level or nested — hard-fails with a yaml-native error.
// Mirrors internal/config/load.go's strictDecode; not shared because
// that one is unexported in a different package.
func yamlDecodeStrict(data []byte, into any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	return dec.Decode(into)
}

// decodeProposeBody reads r's body (capped at maxProposeBodyBytes)
// into a proposeRequest, writing a 400 to w on failure. The bool
// return reports whether decoding succeeded — callers stop on false.
func decodeProposeBody(w http.ResponseWriter, r *http.Request) (proposeRequest, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxProposeBodyBytes)
	var req proposeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("propose: decode body: %v", err), http.StatusBadRequest)
		return proposeRequest{}, false
	}
	return req, true
}

// writeProposalResult applies recordProposal's outcome to w, logging
// any internal error through daemonlog.Errorf first.
func writeProposalResult(ctx context.Context, w http.ResponseWriter, statusCode int, body string, err error) {
	if err != nil {
		daemonlog.Errorf(ctx, "host: %v", err)
	}
	switch statusCode {
	case http.StatusOK:
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(statusCode)
		_, _ = w.Write([]byte(body))
	default:
		http.Error(w, body, statusCode)
	}
}

// handleProposeForProject returns the per-project POST /propose
// handler serving the guest side. Route registered by vm.go's
// startVM wiring, on the project's softnet listener.
func handleProposeForProject(cfg identity.Config, cache *StateCache, projectName string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "propose: POST only", http.StatusMethodNotAllowed)
			return
		}
		req, ok := decodeProposeBody(w, r)
		if !ok {
			return
		}
		statusCode, body, err := recordProposal(r.Context(), cfg, cache, projectName, proposeFromGuest, req)
		writeProposalResult(r.Context(), w, statusCode, body, err)
	})
}

// guestAPIListeners tracks each running project's per-project guest-API
// HTTP listener so stopVM can close it by project name.
var guestAPIListeners sync.Map // projectName -> net.Listener

// serveGuestAPIListener runs a minimal HTTP server on ln that
// dispatches every guest-originated devm → Mac call. Softnet forwards
// guest TCP 192.168.127.1:81 to this listener; the endpoint path
// selects the handler:
//   - POST /pop                 — open a file on the Mac (filestash
//     URL, or the preview server for HTML files).
//   - POST /resolve             — translate a guest path to its
//     Mac-side mirror path.
//   - POST /propose             — edit signal.
//   - POST /passthrough         — passthrough-window request pending
//     human approval.
//   - POST /refresh-bundle      — devm upgrade: rebuild and re-ship
//     the provisioning bundle.
//   - GET  /recipes/list        — list recipes from rc, the daemon's
//     recipes cache.
//   - GET  /recipes/get         — fetch one recipe body by name.
//   - GET  /recipes/asset/ls    — list a recipe's asset files.
//   - GET  /recipes/asset/get   — fetch one asset's raw bytes.
func serveGuestAPIListener(ln net.Listener, cfg identity.Config, cache *StateCache, tr *tart.Tart, locks *ProjectLocks, starts *StartStopRegistry, rc *recipesCache, pops *popRequests, projectName string) {
	// The listener lives as long as the project's VM, past the call
	// that bound it; every request on it is about projectName.
	ctx := daemonlog.WithProject(context.Background(), projectName)
	mux := http.NewServeMux()
	mux.HandleFunc("/pop", func(w http.ResponseWriter, r *http.Request) {
		handlePop(w, r, cfg, pops, projectName)
	})
	mux.HandleFunc("/resolve", func(w http.ResponseWriter, r *http.Request) {
		handleResolve(w, r, cfg, projectName)
	})
	mux.Handle("/propose", handleProposeForProject(cfg, cache, projectName))
	mux.Handle("/passthrough", handlePassthroughRequestForProject(cfg, cache, projectName))
	mux.Handle("/refresh-bundle", handleRefreshBundleForProject(cfg, cache, tr, locks, starts, projectName))
	registerRecipesRoutes(mux, rc.open)
	registerSnapshotRoutes(mux, &snapshotCalls{ident: cfg, tr: tr}, projectName)
	srv := newGuestAPIServer(ctx, mux, guestAPIDefaultTimeouts)
	srv.ErrorLog = route.NewErrorLog("guest-api "+projectName, projectName)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
		daemonlog.Errorf(ctx, "host: guest-api: listener for %s exited: %v", projectName, err)
	}
}

// closeGuestAPIListener closes and forgets projectName's guest-API
// listener, if any. Called from stopVM teardown.
func closeGuestAPIListener(projectName string) {
	if v, ok := guestAPIListeners.LoadAndDelete(projectName); ok {
		if ln, ok := v.(net.Listener); ok {
			ln.Close()
		}
	}
}

// propose records the Mac's `devm propose`: it scans the project's
// config files at <macCwd> against the last-approved snapshot,
// validates devm.yaml with the same checks internal/config.Load
// applies (schema.CheckUnknownKeys, a strict decode,
// schema.Config.Validate), and writes the changed files' attribution to
// <RuntimeDir>/<projectID>/last-proposal.json. It never writes a config
// file. The Approve gate fires on the next gated command as if a human
// had edited the file. The host call Propose (host_vm.go) is its one
// caller.
//
// The file also holds the per-project guest-API listener
// (serveGuestAPIListener).
package host

import (
	"bytes"
	"context"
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
	"github.com/mdubb86/devm/internal/render"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"gopkg.in/yaml.v3"
)

// proposeRequest is the attribution a proposal records.
type proposeRequest struct {
	Cwd    string `json:"cwd"`
	Branch string `json:"branch"`
	Reason string `json:"reason"`
}

// recordProposal scans every config file (render.ConfigFileNames) at the
// project's macCwd (resolved from cache) against the last-approved
// snapshot. Files that diverged are attributed on last-proposal.json
// via WriteLastProposal; nothing to attribute means "no changes since
// last approval". If devm.yaml is among the changed files it's
// validated first — a malformed devm.yaml surfaces as a 400 that names
// the file and error, even when other files also changed. A missing
// file is not in the changed set. Returns the HTTP status + body
// callers should write, and any internal (non-4xx) error for the
// caller to log.
func recordProposal(ctx context.Context, cfg identity.Config, cache *StateCache, projectName string, req proposeRequest) (statusCode int, body string, err error) {
	row, _ := cache.ProjectRow(projectName)
	macCwd := row.MacCwd
	if macCwd == "" && req.Cwd != "" {
		// Propose may run before startVM (the cache's MacCwd is empty
		// until then). The CLI walked up cwd to find devm.yaml and
		// passes that path in req.Cwd — trust it. The Unix socket is
		// user-permission gated, so this isn't arbitrary network input.
		macCwd = req.Cwd
	}
	if macCwd == "" {
		return http.StatusPreconditionFailed,
			fmt.Sprintf("propose: project %q not started; run `devm start` from its directory first", projectName),
			nil
	}

	// Load the on-disk bytes for each kind once. A missing file isn't
	// an error — it just can't be in the changed set.
	onDisk := make(map[string][]byte, len(render.ConfigFileNames))
	for _, kind := range render.ConfigFileNames {
		b, present, readErr := config.ReadOptional(filepath.Join(macCwd, kind))
		switch {
		case errors.Is(readErr, config.ErrRefusedConfigFile):
			// The error names the full path; the answer names the file.
			return http.StatusConflict, fmt.Sprintf("propose: devm will not read %s (not a regular file, or over %d bytes); replace it", kind, config.MaxConfigFileBytes), nil
		case readErr != nil:
			return http.StatusInternalServerError,
				fmt.Sprintf("propose: read on-disk %s: %v", kind, readErr),
				fmt.Errorf("propose: read on-disk %s for %s: %w", kind, projectName, readErr)
		case present:
			onDisk[kind] = b
		default:
			// An optional file the project does not have.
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
	changed := make([]string, 0, len(render.ConfigFileNames))
	for _, kind := range render.ConfigFileNames {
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
		Kinds:     changed,
	}); werr != nil {
		return http.StatusInternalServerError, fmt.Sprintf("propose: metadata: %v", werr),
			fmt.Errorf("propose: metadata for %s: %w", projectName, werr)
	}
	daemonlog.Infof(ctx, "propose: %s: recorded a proposal (changed: %s)", projectName, strings.Join(changed, ", "))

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

// guestAPIListeners tracks each running project's per-project guest-API
// HTTP listener so stopVM can close it by project name.
var guestAPIListeners sync.Map // projectName -> net.Listener

// serveGuestAPIListener runs a minimal HTTP server on ln that
// dispatches every guest-originated devm → Mac call. Softnet forwards
// guest TCP 192.168.127.1:81 to this listener; the endpoint path
// selects the handler:
//   - POST /pop                 — open a file on the Mac (filestash
//     URL, or the preview server for HTML files).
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

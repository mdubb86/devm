// Resolve is the daemon-side entry point for guest `devm resolve
// <path>` requests. Mounted on the per-project guest-API listener
// (see serveGuestAPIListener in propose.go) as POST /resolve:
//
//	Body: {"guest_path": "<abs guest path>"}
//
// The handler translates guest_path to its Mac-side mirror path using
// the listener's own project's mirrors (see projectWorkspaceEntries),
// never another project's, and writes that path
// alone to the response body. It never execs, never reads the file,
// and never writes to disk — a pure lookup.
package host

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/repohelpers"
)

// ResolveRequest is the on-wire body of POST /resolve. Guest-side
// devm resolve marshals it; the handler decodes and translates.
type ResolveRequest struct {
	GuestPath string `json:"guest_path"`
}

// handleResolve decodes a ResolveRequest and writes the mapped Mac
// mirror path on success. 405 for non-POST, 400 for a missing or
// relative guest_path, 404 when the path is not inside any workspace.
func handleResolve(w http.ResponseWriter, r *http.Request, cfg identity.Config, projectName string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req ResolveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("resolve: malformed body: %v", err), http.StatusBadRequest)
		return
	}
	if req.GuestPath == "" {
		http.Error(w, "resolve: guest_path is required", http.StatusBadRequest)
		return
	}
	if !filepath.IsAbs(req.GuestPath) {
		http.Error(w, fmt.Sprintf("resolve: guest_path %q must be absolute", req.GuestPath), http.StatusBadRequest)
		return
	}

	// Only this listener's project: another project may mirror the same
	// guest label, and its Mac path is not this guest's to learn.
	applied, err := GuestFacingConfig(cfg, projectName)
	if err != nil {
		daemonlog.Errorf(r.Context(), "host: resolve: read state for %s: %v", projectName, err)
		http.Error(w, fmt.Sprintf("resolve: read project state: %v", err), http.StatusInternalServerError)
		return
	}
	if applied == nil {
		daemonlog.Errorf(r.Context(), "host: resolve: no applied config recorded for %s", projectName)
		http.Error(w, fmt.Sprintf("resolve: no applied config is recorded for project %q", projectName), http.StatusInternalServerError)
		return
	}
	reg := projectWorkspaceEntries(cfg, projectName, applied)
	macPath, err := repohelpers.TranslateGuestPath(req.GuestPath, toPopPathEntries(reg))
	if err != nil {
		http.Error(w, fmt.Sprintf("resolve: %v", err), http.StatusNotFound)
		return
	}
	daemonlog.Infof(r.Context(), "host: resolve: %s -> %s (project %s)", req.GuestPath, macPath, projectName)
	fmt.Fprintln(w, macPath)
}

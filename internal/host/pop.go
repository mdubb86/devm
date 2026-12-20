// Pop is the daemon-side entry point for guest "devm pop <path>"
// requests. Mounted on the per-project guest-API listener (see
// serveGuestAPIListener in propose.go) as POST /pop:
//
//	Body: {"guest_path": "<abs guest path>", "is_dir": false,
//	       "is_html": false}
//
// The handler builds the project's filestash URL for guest_path
// (preview server for HTML, filestash listing for a directory,
// filestash single-file view otherwise) and asks the operator to open
// it in the Mac's default browser (see internal/operator/pop.go).
//
// Softnet forwards guest TCP 192.168.127.1:81 to the guest-API
// listener — see internal/softnet/egress.go's GuestAPI branch and
// ProjectOps.startVM.
package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/repohelpers"
)

// PopRequest is the on-wire body of POST /pop. Guest-side devm pop
// marshals it; the handler decodes and dispatches. The project is not
// in the body — each pop listener is per-project (bound at startVM)
// and already knows which project it serves.
type PopRequest struct {
	GuestPath string `json:"guest_path"`
	IsDir     bool   `json:"is_dir,omitempty"`
	IsHTML    bool   `json:"is_html,omitempty"`
}

// handlePop decodes a PopRequest and asks the operator, through pops,
// to open its URL. Only POST is accepted; GET / anything else fails
// loud so a casual browser hit doesn't launch something.
func handlePop(w http.ResponseWriter, r *http.Request, cfg identity.Config, pops *popRequests, projectName string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req PopRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("pop: malformed body: %v", err), http.StatusBadRequest)
		return
	}
	if req.GuestPath == "" {
		http.Error(w, "pop: guest_path is required", http.StatusBadRequest)
		return
	}
	if !filepath.IsAbs(req.GuestPath) {
		http.Error(w, fmt.Sprintf("pop: guest_path %q must be absolute", req.GuestPath), http.StatusBadRequest)
		return
	}

	target := resolvePopTarget(cfg, projectName, req.GuestPath, req.IsDir, req.IsHTML)
	if err := pops.ask(r.Context(), target); err != nil {
		var openErr *popOpenError
		switch {
		case errors.Is(err, context.Canceled):
			daemonlog.Infof(r.Context(), "host: pop: the guest stopped waiting for %s (project %s)", target, projectName)
			return
		case errors.As(err, &openErr):
			daemonlog.Errorf(r.Context(), "pop: open %s: %s", target, openErr.reason)
		default:
			daemonlog.Errorf(r.Context(), "host: pop: %s (project %s): %v", target, projectName, err)
		}
		http.Error(w, fmt.Sprintf("pop: %v", err), http.StatusInternalServerError)
		return
	}
	daemonlog.Infof(r.Context(), "host: pop: opened %s (project %s)", target, projectName)
	fmt.Fprintln(w, target)
}

// resolvePopTarget returns the Mac-side URL to pass to `open`: the
// preview server for HTML, filestash's listing for a directory,
// filestash's single-file view otherwise.
func resolvePopTarget(cfg identity.Config, projectName, guestPath string, isDir, isHTML bool) string {
	return popTargetURL(cfg, projectName, guestPath, isDir, isHTML)
}

// popTargetURL builds the Mac-side URL a pop opens. HTML files go to the
// preview server so relative and absolute asset paths resolve. Directories
// go to filestash's listing route; other files to its single-file view
// (filestash's /files route treats a file path as a listing and fails).
// filestash omits the backend label from URLs because the direct-strategy
// preset configures a single `local` connection. IsHTML wins over IsDir.
func popTargetURL(cfg identity.Config, projectName, guestPath string, isDir, isHTML bool) string {
	u := url.URL{Scheme: "https"}
	switch {
	case isHTML:
		u.Host = "preview." + projectName + "." + cfg.TLD
		u.Path = guestPath
	case isDir:
		u.Host = "files." + projectName + "." + cfg.TLD
		u.Path = "/files" + guestPath + "/"
	default:
		u.Host = "files." + projectName + "." + cfg.TLD
		u.Path = "/view" + guestPath
	}
	return u.String()
}

// toPopPathEntries narrows a []WorkspaceEntry down to the minimal
// shape repohelpers.TranslateGuestPath needs. Avoids an import cycle
// between host and repohelpers while giving callers a stable
// shape for guest-to-Mac path translation.
func toPopPathEntries(reg []WorkspaceEntry) []repohelpers.WorkspacePathEntry {
	out := make([]repohelpers.WorkspacePathEntry, len(reg))
	for i, w := range reg {
		out[i] = repohelpers.WorkspacePathEntry{GuestPath: w.GuestPath, StoragePath: w.StoragePath}
	}
	return out
}

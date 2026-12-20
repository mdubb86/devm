// Package projectname checks project names that arrive over the
// daemon's API before they reach a path or a mutagen label selector.
package projectname

import (
	"fmt"
	"strings"

	"github.com/mdubb86/devm/internal/mutagen/syncname"
)

// ValidID rejects project IDs that could escape StateDir() via
// filepath.Join — e.g. "../evil" or "foo/bar" — before they reach a
// filesystem call. projectID arrives over the daemon's unix-socket HTTP
// API (/project/start, reconcile, ...), so it's attacker-reachable
// input, not just internal plumbing. "." alone is allowed (project IDs
// like "foo.bar" are legitimate); only path separators and ".."
// traversal are rejected.
func ValidID(id string) error {
	if id == "" || strings.ContainsAny(id, "/\\") || strings.Contains(id, "..") {
		return fmt.Errorf("invalid project id %q", id)
	}
	return nil
}

// ValidSessionProject refuses a project name that is not one devm can
// give mutagen (syncname.CheckName): every route whose name ends up in a
// session label selector checks it, so a request cannot widen or bend
// the selector with a ',' or '='.
func ValidSessionProject(name string) error {
	if err := ValidID(name); err != nil {
		return err
	}
	if err := syncname.CheckName(name); err != nil {
		return fmt.Errorf("invalid project name %q: %w", name, err)
	}
	return nil
}

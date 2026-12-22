package host

import (
	"path/filepath"

	"github.com/mdubb86/devm/internal/identity"
)

// projectRuntimeDir is one project's directory on the host:
// <cfg.RuntimeDir>/<projectID>/.
func projectRuntimeDir(cfg identity.Config, projectID string) string {
	return filepath.Join(cfg.RuntimeDir(), projectID)
}

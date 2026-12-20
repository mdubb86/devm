package repohelpers

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/mdubb86/devm/internal/config"
)

// FindDevmYAML walks up from cwd looking for a directory containing
// devm.yaml. Returns the containing directory (the project root).
// Stops at the filesystem root and returns an error wrapping
// config.ErrNoConfig and naming the original cwd if none found.
//
// Pure walk-up: no symlink evaluation on cwd, and no attempt to reach
// devm.yaml via a symlink chain — subsections of a devm project
// reached via a symlink (e.g. via the project's own .vm/ symlink) are
// distinct paths that the caller sees literally, and their walk-up
// terminates at whatever devm.yaml lives on that literal path.
func FindDevmYAML(cwd string) (string, error) {
	original := cwd
	dir := filepath.Clean(cwd)
	for {
		// Lstat: any entry named devm.yaml marks the project root, even a
		// broken symlink, so the caller reports it as unreadable rather
		// than as absent. Only a genuinely missing entry keeps the walk
		// going; anything else (e.g. an unsearchable directory) means
		// devm cannot tell, and fails.
		_, err := os.Lstat(filepath.Join(dir, "devm.yaml"))
		if err == nil {
			return dir, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("look for devm.yaml in %s: %w", dir, err)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("not inside a devm project: %w found in %s or any parent", config.ErrNoConfig, original)
		}
		dir = parent
	}
}

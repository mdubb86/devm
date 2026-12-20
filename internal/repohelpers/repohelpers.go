package repohelpers

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// NoOriginError means the Mac cwd cannot supply the primary repo's
// URL: it is not a git checkout, or has no origin remote. The user
// fixes it in the checkout or devm.yaml.
type NoOriginError struct {
	msg string
}

func (e *NoOriginError) Error() string { return e.msg }

// ApprovedRepoURL is the URL of repos.<name>, an entry with no `url:`:
// the project folder's git origin as it was approved with the config
// (schema.ConfigFiles.Origin), never the live one, which the guest can
// rewrite. A *NoOriginError when none was approved.
func ApprovedRepoURL(name string, origin *string) (string, error) {
	if origin == nil {
		return "", &NoOriginError{msg: fmt.Sprintf(
			"repos.%s has no `url:`, and no git `origin` was approved for the project folder: add `url:` to devm.yaml, or set the folder's `origin` remote and run `devm approve`",
			name)}
	}
	return *origin, nil
}

// DeriveRepoURL returns the `origin` remote URL for the git repo at
// macCwd. Errors clearly, with a *NoOriginError, when macCwd isn't a
// git working tree or has no origin remote; both errors name the fixes
// so a user can act without reading source.
func DeriveRepoURL(macCwd string) (string, error) {
	// Presence check first — surfaces a clearer error than git's raw
	// "not a git repository" for the common typo/mistake.
	if _, err := os.Stat(filepath.Join(macCwd, ".git")); errors.Is(err, fs.ErrNotExist) {
		return "", &NoOriginError{msg: fmt.Sprintf(
			"%s is not a git repository: run inside a git repo checkout, or add `repo.url:` explicitly to devm.yaml",
			macCwd)}
	} else if err != nil {
		return "", fmt.Errorf("check %s for a git checkout: %w", macCwd, err)
	}
	cmd := exec.Command("git", "-C", macCwd, "remote", "get-url", "origin")
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(msg, "No such remote") {
			return "", &NoOriginError{msg: fmt.Sprintf(
				"no `origin` remote in %s: add `repo.url:` explicitly to devm.yaml, or `git remote add origin <url>`",
				macCwd)}
		}
		return "", fmt.Errorf("git remote get-url origin: %s", msg)
	}
	return strings.TrimSpace(string(out)), nil
}

// PrimaryVolumeName returns the primary volume name for a project
// whose Mac cwd is macCwd. Per the design, it is simply the folder
// basename of Mac cwd (so /Users/me/projects/sewtrue → "sewtrue").
func PrimaryVolumeName(macCwd string) string {
	return filepath.Base(filepath.Clean(macCwd))
}

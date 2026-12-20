package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectdir"
	"github.com/mdubb86/devm/internal/projectname"
	"github.com/mdubb86/devm/internal/wire"
)

// lastStartStates are the states a LastStart record may hold.
var lastStartStates = []string{"running", "succeeded", "failed", "cancelled"}

func validateLastStart(ls wire.LastStart) error {
	for _, s := range lastStartStates {
		if ls.State == s {
			return nil
		}
	}
	return fmt.Errorf("last-start: unknown state %q", ls.State)
}

func lastStartPath(ident identity.Config, project string) (string, error) {
	if err := projectname.ValidID(project); err != nil {
		return "", err
	}
	return filepath.Join(ident.RuntimeDir(), project, projectdir.LastStart), nil
}

// WriteLastStart replaces project's last-start record. It and
// RemoveLastStart are the only writers of the file; temp file + rename
// keeps a daemon crash from leaving it half-written.
func WriteLastStart(ident identity.Config, project string, ls wire.LastStart) error {
	if err := validateLastStart(ls); err != nil {
		return err
	}
	path, err := lastStartPath(ident, project)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("last-start mkdir: %w", err)
	}
	body, err := json.MarshalIndent(ls, "", "  ")
	if err != nil {
		return fmt.Errorf("last-start marshal: %w", err)
	}
	// A unique temp name, so a cancel and a start recording at once
	// cannot write into each other's temp file.
	tmp, err := os.CreateTemp(filepath.Dir(path), projectdir.LastStart+".*")
	if err != nil {
		return fmt.Errorf("last-start create tmp: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("last-start write tmp: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("last-start chmod tmp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("last-start close tmp: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("last-start rename: %w", err)
	}
	return nil
}

// RemoveLastStart deletes project's last-start record, when a teardown
// ends the project. Removing a missing record is not an error.
func RemoveLastStart(ident identity.Config, project string) error {
	path, err := lastStartPath(ident, project)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("last-start remove: %w", err)
	}
	return nil
}

// ReadLastStart returns project's last-start record, or nil, nil when
// the project has never recorded one.
func ReadLastStart(ident identity.Config, project string) (*wire.LastStart, error) {
	path, err := lastStartPath(ident, project)
	if err != nil {
		return nil, err
	}
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("last-start read: %w", err)
	}
	var ls wire.LastStart
	if err := json.Unmarshal(body, &ls); err != nil {
		return nil, fmt.Errorf("last-start %s does not parse: %w", path, err)
	}
	if err := validateLastStart(ls); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &ls, nil
}

// lastStartProjects lists, sorted, the projects with a last-start
// record. A record that exists but cannot be checked is listed, so
// reading it reports the problem instead of the project vanishing.
func lastStartProjects(ident identity.Config) ([]string, error) {
	entries, err := os.ReadDir(ident.RuntimeDir())
	if errors.Is(err, os.ErrNotExist) {
		// A fresh install: nothing has ever started.
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list last-start records in %s: %w", ident.RuntimeDir(), err)
	}
	var out []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		_, err := os.Stat(filepath.Join(ident.RuntimeDir(), entry.Name(), projectdir.LastStart))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		out = append(out, entry.Name())
	}
	return out, nil
}

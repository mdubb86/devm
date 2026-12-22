// Package projectname checks project names: the ones devm.yaml declares
// and the ones that arrive over the daemon's API before they reach a
// path or a VM name.
package projectname

import (
	"fmt"
	"regexp"
	"strings"
)

// ValidID rejects a project ID that could escape StateDir() via
// filepath.Join — e.g. "../evil" or "foo/bar" — before it reaches a
// filesystem call. It is the check for names devm finds on disk (state
// files, purge candidates, orphans) and for the path builders that take
// a name; a name from a request is checked with ValidProjectName first.
// "." alone is allowed; only path separators and ".." traversal are
// rejected.
func ValidID(id string) error {
	if id == "" || strings.ContainsAny(id, "/\\") || strings.Contains(id, "..") {
		return fmt.Errorf("invalid project id %q", id)
	}
	return nil
}

// ValidProjectName refuses a project name devm.yaml could not declare
// (CheckName): it becomes the VM's name and the project's hostname, so
// it is a DNS label. Such a name holds no '/', '\' or '.', so it is
// also safe in a path (ValidID). Every host and operator route that
// takes a project name from a request checks it here before using it.
func ValidProjectName(name string) error {
	if err := CheckName(name); err != nil {
		return fmt.Errorf("invalid project name %q: %w", name, err)
	}
	return nil
}

const nameMaxLen = 63

var nameRE = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9]*[A-Za-z0-9])?$`)

// CheckName refuses a project name that is not letters, digits and '-',
// at most 63 characters, starting and ending with a letter or digit.
func CheckName(v string) error {
	if v == "" {
		return fmt.Errorf("a name is required")
	}
	if len(v) > nameMaxLen {
		return fmt.Errorf("%q is longer than %d characters", v, nameMaxLen)
	}
	if !nameRE.MatchString(v) {
		return fmt.Errorf("%q must be letters, digits and '-', starting and ending with a letter or digit", v)
	}
	return nil
}

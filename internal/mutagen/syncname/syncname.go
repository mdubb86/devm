// Package syncname holds the rules for the names devm gives mutagen,
// apart from the mutagen package, which embeds the mutagen binaries:
// schema validation applies them, and the CLI must not carry the
// binaries to parse a devm.yaml.
package syncname

import (
	"fmt"
	"regexp"
)

// ConfigSyncLabel is the label of a project's config session, the one
// syncing its devm config files: its session name is
// devm-<project>-config-sync and its session config file
// config-sync.yml, beside the repo and volume sessions'. Schema
// validation reserves it, ignoring case as the Mac's default
// filesystem does, so no repo or volume label can take either.
const ConfigSyncLabel = "config-sync"

// CheckName refuses a project or entity name devm cannot give mutagen:
// each one is a label value and part of a session name
// (mutagen.SessionName).
func CheckName(v string) error {
	if v == "" {
		return fmt.Errorf("a name is required")
	}
	if err := checkLabelValue(v); err != nil {
		return err
	}
	return checkSessionNamePart(v)
}

// labelValueRE is mutagen v0.18.1's label value grammar
// (pkg/selection.EnsureLabelValueValid, which is Kubernetes'
// IsValidLabelValue): at most labelValueMaxLen characters, starting and
// ending with an alphanumeric. mutagen also accepts an empty value.
var labelValueRE = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`)

const labelValueMaxLen = 63

func checkLabelValue(v string) error {
	if len(v) > labelValueMaxLen {
		return fmt.Errorf("%q is longer than %d characters", v, labelValueMaxLen)
	}
	if !labelValueRE.MatchString(v) {
		return fmt.Errorf("%q must be letters, digits, '-', '_' or '.', starting and ending with a letter or digit", v)
	}
	return nil
}

// sessionNamePartRE is what mutagen v0.18.1 allows after a session
// name's first letter (pkg/selection.EnsureNameValid): letters, digits
// and '-'. mutagen.SessionName starts every name with "devm-", so the
// first-letter rule always holds.
var sessionNamePartRE = regexp.MustCompile(`^[\pL\pN-]*$`)

func checkSessionNamePart(v string) error {
	if !sessionNamePartRE.MatchString(v) {
		return fmt.Errorf("%q may hold only letters, digits and '-' in a mutagen session name", v)
	}
	return nil
}

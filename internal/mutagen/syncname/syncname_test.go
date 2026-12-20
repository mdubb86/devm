package syncname

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// The cases are the embedded mutagen v0.18.1's own verdicts, from
// `mutagen sync create --label devm-project=<value>` and
// `mutagen sync create --name devm-p-<value>`: it checks both
// (selection.EnsureLabelValueValid, selection.EnsureNameValid) before
// reaching the daemon.
func TestCheckLabelValue_MatchesMutagen(t *testing.T) {
	for _, v := range []string{"foo", "a.b", "a_b-c", "Foo9", "web-api", strings.Repeat("a", 63)} {
		assert.NoError(t, checkLabelValue(v), "mutagen accepts the label value %q", v)
	}
	for _, v := range []string{"foo-", "foo_", "-foo", "a/b", "a b", "a:b", strings.Repeat("a", 64)} {
		assert.Error(t, checkLabelValue(v), "mutagen refuses the label value %q", v)
	}
}

func TestCheckSessionNamePart_MatchesMutagen(t *testing.T) {
	for _, v := range []string{"ok", "web-api", "Foo9"} {
		assert.NoError(t, checkSessionNamePart(v), "mutagen accepts the session name devm-p-%s", v)
	}
	for _, v := range []string{"a_b", "a.b", "a/b"} {
		assert.Error(t, checkSessionNamePart(v), "mutagen refuses the session name devm-p-%s", v)
	}
}

// A project or entity name is both a label value and part of a session
// name, so it must pass both checks. mutagen accepts an empty label
// value; no devm project or entity is empty.
func TestCheckName(t *testing.T) {
	for _, v := range []string{"web", "web-api", "Foo9", strings.Repeat("a", 63)} {
		assert.NoError(t, CheckName(v), "%q", v)
	}
	for _, v := range []string{"", "web-", "-web", "a_b", "a.b", "a b", strings.Repeat("a", 64)} {
		assert.Error(t, CheckName(v), "%q", v)
	}
}

package host

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mdubb86/devm/internal/gittest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every devm command is one host call that holds the project lock for
// its duration, so nothing holds a project between calls: no code, e2e
// helper or living doc names a per-command hold route. The plans and
// specs under docs/superpowers are frozen records and keep theirs.
func TestNothingHoldsAProjectBetweenCalls(t *testing.T) {
	// Spelled in two pieces so this file does not match itself.
	route := "/project/" + "command"
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}").Output()
	require.NoError(t, err)
	root := strings.TrimSpace(string(out))
	files, err := gittest.Command(root, "ls-files", "-z").Output()
	require.NoError(t, err)
	var found []string
	for _, f := range strings.Split(strings.TrimSuffix(string(files), "\x00"), "\x00") {
		if strings.HasPrefix(f, "docs/superpowers/plans/") || strings.HasPrefix(f, "docs/superpowers/specs/") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(root, f))
		require.NoError(t, err)
		if bytes.Contains(b, []byte(route)) {
			found = append(found, f)
		}
	}
	assert.Empty(t, found, "files naming %s", route)
}

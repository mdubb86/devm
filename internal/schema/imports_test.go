package schema

import (
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The CLI parses project.name with this package, so it must not pull in
// internal/mutagen, which embeds the mutagen binaries the host runs.
func TestSchemaDoesNotImportMutagen(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	require.NoError(t, err)
	deps := strings.Fields(string(out))
	require.Contains(t, deps, "github.com/mdubb86/devm/internal/schema")
	assert.False(t, slices.Contains(deps, "github.com/mdubb86/devm/internal/mutagen"), "internal/schema depends on internal/mutagen")
}

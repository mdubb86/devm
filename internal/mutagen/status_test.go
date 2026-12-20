package mutagen

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Status table is mutagen's synchronization.Status enum: the same
// values, in the same order, with the same name and MarshalText
// rendering. It reads them from the source of the mutagen module go.mod
// requires (TestEmbeddedMutagenMatchesGoMod pins the embedded binary to
// that version) rather than importing the package, whose dependencies
// devm does not otherwise need.
func TestStatusMatchesMutagen(t *testing.T) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/mutagen-io/mutagen").Output()
	require.NoError(t, err)
	dir := filepath.Join(strings.TrimSpace(string(out)), "pkg", "synchronization")
	pb, err := os.ReadFile(filepath.Join(dir, "state.pb.go"))
	require.NoError(t, err)
	state, err := os.ReadFile(filepath.Join(dir, "state.go"))
	require.NoError(t, err)

	consts := regexp.MustCompile(`(?m)^\s*Status_(\w+) Status = (\d+)$`).FindAllStringSubmatch(string(pb), -1)
	require.Len(t, consts, len(statusNames), "mutagen's Status enum has a different number of values")
	texts := map[string]string{}
	for _, m := range regexp.MustCompile(`case Status_(\w+):\s*result = "([^"]+)"`).FindAllStringSubmatch(string(state), -1) {
		texts[m[1]] = m[2]
	}
	for _, c := range consts {
		n, err := strconv.Atoi(c[2])
		require.NoError(t, err)
		require.Less(t, n, len(statusNames), c[1])
		assert.Equal(t, c[1], statusNames[n].name, "status %d's name", n)
		assert.Equal(t, texts[c[1]], statusNames[n].text, "status %s's MarshalText", c[1])
	}
}

func TestStatusParseAndClasses(t *testing.T) {
	s, err := ParseStatusText("watching")
	require.NoError(t, err)
	assert.Equal(t, StatusWatching, s)
	s, err = ParseStatusName("HaltedOnRootDeletion")
	require.NoError(t, err)
	assert.Equal(t, StatusHaltedOnRootDeletion, s)
	_, err = ParseStatusText("Watching")
	assert.Error(t, err, "the two renderings are not interchangeable")
	_, err = ParseStatusName("bogus")
	assert.Error(t, err)

	assert.False(t, StatusConnectingBeta.Synchronizing())
	assert.True(t, StatusWatching.Synchronizing())
	assert.True(t, StatusSaving.Synchronizing())
	assert.True(t, StatusHaltedOnRootTypeChange.Stopped())
	assert.True(t, StatusDisconnected.Stopped())
	assert.True(t, StatusHaltedOnRootEmptied.Halted())
	assert.True(t, StatusHaltedOnRootTypeChange.Halted())
	assert.False(t, StatusDisconnected.Halted())
	assert.False(t, StatusConnectingAlpha.Halted())
	assert.False(t, StatusConnectingAlpha.Stopped())
	assert.Equal(t, "Watching", StatusWatching.String())
}

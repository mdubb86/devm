package mutagen

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEmbeddedSha256_IsNonEmpty(t *testing.T) {
	got := EmbeddedSha256()
	assert.Len(t, got, 64) // hex sha256 = 64 chars
}

func TestEmbeddedVersion_Pinned(t *testing.T) {
	assert.Equal(t, "v0.18.1", EmbeddedVersion())
}

// The embedded binary (fetched by the justfile's fetch-mutagen recipe)
// and the mutagen Go module syncguard imports its ignore matcher from
// must be the same release, or the in-sync guard could apply different
// ignore rules from the sessions it guards.
func TestEmbeddedVersion_MatchesGoModuleAndFetchRecipe(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", name))
		require.NoError(t, err)
		return string(b)
	}
	goMod := regexp.MustCompile(`(?m)^\s*github\.com/mutagen-io/mutagen (v\S+)`).FindStringSubmatch(read("go.mod"))
	require.NotNil(t, goMod, "go.mod has no github.com/mutagen-io/mutagen requirement")
	assert.Equal(t, EmbeddedVersion(), goMod[1], "go.mod mutagen module version")

	fetch := regexp.MustCompile(`(?m)^fetch-mutagen:\n(?:[ \t].*\n)*?[ \t]+VER=(v\S+)$`).FindStringSubmatch(read("justfile"))
	require.NotNil(t, fetch, "justfile fetch-mutagen recipe has no VER=")
	assert.Equal(t, EmbeddedVersion(), fetch[1], "justfile fetch-mutagen VER")
}

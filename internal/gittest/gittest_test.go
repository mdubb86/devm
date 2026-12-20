package gittest

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A global config the developer has is not read.
func TestRun_IgnoresTheGlobalConfig(t *testing.T) {
	global := filepath.Join(t.TempDir(), "gitconfig")
	require.NoError(t, os.WriteFile(global, []byte("[user]\n\tname = from-global\n"), 0o644))
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	dir := t.TempDir()
	Run(t, dir, "init", "-q")

	out, _ := Command(dir, "config", "user.name").CombinedOutput()
	assert.NotContains(t, string(out), "from-global")
}

// Isolate shuts the global config out of git the code under test starts.
func TestIsolate_IgnoresTheGlobalConfig(t *testing.T) {
	global := filepath.Join(t.TempDir(), "gitconfig")
	require.NoError(t, os.WriteFile(global, []byte("[user]\n\tname = from-global\n"), 0o644))
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	Isolate(t)
	assert.Equal(t, os.DevNull, os.Getenv("GIT_CONFIG_GLOBAL"))
	assert.Equal(t, "1", os.Getenv("GIT_CONFIG_NOSYSTEM"))
}

// probeSources are test files whose git calls are Go source text in
// string literals, parsed and never run.
var probeSources = map[string]bool{
	"internal/hostexec/reviewed_test.go": true,
}

var directGit = regexp.MustCompile(`exec\.Command(Context\([^,]+,)?\(?\s*"git"`)

// Every test that starts git itself does it through this package, so
// none of them reads the developer's git config.
func TestEveryTestGitGoesThroughGittest(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	var offenders []string
	for _, top := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, "_test.go") {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel := strings.TrimPrefix(path, root+"/")
			if directGit.Match(b) && !probeSources[rel] {
				offenders = append(offenders, rel)
			}
			return nil
		})
		require.NoError(t, err)
	}
	assert.Empty(t, offenders, "start git in tests through internal/gittest")
}

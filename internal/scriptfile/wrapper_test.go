package scriptfile

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRenderWrapper_CustomPaths_SourcesThem(t *testing.T) {
	body, err := RenderWrapper(WrapperInput{
		FunctionName: "install",
		DevmShPath:   "/Users/me/proj/devm.sh",
		DevmMeShPath: "/Users/me/proj/devm.me.sh",
	})
	require.NoError(t, err)
	assert.Contains(t, body, `source "/Users/me/proj/devm.sh"`)
	assert.Contains(t, body, `source "/Users/me/proj/devm.me.sh"`)
	assert.NotContains(t, body, "/home/devm/devm.sh")
}

func TestRenderWrapper_EmptyPaths_UsesGuestConstants(t *testing.T) {
	body, err := RenderWrapper(WrapperInput{FunctionName: "install"})
	require.NoError(t, err)
	assert.Contains(t, body, `source "/home/devm/devm.sh"`)
	assert.Contains(t, body, `source "/home/devm/devm.me.sh"`)
}

func TestRenderWrapper_MinimalCall(t *testing.T) {
	got, err := RenderWrapper(WrapperInput{FunctionName: "install"})
	require.NoError(t, err)
	assert.Contains(t, got, "#!/usr/bin/env bash")
	assert.Contains(t, got, "set -eo pipefail")
	assert.Contains(t, got, `source "/home/devm/devm.sh"`)
	assert.Contains(t, got, `[ -f "/home/devm/devm.me.sh" ] && source "/home/devm/devm.me.sh"`)
	// Function invocation is the last non-empty line; positional args
	// flow through via "$@" so callers that pass args reach the fn.
	lines := nonEmptyLines(got)
	assert.Equal(t, `install "$@"`, lines[len(lines)-1])
}

func TestRenderWrapper_ExportsEnvAndPath(t *testing.T) {
	got, err := RenderWrapper(WrapperInput{
		FunctionName: "check",
		Env:          map[string]string{"FOO": "bar", "WORKSPACE": "/home/devm/p"},
		PathPrepend:  []string{"/opt/x/bin", "/home/devm/go/bin"},
	})
	require.NoError(t, err)
	// Env exports are deterministic (sorted by key).
	fooIdx := strings.Index(got, `export FOO="bar"`)
	wsIdx := strings.Index(got, `export WORKSPACE="/home/devm/p"`)
	require.True(t, fooIdx >= 0 && wsIdx >= 0)
	assert.Less(t, fooIdx, wsIdx, "env keys must be sorted: FOO before WORKSPACE")
	assert.Contains(t, got, `export PATH="/opt/x/bin:/home/devm/go/bin:$PATH"`)
}

func TestRenderWrapper_CwdOptional(t *testing.T) {
	no, err := RenderWrapper(WrapperInput{FunctionName: "f"})
	require.NoError(t, err)
	assert.NotContains(t, no, "cd ")

	yes, err := RenderWrapper(WrapperInput{FunctionName: "f", Cwd: "/home/devm/main"})
	require.NoError(t, err)
	assert.Contains(t, yes, `cd "/home/devm/main"`)
}

func TestRenderWrapper_EmptyNameError(t *testing.T) {
	_, err := RenderWrapper(WrapperInput{FunctionName: ""})
	assert.Error(t, err)
}

func TestRenderWrapper_EnvValueEscaping(t *testing.T) {
	got, err := RenderWrapper(WrapperInput{
		FunctionName: "f",
		Env:          map[string]string{"MSG": `hello "world" $shell`},
	})
	require.NoError(t, err)
	// Values escape " and $ so the shell doesn't expand them.
	assert.Contains(t, got, `export MSG="hello \"world\" \$shell"`)
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, ln := range strings.Split(s, "\n") {
		if strings.TrimSpace(ln) != "" {
			out = append(out, ln)
		}
	}
	return out
}

// Paths reach bash as data: a folder name with a space, a quote, `$(`
// or a backtick is sourced and entered as named, and nothing in it runs.
func TestRenderWrapper_PathsAreQuoted(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "PWNED")
	dir := filepath.Join(root, "a b\"c$(touch "+marker+")`touch "+marker+"`")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.sh"), []byte("where() { pwd > \"$1\"; }\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.me.sh"), []byte("mine() { true; }\n"), 0o644))
	bin := filepath.Join(dir, "bin")
	body, err := RenderWrapper(WrapperInput{
		FunctionName: "where",
		PathPrepend:  []string{bin},
		Cwd:          dir,
		DevmShPath:   filepath.Join(dir, "devm.sh"),
		DevmMeShPath: filepath.Join(dir, "devm.me.sh"),
	})
	require.NoError(t, err)
	out := filepath.Join(root, "out")
	cmd := exec.Command("bash", "-s", "--", out)
	cmd.Stdin = strings.NewReader(body)
	combined, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", combined)

	got, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.Equal(t, dir+"\n", string(got))
	assert.NoFileExists(t, marker)
}

// With ScriptsDirArg the scripts come from the directory the script's
// first argument names, and the function gets the rest of the
// arguments, as it would get them all with paths given.
func TestRenderWrapper_ScriptsDirArg(t *testing.T) {
	body, err := RenderWrapper(WrapperInput{FunctionName: "greet", ScriptsDirArg: true, DevmShPath: "/never/devm.sh"})
	require.NoError(t, err)
	assert.NotContains(t, body, "/never")
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.sh"), []byte("greet() { printf '%s|' \"$@\" \"$SEEN_ARGS\"; }\nSEEN_ARGS=\"$*\"\n"), 0o600))
	out, err := exec.Command("bash", "-c", body, "bash", dir, "a b", "c").Output()
	require.NoError(t, err)
	assert.Equal(t, "a b|c|a b c|", string(out), "the function and devm.sh's top level see the function's arguments")

	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.me.sh"), []byte("greet() { printf me; }\n"), 0o600))
	out, err = exec.Command("bash", "-c", body, "bash", dir).Output()
	require.NoError(t, err)
	assert.Equal(t, "me", string(out), "devm.me.sh is sourced after devm.sh")
}

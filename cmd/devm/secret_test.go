package main

import (
	"bytes"
	"context"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/wire"
)

// secretClient serves a test daemon whose host keeps secrets in its
// fresh HOME's store, and returns a client for it.
func secretClient(t *testing.T) *client.Client {
	t.Helper()
	startResolveDaemon(t)
	return client.New(cfg)
}

func TestSecretSet_StoresThroughTheDaemon(t *testing.T) {
	c := secretClient(t)
	ctx := context.Background()
	require.NoError(t, runSecretSet(ctx, c, "proj", "github_token", strings.NewReader("ghp_abc\n")))

	got, err := c.SecretGet(ctx, "proj", "github_token")
	require.NoError(t, err)
	assert.Equal(t, "ghp_abc", string(got))
}

func TestSecretSet_EmptyValueRejected(t *testing.T) {
	c := secretClient(t)
	ctx := context.Background()
	err := runSecretSet(ctx, c, "proj", "x", strings.NewReader("\r\n"))
	require.EqualError(t, err, "empty value rejected")
	names, err := c.SecretList(ctx, "proj")
	require.NoError(t, err)
	assert.Empty(t, names)
}

// A piped value loses only its trailing line ending; `get --reveal`
// prints it back with one newline.
func TestSecretSetGet_NewlinesAndUnicode(t *testing.T) {
	c := secretClient(t)
	ctx := context.Background()
	require.NoError(t, runSecretSet(ctx, c, "proj", "x", strings.NewReader("a\nü✓\r\n")))

	var out bytes.Buffer
	require.NoError(t, runSecretGet(ctx, c, "proj", "x", true, &out))
	assert.Equal(t, "a\nü✓\n", out.String())
}

func TestPrintSecretReconcileHint_VMRunning_PrintsReconcileHint(t *testing.T) {
	var out bytes.Buffer
	printSecretReconcileHint(&out, true, "github_token")
	s := out.String()
	assert.Contains(t, s, "github_token")
	assert.Contains(t, s, "devm reconcile")
}

func TestPrintSecretReconcileHint_VMNotRunning_Silent(t *testing.T) {
	var out bytes.Buffer
	printSecretReconcileHint(&out, false, "github_token")
	assert.Empty(t, out.String(),
		"no hint when no VM is running — nothing to push the secret into")
}

func TestSecretGet_Masked(t *testing.T) {
	c := secretClient(t)
	ctx := context.Background()
	require.NoError(t, c.SecretSet(ctx, "proj", "x", []byte("supersecretvalue")))

	var out bytes.Buffer
	require.NoError(t, runSecretGet(ctx, c, "proj", "x", false, &out))
	got := strings.TrimSpace(out.String())
	assert.NotContains(t, got, "supersecretvalue")
	assert.True(t, strings.HasPrefix(got, "su"), "masked output should keep a leading hint: got %q", got)
}

func TestSecretGet_Reveal(t *testing.T) {
	c := secretClient(t)
	ctx := context.Background()
	require.NoError(t, c.SecretSet(ctx, "proj", "x", []byte("rawvalue")))

	var out bytes.Buffer
	require.NoError(t, runSecretGet(ctx, c, "proj", "x", true, &out))
	assert.Equal(t, "rawvalue\n", out.String())
}

func TestSecretGet_Missing(t *testing.T) {
	c := secretClient(t)
	var out bytes.Buffer
	err := runSecretGet(context.Background(), c, "proj", "nope", true, &out)
	require.EqualError(t, err, "secret not found")
	assert.Empty(t, out.String())
}

func TestSecretList_OnlyShowsCurrentProject(t *testing.T) {
	c := secretClient(t)
	ctx := context.Background()
	require.NoError(t, c.SecretSet(ctx, "alpha", "x", []byte("1")))
	require.NoError(t, c.SecretSet(ctx, "alpha", "y", []byte("2")))
	require.NoError(t, c.SecretSet(ctx, "beta", "z", []byte("3")))

	var out bytes.Buffer
	require.NoError(t, runSecretList(ctx, c, "alpha", &out))
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	assert.ElementsMatch(t, []string{"x", "y"}, lines)
}

// Against a daemon built from other source, every secret command stops
// with the out-of-sync error before it asks the daemon anything else:
// an older daemon has no secret routes and would answer 404.
func TestSecretCommands_DaemonOutOfSync(t *testing.T) {
	for name, c := range map[string]*cobra.Command{
		"set":    secretSetCmd,
		"get":    secretGetCmd,
		"list":   secretListCmd,
		"delete": secretDeleteCmd,
	} {
		t.Run(name, func(t *testing.T) {
			origFingerprint := Fingerprint
			Fingerprint = "fp-cli"
			t.Cleanup(func() { Fingerprint = origFingerprint })
			startHandshakeDaemon(t, wire.Build{Fingerprint: "fp-daemon", BinaryPath: "/daemon/path"}, nil)

			err := runE(c, []string{"TOKEN"})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "devm daemon is out of sync with this CLI")
			assert.Contains(t, err.Error(), "fp-daemon")
		})
	}
}

// The secret commands reach the store only through the daemon: no file
// of the CLI imports the secret store.
func TestSecretCLI_NoSecretImport(t *testing.T) {
	const store = "github.com/mdubb86/devm/internal/secret"
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, file := range files {
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		f, err := parser.ParseFile(token.NewFileSet(), file, src, parser.ImportsOnly)
		require.NoError(t, err)
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			require.NoError(t, err)
			if path == store {
				t.Errorf("%s imports %s", file, store)
			}
		}
	}
}

package gofmtcheck

import (
	"bytes"
	"go/format"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/gittest"
)

// unformatted lists, of the repo-relative Go files names under root,
// those that gofmt would rewrite (go/format.Source is gofmt's canonical
// style), or reports why a file could not be read or parsed.
func unformatted(root string, names []string) ([]string, error) {
	var out []string
	for _, name := range names {
		src, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			return nil, err
		}
		formatted, err := format.Source(src)
		if err != nil {
			out = append(out, name+": "+err.Error())
			continue
		}
		if !bytes.Equal(src, formatted) {
			out = append(out, name)
		}
	}
	return out, nil
}

// Every Go file git tracks is gofmt-clean, as CI's gofmt step requires.
func TestEveryTrackedGoFileIsGofmtClean(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	listed, err := gittest.Command(root, "ls-files", "*.go").Output()
	require.NoError(t, err, "git ls-files")
	names := strings.Fields(string(listed))
	require.NotEmpty(t, names)
	bad, err := unformatted(root, names)
	require.NoError(t, err)
	if len(bad) > 0 {
		t.Errorf("not gofmt-clean (run gofmt -w on them):\n  %s", strings.Join(bad, "\n  "))
	}
}

// The check sees a file gofmt would rewrite, and passes one it would
// not.
func TestUnformattedSeesAMisformattedFile(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bad.go"), []byte("package p\nfunc  f( ) {}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "good.go"), []byte("package p\n\nfunc f() {}\n"), 0o644))
	bad, err := unformatted(dir, []string{"bad.go", "good.go"})
	require.NoError(t, err)
	require.Equal(t, []string{"bad.go"}, bad)
}

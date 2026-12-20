package guesthost

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// otherDevmPrefixes are the files whose "devm-" literal names
// something other than a VM's ssh host: service names devm reserves
// for itself, and mutagen session names.
var otherDevmPrefixes = map[string]bool{
	"internal/schema/schema.go":        true,
	"internal/mutagen/session_name.go": true,
}

// TestTheHostAliasIsSpelledOnlyHere pins that For and Project are the
// one source of the devm-<project> host alias: no other non-test code
// under cmd/ or internal/ holds the string "devm-" on its own (to join
// or strip it) or a template spelling devm-{{...}}. Session names
// (mutagen.SessionName) are a different name.
func TestTheHostAliasIsSpelledOnlyHere(t *testing.T) {
	var found []string
	for _, root := range []string{"../../cmd", "../../internal"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel := filepath.ToSlash(strings.TrimPrefix(path, "../../"))
			if strings.HasPrefix(rel, "internal/guesthost/") || otherDevmPrefixes[rel] {
				return nil
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				v, err := strconv.Unquote(lit.Value)
				if err == nil && (v == "devm-" || strings.Contains(v, "devm-{{")) {
					found = append(found, fset.Position(lit.Pos()).String())
				}
				return true
			})
			return nil
		})
		require.NoError(t, err)
	}
	assert.Empty(t, found, "spell the VM's ssh host alias with guesthost.For or guesthost.Project")
}

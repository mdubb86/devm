package projectdir

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsStore_IgnoresCase(t *testing.T) {
	assert.True(t, IsStore("approved-snapshot"))
	assert.True(t, IsStore("Snapshots"))
	assert.False(t, IsStore("app"))
}

// TestStoresListsEveryConstant parses this package's source and fails
// when a store constant is missing from Stores, or Stores names
// something that is not one of the constants — a store left off the
// list would escape TestStoresAreNamedOnlyHere.
func TestStoresListsEveryConstant(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "projectdir.go", nil, 0)
	require.NoError(t, err)
	var consts, listed []string
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			switch gen.Tok {
			case token.CONST:
				for _, n := range vs.Names {
					consts = append(consts, n.Name)
				}
			case token.VAR:
				if vs.Names[0].Name != "Stores" {
					continue
				}
				for _, el := range vs.Values[0].(*ast.CompositeLit).Elts {
					listed = append(listed, el.(*ast.Ident).Name)
				}
			}
		}
	}
	sort.Strings(consts)
	sort.Strings(listed)
	require.NotEmpty(t, consts)
	assert.Equal(t, consts, listed)
}

// TestStoresAreNamedOnlyHere parses every non-test Go file under
// internal/ and cmd/ and fails on a store name written as a string
// literal where a path is built from it — a call argument (filepath.Join,
// a mirror-dir helper, anything), an operand of string concatenation, or
// a value held for later use: a const or var initialiser, a composite
// literal element (a slice entry, a map key or value, or a struct
// field), the right-hand side of an assignment, or a returned value. It matches in any case, alone or as a segment
// of a longer literal. Every store must be named through a constant in
// this package, which keeps it on the reserved list.
func TestStoresAreNamedOnlyHere(t *testing.T) {
	// Literals that share a store's name but are not paths in a
	// project's runtime directory, keyed by file and literal.
	exempt := map[string]string{
		`internal/devmbundle/bundle.go "snapshots/manifest"`:       "guest-side bundle entry under /opt/devm",
		`internal/schema/schema.go "snapshots"`:                    "devm.yaml top-level key",
		`internal/schema/schema.go "volumes"`:                      "devm.yaml top-level key, error-message kind, and a reserved name under the daemon's Application Support root",
		`internal/client/volume.go "/project/volumes"`:             "daemon API route",
		`internal/operator/server.go "/project/volumes"`:           "daemon API route",
		`internal/operator/relay_handlers.go "project/volumes"`:    "daemon API route",
		`internal/client/volume.go "/project/volumes/rm"`:          "daemon API route",
		`internal/operator/server.go "/project/volumes/rm"`:        "daemon API route",
		`internal/operator/relay_handlers.go "project/volumes/rm"`: "daemon API route",
		`internal/host/project_ops.go "volumes"`:                   "the start's volumes stage, named in its errors",
	}
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	var offenders []string
	var file string
	check := func(lit *ast.BasicLit) {
		if lit.Kind != token.STRING {
			return
		}
		v, err := strconv.Unquote(lit.Value)
		if err != nil {
			return
		}
		if _, ok := exempt[file+" "+lit.Value]; ok {
			return
		}
		for _, seg := range strings.Split(v, "/") {
			if IsStore(seg) {
				offenders = append(offenders, fset.Position(lit.Pos()).String()+": "+lit.Value)
				return
			}
		}
	}
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			if filepath.Base(filepath.Dir(path)) == "projectdir" {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			file = filepath.ToSlash(rel)
			parsed, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(parsed, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CallExpr:
					for _, a := range x.Args {
						if lit, ok := a.(*ast.BasicLit); ok {
							check(lit)
						}
					}
				case *ast.BinaryExpr:
					if x.Op == token.ADD {
						for _, side := range []ast.Expr{x.X, x.Y} {
							if lit, ok := side.(*ast.BasicLit); ok {
								check(lit)
							}
						}
					}
				case *ast.ValueSpec:
					for _, v := range x.Values {
						if lit, ok := v.(*ast.BasicLit); ok {
							check(lit)
						}
					}
				case *ast.CompositeLit:
					for _, e := range x.Elts {
						parts := []ast.Expr{e}
						if kv, ok := e.(*ast.KeyValueExpr); ok {
							parts = []ast.Expr{kv.Key, kv.Value}
						}
						for _, part := range parts {
							if lit, ok := part.(*ast.BasicLit); ok {
								check(lit)
							}
						}
					}
				case *ast.ReturnStmt:
					for _, v := range x.Results {
						if lit, ok := v.(*ast.BasicLit); ok {
							check(lit)
						}
					}
				case *ast.AssignStmt:
					for _, v := range x.Rhs {
						if lit, ok := v.(*ast.BasicLit); ok {
							check(lit)
						}
					}
				}
				return true
			})
			return nil
		})
		require.NoError(t, err)
	}
	assert.Empty(t, offenders, "name project-directory stores with internal/projectdir constants")
}

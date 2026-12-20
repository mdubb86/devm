package shellquote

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

// TestNoOtherSingleQuoteEscaping pins that Quote is the only place that
// escapes a single quote for a shell: no non-test code under cmd/ or
// internal/ replaces or splits on a single quote (singleQuoteEscapes
// lists the shapes it sees and the ones it does not).
func TestNoOtherSingleQuoteEscaping(t *testing.T) {
	var found []token.Position
	for _, root := range []string{"../../cmd", "../../internal"} {
		f, err := singleQuoteEscapes(root)
		require.NoError(t, err)
		found = append(found, f...)
	}
	own := filepath.Join("..", "..", "internal", "shellquote") + string(filepath.Separator)
	var others []string
	ownCount := 0
	for _, p := range found {
		if strings.HasPrefix(p.Filename, own) {
			ownCount++
			continue
		}
		others = append(others, p.String())
	}
	if len(others) > 0 {
		t.Errorf("single quotes escaped outside shellquote.Quote; use it instead:\n%s", strings.Join(others, "\n"))
	}
	assert.Equal(t, 1, ownCount, "the scan must see Quote's own escape, or it no longer sees the pattern")
}

// TestSingleQuoteEscapes_FindsEveryShape proves the scan on fixtures:
// each function in testdata/shapes/a that escapes or splits on a single
// quote is found once, and nothing in testdata/clean is.
func TestSingleQuoteEscapes_FindsEveryShape(t *testing.T) {
	found, err := singleQuoteEscapes("testdata/shapes")
	require.NoError(t, err)
	var lines []int
	for _, f := range found {
		lines = append(lines, f.Line)
	}
	// shapes.go lines 16-24 (literal .. onBytes), samepkg.go line 7, and
	// more.go lines 10, 13 and 14 (a constant inside a function, a byte
	// composite literal, string of a rune).
	assert.ElementsMatch(t, []int{16, 17, 18, 19, 20, 21, 22, 23, 24, 7, 10, 13, 14}, lines)

	clean, err := singleQuoteEscapes("testdata/clean")
	require.NoError(t, err)
	assert.Empty(t, clean)
}

// quoteFuncs are the strings and bytes functions that, given a single
// quote, escape or split on it.
var quoteFuncs = map[string]bool{
	"Replace": true, "ReplaceAll": true, "NewReplacer": true,
	"Split": true, "SplitN": true, "SplitAfter": true, "SplitAfterN": true,
}

// singleQuoteEscapes returns every call under root, outside test files
// and testdata, to a quoteFuncs function of package strings or bytes
// (under any import name) with an argument that is a single quote: a
// string literal in any spelling, a constant declared with one anywhere
// in the same package, []byte or string of either or of the quote rune,
// or a []byte composite literal holding just the quote rune.
//
// It does not see: a dot import, a single quote computed at run time
// (string(rune(39)), a variable), a constant from another package, a
// []byte composite literal of more than the quote, a call through a
// function value, or an escape written without these functions (a byte
// loop, strings.Map, regexp).
func singleQuoteEscapes(root string) ([]token.Position, error) {
	byDir := map[string][]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			byDir[filepath.Dir(path)] = append(byDir[filepath.Dir(path)], path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var found []token.Position
	for _, paths := range byDir {
		fset := token.NewFileSet()
		files := make([]*ast.File, 0, len(paths))
		for _, p := range paths {
			f, err := parser.ParseFile(fset, p, nil, 0)
			if err != nil {
				return nil, err
			}
			files = append(files, f)
		}
		// Constants are collected by name across the package, at top
		// level and inside functions alike; a name shadowed by another
		// declaration is still treated as the quote.
		quoteConsts := map[string]bool{}
		for _, f := range files {
			ast.Inspect(f, func(n ast.Node) bool {
				gd, ok := n.(*ast.GenDecl)
				if !ok || gd.Tok != token.CONST {
					return true
				}
				for _, spec := range gd.Specs {
					vs := spec.(*ast.ValueSpec)
					for i, name := range vs.Names {
						if i < len(vs.Values) && isQuoteLiteral(vs.Values[i]) {
							quoteConsts[name.Name] = true
						}
					}
				}
				return true
			})
		}
		for _, f := range files {
			pkgNames := map[string]bool{}
			for _, imp := range f.Imports {
				path, _ := strconv.Unquote(imp.Path.Value)
				if path != "strings" && path != "bytes" {
					continue
				}
				name := path
				if imp.Name != nil {
					name = imp.Name.Name
				}
				pkgNames[name] = true
			}
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || !quoteFuncs[sel.Sel.Name] {
					return true
				}
				if pkg, ok := sel.X.(*ast.Ident); !ok || !pkgNames[pkg.Name] {
					return true
				}
				for _, arg := range call.Args {
					if isQuoteArg(arg, quoteConsts) {
						found = append(found, fset.Position(call.Pos()))
						break
					}
				}
				return true
			})
		}
	}
	return found, nil
}

// isQuoteArg reports whether arg is a single quote: a literal, a
// constant in quoteConsts, []byte or string of one, or a []byte
// composite literal holding only the quote rune.
func isQuoteArg(arg ast.Expr, quoteConsts map[string]bool) bool {
	if isQuoteLiteral(arg) {
		return true
	}
	if id, ok := arg.(*ast.Ident); ok {
		return quoteConsts[id.Name]
	}
	if conv, ok := arg.(*ast.CallExpr); ok && len(conv.Args) == 1 {
		if isByteSlice(conv.Fun) {
			return isQuoteArg(conv.Args[0], quoteConsts)
		}
		if id, ok := conv.Fun.(*ast.Ident); ok && id.Name == "string" {
			return isQuoteRune(conv.Args[0]) || isQuoteArg(conv.Args[0], quoteConsts)
		}
	}
	if cl, ok := arg.(*ast.CompositeLit); ok && isByteSlice(cl.Type) && len(cl.Elts) == 1 {
		return isQuoteRune(cl.Elts[0])
	}
	return false
}

func isByteSlice(e ast.Expr) bool {
	at, ok := e.(*ast.ArrayType)
	if !ok || at.Len != nil {
		return false
	}
	elt, ok := at.Elt.(*ast.Ident)
	return ok && elt.Name == "byte"
}

func isQuoteRune(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.CHAR {
		return false
	}
	v, _, _, err := strconv.UnquoteChar(lit.Value[1:len(lit.Value)-1], '\'')
	return err == nil && v == '\''
}

func isQuoteLiteral(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	v, err := strconv.Unquote(lit.Value)
	return err == nil && v == "'"
}

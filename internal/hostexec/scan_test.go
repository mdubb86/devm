package hostexec

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
)

// processStarters are, per import path, the names whose use starts a
// process, or builds the value that starts one.
var processStarters = map[string]map[string]bool{
	"os/exec":                 {"Command": true, "CommandContext": true, "Cmd": true},
	"os":                      {"StartProcess": true},
	"syscall":                 {"Exec": true, "ForkExec": true, "StartProcess": true},
	"golang.org/x/sys/unix":   {"Exec": true},
	"go.viam.com/utils/pexec": {"NewManagedProcess": true, "ProcessConfig": true},
	// devm's own wrappers that take the binary to run as a parameter:
	// each use is a process start whose binary the caller chooses.
	modulePath + "/internal/schema":  {"DefaultExec": true},
	modulePath + "/internal/mutagen": {"OSExec": true},
	modulePath + "/internal/host":    {"NewMutagenCLI": true},
}

// binaryHolders are, per import path, devm's types that hold the binary
// they later run in a field, and that field's name. A composite literal
// of the type, or an assignment to the field, chooses the binary, so
// each counts as a process start.
var binaryHolders = map[string]map[string]string{
	modulePath + "/internal/mutagen":      {"CLI": "Binary"},
	modulePath + "/internal/sandbox/tart": {"Tart": "Path"},
}

// holderFields are the binary fields' names, matched in every file.
func holderFields() map[string]bool {
	fields := map[string]bool{}
	for _, types := range binaryHolders {
		for _, field := range types {
			fields[field] = true
		}
	}
	return fields
}

// typeIn is a type expression and the holder imports of the file it is
// written in, which give its package-qualified names their meaning.
type typeIn struct {
	expr    ast.Expr
	holders map[string]map[string]string
}

// typeDecl is a package-level type declaration: its right-hand side,
// and whether it is an alias.
type typeDecl struct {
	typeIn
	alias bool
}

// modulePath is devm's module path, for its own packages' import paths.
const modulePath = "github.com/mdubb86/devm"

// processStarts counts, under root's dirs, every use of a
// processStarters name; every composite literal of a binaryHolders type
// (named directly, through an alias its package declares, or left out
// as a key or element of a literal whose type, or a named type its
// package declares, has holder keys or elements) and every conversion
// to one; and every assignment to a field with a binaryHolders field's
// name, in non-test Go code, keyed by "<file>:<function>" (the
// enclosing function, "Type.Method" for a method, "init" for a
// package-level declaration). A use counts whether it is called,
// referenced as a value, or used as a type, so a starter passed around
// as a function value is still seen.
func processStarts(root string, dirs ...string) (map[string]int, error) {
	counts := map[string]int{}
	fset := token.NewFileSet()
	// A package's files are read together: a type one file declares
	// (a named slice of a holder, an alias of one) is used in another.
	pkgs := map[string][]string{}
	var order []string
	for _, dir := range dirs {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			pkg := filepath.Dir(path)
			if _, ok := pkgs[pkg]; !ok {
				order = append(order, pkg)
			}
			pkgs[pkg] = append(pkgs[pkg], path)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	for _, pkg := range order {
		if err := countPackage(fset, root, pkgs[pkg], counts); err != nil {
			return nil, err
		}
	}
	return counts, nil
}

// countPackage adds to counts the process starts in one package's
// files; see processStarts.
func countPackage(fset *token.FileSet, root string, paths []string, counts map[string]int) error {
	files := make([]*ast.File, len(paths))
	holdersOf := make([]map[string]map[string]string, len(paths))
	types := map[string]typeDecl{}
	for i, path := range paths {
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files[i] = f
		holders := map[string]map[string]string{}
		for _, imp := range f.Imports {
			ip, _ := strconv.Unquote(imp.Path.Value)
			if t, ok := binaryHolders[ip]; ok {
				holders[importName(imp, ip)] = t
			}
		}
		holdersOf[i] = holders
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gd.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok {
					types[ts.Name.Name] = typeDecl{typeIn{ts.Type, holders}, ts.Assign.IsValid()}
				}
			}
		}
	}
	rel0 := strings.TrimPrefix(paths[0], root+"/")
	// A wrapper's own package refers to it without a qualifier.
	ownPath := modulePath + "/" + filepath.Dir(rel0)
	own := processStarters[ownPath]
	ownHolders := binaryHolders[ownPath]
	// Every file can assign a holder's binary field: a value of the type
	// reaches files that import neither package (a function's result),
	// so the field is matched by name alone.
	fields := holderFields()

	// isHolder reports whether t names a holder type, through a pointer,
	// parentheses or an alias the package declares.
	var isHolder func(t typeIn) bool
	isHolder = func(t typeIn) bool {
		switch x := t.expr.(type) {
		case *ast.SelectorExpr:
			pkg, ok := x.X.(*ast.Ident)
			return ok && t.holders[pkg.Name][x.Sel.Name] != ""
		case *ast.Ident:
			if ownHolders[x.Name] != "" {
				return true
			}
			d, ok := types[x.Name]
			return ok && d.alias && isHolder(d.typeIn)
		case *ast.StarExpr:
			return isHolder(typeIn{x.X, t.holders})
		case *ast.ParenExpr:
			return isHolder(typeIn{x.X, t.holders})
		}
		return false
	}
	// elements are the key and element types of an array, slice or map
	// type, through a name the package declares for one; ok is false
	// for any other type. An array's or slice's key is nil.
	var elements func(t typeIn) (key, elem typeIn, ok bool)
	elements = func(t typeIn) (typeIn, typeIn, bool) {
		switch x := t.expr.(type) {
		case *ast.ArrayType:
			return typeIn{}, typeIn{x.Elt, t.holders}, true
		case *ast.MapType:
			return typeIn{x.Key, t.holders}, typeIn{x.Value, t.holders}, true
		case *ast.ParenExpr:
			return elements(typeIn{x.X, t.holders})
		case *ast.Ident:
			if d, ok := types[x.Name]; ok {
				return elements(d.typeIn)
			}
		}
		return typeIn{}, typeIn{}, false
	}

	for i, f := range files {
		rel := strings.TrimPrefix(paths[i], root+"/")
		holders := holdersOf[i]
		local := map[string]map[string]bool{}
		for _, imp := range f.Imports {
			ip, _ := strconv.Unquote(imp.Path.Value)
			if names, ok := processStarters[ip]; ok {
				local[importName(imp, ip)] = names
			}
		}
		// elided counts, in a literal of type t, each key or element
		// literal that leaves its holder type out
		// ([]mutagen.CLI{{Binary: …}}, map[tart.Tart]int{{…}: 1}), at
		// any depth.
		var elided func(fn string, lit *ast.CompositeLit, t typeIn)
		elided = func(fn string, lit *ast.CompositeLit, t typeIn) {
			key, elem, ok := elements(t)
			if !ok {
				return
			}
			check := func(e ast.Expr, et typeIn) {
				if et.expr == nil {
					return
				}
				if u, ok := e.(*ast.UnaryExpr); ok {
					e = u.X
				}
				inner, ok := e.(*ast.CompositeLit)
				if !ok || inner.Type != nil {
					return
				}
				if isHolder(et) {
					counts[rel+":"+fn]++
				} else {
					elided(fn, inner, et)
				}
			}
			for _, e := range lit.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					check(kv.Key, key)
					e = kv.Value
				}
				check(e, elem)
			}
		}
		// The wrappers' own declarations are not uses.
		declared := map[*ast.Ident]bool{}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				declared[d.Name] = true
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					if vs, ok := spec.(*ast.ValueSpec); ok {
						for _, n := range vs.Names {
							declared[n] = true
						}
					}
				}
			}
		}
		count := func(fn string, n ast.Node) {
			ast.Inspect(n, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CompositeLit:
					if x.Type != nil {
						t := typeIn{x.Type, holders}
						if isHolder(t) {
							counts[rel+":"+fn]++
						}
						elided(fn, x, t)
					}
				case *ast.CallExpr:
					// A conversion to a holder type: tart.Tart(v).
					if len(x.Args) == 1 && isHolder(typeIn{x.Fun, holders}) {
						counts[rel+":"+fn]++
					}
				case *ast.AssignStmt:
					for _, lhs := range x.Lhs {
						if sel, ok := lhs.(*ast.SelectorExpr); ok && fields[sel.Sel.Name] {
							counts[rel+":"+fn]++
						}
					}
				case *ast.SelectorExpr:
					if pkg, ok := x.X.(*ast.Ident); ok && local[pkg.Name][x.Sel.Name] {
						counts[rel+":"+fn]++
					}
					// x.Sel names a field or a package member, never an
					// unqualified use.
					declared[x.Sel] = true
				case *ast.Ident:
					if own[x.Name] && !declared[x] {
						counts[rel+":"+fn]++
					}
				}
				return true
			})
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok {
				count("init", decl)
				continue
			}
			name := fd.Name.Name
			if fd.Recv != nil && len(fd.Recv.List) == 1 {
				t := fd.Recv.List[0].Type
				if star, ok := t.(*ast.StarExpr); ok {
					t = star.X
				}
				if id, ok := t.(*ast.Ident); ok {
					name = id.Name + "." + name
				}
			}
			count(name, fd)
		}
	}
	return nil
}

// importName is the name a file refers to the package at path by.
func importName(imp *ast.ImportSpec, path string) string {
	if imp.Name != nil {
		return imp.Name.Name
	}
	return path[strings.LastIndex(path, "/")+1:]
}

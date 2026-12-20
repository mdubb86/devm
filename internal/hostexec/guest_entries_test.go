package hostexec

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

// guestEntries are the places outside internal/sandbox/tart that run a
// command in a guest without guestexec.GuestExec, keyed like
// processStarts, with how many each has. The list only shrinks: each
// site moves onto guestexec.GuestExec and leaves it.
var guestEntries = map[string]int{
	"cmd/tart-mutagen-ssh/main.go:main":                                  1,
	"internal/image/builder.go:tartExecCleanup":                          1,
	"internal/image/builder.go:tartExecIdentity":                         1,
	"internal/image/builder.go:tartExecStdin":                            1,
	"internal/image/builder.go:tartRunner.powerOffAndWait":               1,
	"internal/image/builder.go:waitForReachable":                         1,
	"internal/reconcile/apply_live.go:pipeBundle":                        1,
	"internal/reconcile/apply_live.go:runTemplateDispatcher":             1,
	"internal/host/apply_packages.go:realPackagesApplier.tartExecScript": 1,
	"internal/host/refresh_bundle.go:guestBundleRefresh.pipe":            1,
	"internal/host/snapshot_runner.go:tartHookRunner.HookExists":         1,
	"internal/host/snapshot_runner.go:tartHookRunner.RunBackup":          1,
	"internal/host/snapshot_runner.go:tartHookRunner.RunRestore":         1,
	"internal/host/snapshot_runner.go:tartHookRunner.runLifecycle":       1,
	"internal/host/snapshot_runner.go:tartTarRunner.StatPath":            1,
	"internal/host/snapshot_runner.go:tartTarRunner.runTar":              1,
	"internal/host/vm.go:gracefulStopVM":                                 2,
}

// TestGuestEntriesShrinkOnly fails on a new way into the guest that
// bypasses guestexec.GuestExec, and on a guestEntries entry that no
// longer matches its site.
func TestGuestEntriesShrinkOnly(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	got, err := guestEntrySites(root)
	require.NoError(t, err)
	for site, n := range got {
		want, ok := guestEntries[site]
		if !ok {
			t.Errorf("%s enters the guest (%d) outside internal/sandbox/tart: run it through guestexec.GuestExec", site, n)
			continue
		}
		if n > want {
			t.Errorf("%s enters the guest %d times, more than guestEntries' %d: run the new one through guestexec.GuestExec", site, n, want)
		}
	}
	for site, want := range guestEntries {
		n := got[site]
		if n == 0 {
			t.Errorf("%s no longer enters the guest: remove it from guestEntries", site)
		} else if n < want {
			t.Errorf("%s enters the guest %d times: lower guestEntries' %d to match", site, n, want)
		}
	}
}

// guestFixtureBase is a module with devm's path holding a stand-in for
// tart.Tart, for the scan's shape tests.
var guestFixtureBase = map[string]string{
	"go.mod":        "module " + modulePath + "\n\ngo 1.25\n",
	"cmd/x/main.go": "package main\n\nfunc main() {}\n",
	"internal/sandbox/tart/tart.go": `package tart

type Tart struct{ Path string }
`,
}

func TestGuestEntrySitesShapes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  map[string]int
	}{
		{
			name: "a tart runner called with exec",
			files: map[string]string{"internal/p/p.go": `package p

import (
	"context"
	"os/exec"

	"` + tartPath + `"
)

func runTart(ctx context.Context, args ...string) error {
	return exec.CommandContext(ctx, "tart", args...).Run()
}

func runWith(tr *tart.Tart, args ...string) error { return exec.Command(tr.Path, args...).Run() }

func poweroff(ctx context.Context) error { return runTart(ctx, "exec", "vm", "poweroff") }

func list(ctx context.Context) error { return runTart(ctx, "list") }

func stop(tr *tart.Tart) error { return runWith(tr, "stop", "vm") }

func probe(tr *tart.Tart, vm string) error { return runWith(tr, "exec", vm, "true") }
`},
			want: map[string]int{
				"internal/p/p.go:poweroff": 1,
				"internal/p/p.go:probe":    1,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for _, files := range []map[string]string{guestFixtureBase, tc.files} {
				for rel, src := range files {
					path := filepath.Join(root, rel)
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
					require.NoError(t, os.WriteFile(path, []byte(src), 0o644))
				}
			}
			got, err := guestEntrySites(root)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// tartExecMethods are *tart.Tart's methods that run a command in a
// guest.
var tartExecMethods = map[string]bool{
	"Exec": true, "ExecStdin": true, "ExecStdinWithStdoutLimit": true,
	"ExecBinary": true, "ExecWithRetry": true,
}

const tartPath = modulePath + "/internal/sandbox/tart"

// guestEntrySites counts, in non-test Go code under root's cmd/ and
// internal/ outside internal/sandbox/tart, keyed like processStarts:
//   - every use of a tartExecMethods method of *tart.Tart, directly or
//     through an interface *tart.Tart satisfies;
//   - in a function processStarts finds a process start in, every
//     "exec" string literal when the function also names the tart
//     binary (the literal "tart" or a tart.Tart's Path field);
//   - every call to a tart runner (see tartRunners) with the string
//     literal "exec" among its arguments.
func guestEntrySites(root string) (map[string]int, error) {
	starts, err := processStarts(root, "cmd", "internal")
	if err != nil {
		return nil, err
	}
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
		Dir:  root,
	}
	pkgs, err := packages.Load(cfg, "./cmd/...", "./internal/...")
	if err != nil {
		return nil, err
	}
	for _, pkg := range pkgs {
		if len(pkg.Errors) > 0 {
			return nil, fmt.Errorf("load %s: %v", pkg.PkgPath, pkg.Errors)
		}
	}
	runners := tartRunners(pkgs)
	counts := map[string]int{}
	for _, pkg := range pkgs {
		if pkg.PkgPath == tartPath {
			continue
		}
		g := guestScan{
			info:    pkg.TypesInfo,
			tartPtr: pointerTo(pkg.Types, tartPath, "Tart"),
			runners: runners,
			starts:  starts,
			counts:  counts,
		}
		for _, f := range pkg.Syntax {
			rel, err := filepath.Rel(root, pkg.Fset.Position(f.Pos()).Filename)
			if err != nil {
				return nil, err
			}
			g.file(f, rel)
		}
	}
	return counts, nil
}

// tartRunners are, by types.Func.FullName, the functions that start a
// process with the tart binary (os/exec's Command or CommandContext,
// named by the literal "tart" or a tart.Tart's Path field) and pass one
// of their own parameters through to it: what tart runs is the
// caller's choice.
func tartRunners(pkgs []*packages.Package) map[string]bool {
	runners := map[string]bool{}
	for _, pkg := range pkgs {
		info := pkg.TypesInfo
		for _, f := range pkg.Syntax {
			for _, decl := range f.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				params := map[types.Object]bool{}
				for _, field := range fd.Type.Params.List {
					for _, n := range field.Names {
						params[info.Defs[n]] = true
					}
				}
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					fn := calleeFunc(info, call)
					if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != "os/exec" {
						return true
					}
					bin := map[string]int{"Command": 0, "CommandContext": 1}
					i, ok := bin[fn.Name()]
					if !ok || len(call.Args) <= i || !namesTartBinary(info, call.Args[i]) {
						return true
					}
					for _, a := range call.Args[i+1:] {
						if id, ok := a.(*ast.Ident); ok && params[info.Uses[id]] {
							runners[info.Defs[fd.Name].(*types.Func).FullName()] = true
						}
					}
					return true
				})
			}
		}
	}
	return runners
}

// calleeFunc is the function or method call calls, or nil.
func calleeFunc(info *types.Info, call *ast.CallExpr) *types.Func {
	var id *ast.Ident
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		id = fun
	case *ast.SelectorExpr:
		id = fun.Sel
	default:
		return nil
	}
	fn, _ := info.Uses[id].(*types.Func)
	return fn
}

// namesTartBinary reports whether e is the literal "tart" or a
// tart.Tart's Path field.
func namesTartBinary(info *types.Info, e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.BasicLit:
		return stringLit(x) == "tart"
	case *ast.SelectorExpr:
		return isTartPath(info, x)
	}
	return false
}

func isTartPath(info *types.Info, sel *ast.SelectorExpr) bool {
	s, ok := info.Selections[sel]
	return ok && s.Kind() == types.FieldVal && s.Obj().Name() == "Path" && isNamed(s.Recv(), tartPath, "Tart")
}

// stringLit is the value of a string literal, or "" for any other
// literal.
func stringLit(x *ast.BasicLit) string {
	if x.Kind != token.STRING {
		return ""
	}
	v, _ := strconv.Unquote(x.Value)
	return v
}

// pointerTo is *path.name as pkg's type checker knows it, or nil when
// pkg does not import path, directly or not.
func pointerTo(pkg *types.Package, path, name string) types.Type {
	seen := map[*types.Package]bool{}
	var find func(p *types.Package) types.Type
	find = func(p *types.Package) types.Type {
		if seen[p] {
			return nil
		}
		seen[p] = true
		if p.Path() == path {
			if obj, ok := p.Scope().Lookup(name).(*types.TypeName); ok {
				return types.NewPointer(obj.Type())
			}
			return nil
		}
		for _, imp := range p.Imports() {
			if t := find(imp); t != nil {
				return t
			}
		}
		return nil
	}
	return find(pkg)
}

// guestScan counts one package's guest entries; see guestEntrySites.
type guestScan struct {
	info           *types.Info
	tartPtr        types.Type
	runners        map[string]bool
	starts, counts map[string]int
}

// isMethodOf reports whether sel uses a method named in names whose
// receiver is ptr's type, or an interface ptr satisfies.
func (g guestScan) isMethodOf(sel *ast.SelectorExpr, ptr types.Type, path, typeName string, names map[string]bool) bool {
	s, ok := g.info.Selections[sel]
	if !ok || ptr == nil || (s.Kind() != types.MethodVal && s.Kind() != types.MethodExpr) {
		return false
	}
	fn, ok := s.Obj().(*types.Func)
	if !ok || !names[fn.Name()] {
		return false
	}
	recv := fn.Type().(*types.Signature).Recv().Type()
	if iface, ok := recv.Underlying().(*types.Interface); ok {
		return types.Implements(ptr, iface)
	}
	return isNamed(recv, path, typeName)
}

func (g guestScan) file(f *ast.File, rel string) {
	if strings.HasPrefix(rel, "internal/sandbox/tart/") {
		return
	}
	// A package-level declaration counts as "init", as in
	// processStarts; its uses are gathered across the file.
	var inits []ast.Decl
	for _, decl := range f.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok {
			inits = append(inits, decl)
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
		g.count(rel+":"+name, fd)
	}
	if len(inits) > 0 {
		g.count(rel+":init", &ast.File{Name: f.Name, Decls: inits})
	}
}

func (g guestScan) count(key string, n ast.Node) {
	execLits, namesTart := 0, false
	// runnerArgs are "exec" literals already counted as a tart runner's
	// argument.
	runnerArgs := map[*ast.BasicLit]bool{}
	ast.Inspect(n, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if g.isMethodOf(x, g.tartPtr, tartPath, "Tart", tartExecMethods) {
				g.counts[key]++
			}
			if isTartPath(g.info, x) {
				namesTart = true
			}
		case *ast.CallExpr:
			fn := calleeFunc(g.info, x)
			if fn == nil || !g.runners[fn.FullName()] {
				break
			}
			for _, a := range x.Args {
				if lit, ok := a.(*ast.BasicLit); ok && stringLit(lit) == "exec" {
					runnerArgs[lit] = true
					g.counts[key]++
				}
			}
		case *ast.BasicLit:
			switch stringLit(x) {
			case "exec":
				if !runnerArgs[x] {
					execLits++
				}
			case "tart":
				namesTart = true
			}
		}
		return true
	})
	if g.starts[key] > 0 && namesTart && execLits > 0 {
		g.counts[key] += execLits
	}
}

// isNamed reports whether t is path.name or *path.name.
func isNamed(t types.Type, path, name string) bool {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := t.(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == path && n.Obj().Name() == name
}

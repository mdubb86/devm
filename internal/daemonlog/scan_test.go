package daemonlog

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/boundary"
)

// daemonPackage reports whether the package at rel (relative to the
// module root) runs in the daemon: the host, operator and root classes;
// internal/route, which is shared but only the daemon uses; and
// internal/installer, whose serve command runs the daemon.
func daemonPackage(rel string) bool {
	if rel == "internal/route" || rel == "internal/installer" {
		return true
	}
	c, ok := boundary.ClassOf(boundary.Module + "/" + rel)
	return ok && (c == boundary.Host || c == boundary.Operator || c == boundary.Root)
}

// daemonPackageDirs lists, relative to root, every directory under
// root's dirs holding non-test Go code of a daemon package.
func daemonPackageDirs(root string, dirs ...string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, dir := range dirs {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel := strings.TrimPrefix(filepath.Dir(path), root+"/")
			if !seen[rel] && daemonPackage(rel) {
				seen[rel] = true
				out = append(out, rel)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// logCalls are the names a call's first argument is checked on: the
// daemonlog functions, and the Logf of the daemon's dedup loggers.
var logCalls = map[string]bool{"Infof": true, "Warnf": true, "Errorf": true, "Logf": true}

// scanCounts is what scanDaemonCode finds, each keyed by
// "<file>:<function>" ("Type.Method" for a method, "init" for a
// package-level declaration).
type scanCounts struct {
	// stdlibLog counts every use of the standard log package (a call,
	// a value, a type).
	stdlibLog map[string]int
	// literalContext counts every Infof, Warnf, Errorf or Logf call
	// whose first argument is context.Background() or context.TODO().
	literalContext map[string]int
}

// scanDaemonCode scans the non-test Go files directly in each of
// root's dirs (relative paths).
func scanDaemonCode(root string, dirs ...string) (scanCounts, error) {
	got := scanCounts{stdlibLog: map[string]int{}, literalContext: map[string]int{}}
	fset := token.NewFileSet()
	for _, dir := range dirs {
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			return got, err
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			rel := filepath.Join(dir, name)
			f, err := parser.ParseFile(fset, filepath.Join(root, rel), nil, parser.SkipObjectResolution)
			if err != nil {
				return got, err
			}
			scanFile(rel, f, got)
		}
	}
	return got, nil
}

func scanFile(rel string, f *ast.File, got scanCounts) {
	var logName, contextName string
	for _, imp := range f.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		switch path {
		case "log":
			// A dot import makes its calls bare names, which nothing
			// below can tell from the file's own: the import itself is
			// the use.
			if name == "." {
				got.stdlibLog[rel+":init"]++
			}
			logName = name
		case "context":
			contextName = name
		}
	}
	isPkg := func(e ast.Expr, pkg string) bool {
		id, ok := e.(*ast.Ident)
		return ok && pkg != "" && id.Name == pkg
	}
	isLiteralContext := func(e ast.Expr) bool {
		call, ok := e.(*ast.CallExpr)
		if !ok || len(call.Args) != 0 {
			return false
		}
		literal := func(name string) bool { return name == "Background" || name == "TODO" }
		// A dot import of context makes them bare calls.
		if id, ok := call.Fun.(*ast.Ident); ok {
			return contextName == "." && literal(id.Name)
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		return ok && isPkg(sel.X, contextName) && literal(sel.Sel.Name)
	}
	count := func(fn string, n ast.Node) {
		ast.Inspect(n, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr:
				if isPkg(x.X, logName) {
					got.stdlibLog[rel+":"+fn]++
				}
			case *ast.CallExpr:
				sel, ok := x.Fun.(*ast.SelectorExpr)
				if ok && logCalls[sel.Sel.Name] && len(x.Args) > 0 && isLiteralContext(x.Args[0]) {
					got.literalContext[rel+":"+fn]++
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
			if idx, ok := t.(*ast.IndexExpr); ok {
				t = idx.X
			}
			if id, ok := t.(*ast.Ident); ok {
				name = id.Name + "." + name
			}
		}
		count(name, fd)
	}
}

// The scanner sees each way the standard log package and a literal
// context can be written, so none of them gets past the conformance
// tests.
func TestScanDaemonCodeSeesEveryShape(t *testing.T) {
	for name, tc := range map[string]struct {
		src         string
		wantLog     map[string]int
		wantLiteral map[string]int
	}{
		"a log call": {`import "log"
func f() { log.Printf("x: %d", 1) }`, map[string]int{"p/x.go:f": 1}, map[string]int{}},
		"a renamed import": {`import stdlog "log"
func f() { stdlog.Println("x") }`, map[string]int{"p/x.go:f": 1}, map[string]int{}},
		"a method on a pointer and a generic receiver": {`import "log"
type T struct{}
type G[X any] struct{}
func (*T) m() { log.Print("x") }
func (G[X]) m() { log.Fatal("x") }`, map[string]int{"p/x.go:T.m": 1, "p/x.go:G.m": 1}, map[string]int{}},
		"a value and a type": {`import "log"
var w = log.Writer()
func f(l *log.Logger) {}`, map[string]int{"p/x.go:init": 1, "p/x.go:f": 1}, map[string]int{}},
		"a dot import": {`import . "log"
func f() { Printf("x") }`, map[string]int{"p/x.go:init": 1}, map[string]int{}},
		"slog is not the log package": {`import "log/slog"
func f() { slog.Info("x") }`, map[string]int{}, map[string]int{}},
		"literal contexts": {`import "context"
func f(ctx context.Context) {
	daemonlog.Infof(context.Background(), "x")
	daemonlog.Warnf(context.TODO(), "x")
	daemonlog.Errorf(context.Background(), "x")
	dedup.Logf(context.Background(), "key", "x")
	daemonlog.Infof(ctx, "x")
	daemonlog.Infof(daemonlog.WithProject(context.Background(), "p"), "x")
	other(context.Background())
}`, map[string]int{}, map[string]int{"p/x.go:f": 4}},
		"a dot import of context": {`import . "context"
func f() { daemonlog.Infof(Background(), "x"); daemonlog.Errorf(TODO(), "x") }`, map[string]int{}, map[string]int{"p/x.go:f": 2}},
		"a bare Background without a dot import is the file's own": {`import "context"
func Background() context.Context { return nil }
func f() { daemonlog.Infof(Background(), "x") }`, map[string]int{}, map[string]int{}},
		"a renamed context import": {`import stdctx "context"
func f() { daemonlog.Infof(stdctx.Background(), "x") }`, map[string]int{}, map[string]int{"p/x.go:f": 1}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, "p"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(root, "p", "x.go"), []byte("package p\n"+tc.src+"\n"), 0o644))
			got, err := scanDaemonCode(root, "p")
			require.NoError(t, err)
			assert.Equal(t, tc.wantLog, got.stdlibLog)
			assert.Equal(t, tc.wantLiteral, got.literalContext)
		})
	}
}

// Test files are not scanned: a test's own logging is not the daemon's.
func TestScanDaemonCodeSkipsTests(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "p"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "p", "x_test.go"), []byte("package p\nimport \"log\"\nfunc f() { log.Printf(\"x\") }\n"), 0o644))
	got, err := scanDaemonCode(root, "p")
	require.NoError(t, err)
	assert.Empty(t, got.stdlibLog)
	assert.Empty(t, got.literalContext)
}

// The daemon's packages are the host, operator and root classes,
// internal/route and internal/installer; the CLI, tools and other
// shared packages are not.
func TestDaemonPackage(t *testing.T) {
	for rel, want := range map[string]bool{
		"internal/host":         true,
		"internal/host/hostv1x": true,
		"internal/operator":     true,
		"internal/supervisor":   true,
		"internal/daemon":       true,
		"internal/route":        true,
		"internal/orchestrator": false,
		"cmd/devm":              false,
		"cmd/gdevm":             false,
		"cmd/devm-helper":       false,
		"internal/daemonlog":    false,
		"internal/installer":    true,
	} {
		assert.Equal(t, want, daemonPackage(rel), rel)
	}
}

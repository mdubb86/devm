package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stopHostOnly are what a stop or teardown does on the host: the CLI
// leaves them to the daemon. Each is a package's name, or a function's
// name called through any package.
var stopHostOnly = struct{ packages, funcs []string }{
	packages: []string{"tart", "mutagen", "sshkeys"},
	funcs:    []string{"RemoveStateCfg", "ReleaseProjectFolders"},
}

// The CLI's stop, teardown, reconcile and their shared rendering reach
// the host only through the daemon: none of their files uses tart,
// mutagen, the ssh keys or the host's project records, reconcile reads
// no working copy (the daemon applies the approved config), and the
// orchestrator keeps no stop or reconcile of its own.
func TestStopFiles_LeaveTheHostToTheDaemon(t *testing.T) {
	for _, file := range []string{"stop.go", "teardown.go", "host_stream.go", "reconcile.go"} {
		for _, use := range hostOnlyUses(t, file, stopHostOnly.packages, stopHostOnly.funcs) {
			t.Errorf("%s uses %s", file, use)
		}
	}
	for _, use := range hostOnlyUses(t, "reconcile.go", []string{"config"}, nil) {
		t.Errorf("reconcile.go uses %s", use)
	}
	for _, file := range []string{"stop.go", "snapshot_lifecycle.go", "reconcile.go"} {
		assert.NoFileExists(t, filepath.Join("..", "..", "internal", "orchestrator", file))
	}
}

// hostOnlyUses lists file's selector expressions whose package is one
// of packages, or whose name is one of funcs.
func hostOnlyUses(t *testing.T, file string, packages, funcs []string) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	require.NoError(t, err)
	var uses []string
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); ok && slices.Contains(packages, pkg.Name) {
			uses = append(uses, pkg.Name+"."+sel.Sel.Name)
		}
		if slices.Contains(funcs, sel.Sel.Name) {
			uses = append(uses, sel.Sel.Name)
		}
		return true
	})
	return uses
}

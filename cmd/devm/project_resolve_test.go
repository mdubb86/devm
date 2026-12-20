package main

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/identity"
)

// renamedWorkingCopy is a folder bound to project "real" whose synced
// devm.yaml the guest has rewritten to name project "guest".
func renamedWorkingCopy(t *testing.T) string {
	t.Helper()
	startResolveDaemon(t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"), []byte("project:\n  name: guest\n"), 0o644))
	require.NoError(t, host.BindFolder(cfg, "real", dir, failOnFolderSkip(t)))
	stubResolveProjectFn(t, "guest", dir)
	return dir
}

const renamedRefusal = "belongs to project real; devm.yaml now says guest"

// Every command family that acts on a project refuses a working copy
// the guest renamed, before it reaches the daemon or the VM.
func TestCommandsRefuseARenamedWorkingCopy(t *testing.T) {
	for name, run := range map[string]func(t *testing.T) error{
		"denials":             func(*testing.T) error { return runE(denialsCmd, nil) },
		"passthrough open":    func(*testing.T) error { return runE(passthroughOpenCmd, []string{"1m"}) },
		"passthrough close":   func(*testing.T) error { return runE(passthroughCloseCmd, nil) },
		"passthrough approve": func(*testing.T) error { return runE(passthroughApproveCmd, nil) },
		"passthrough deny":    func(*testing.T) error { return runE(passthroughDenyCmd, nil) },
		"snapshot":            func(*testing.T) error { return runE(snapshotCreateCmd, []string{"db"}) },
		"stop":                func(*testing.T) error { return runE(stopCmd, nil) },
		"teardown":            func(*testing.T) error { return runE(teardownCmd, nil) },
		"shell":               func(*testing.T) error { return runE(shellCmd, nil) },
		"exec":                func(*testing.T) error { return runE(execCmd, []string{"true"}) },
		"start":               func(*testing.T) error { return runE(startCmd, nil) },
		"reconcile":           func(*testing.T) error { return runE(reconcileCmd, nil) },
		"status":              func(*testing.T) error { return runE(statusCmd, nil) },
		"run":                 func(*testing.T) error { return runE(runCmd, []string{"build"}) },
		"volume ls":           func(*testing.T) error { return runE(volumeLsCmd, nil) },
		"cp":                  func(*testing.T) error { return runE(cpCmd, []string{"-", ":/home/devm/x"}) },
	} {
		t.Run(name, func(t *testing.T) {
			renamedWorkingCopy(t)
			err := run(t)
			require.Error(t, err)
			assert.Contains(t, err.Error(), renamedRefusal)
		})
	}
}

// The guest's name gets no secret: a set in the renamed folder is
// refused and stores nothing under either name.
func TestSecretSetRefusesARenamedWorkingCopy(t *testing.T) {
	renamedWorkingCopy(t)
	err := runE(secretSetCmd, []string{"TOKEN"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), renamedRefusal)
	for _, project := range []string{"real", "guest"} {
		names, err := client.New(cfg).SecretList(context.Background(), project)
		require.NoError(t, err)
		assert.Empty(t, names)
	}
}

// A proposal from the renamed folder is refused before it is sent.
func TestProposeRefusesARenamedWorkingCopy(t *testing.T) {
	renamedWorkingCopy(t)
	var code int
	out := captureStderr(t, func() { code = runPropose(t.Context(), client.New(identity.Prod), "") })
	assert.Equal(t, 2, code)
	assert.NotContains(t, out, "propose:", "the proposal was never sent")
}

func runE(c *cobra.Command, args []string) error {
	c.SetContext(context.Background())
	return c.RunE(c, args)
}

var (
	discoverCall    = regexp.MustCompile(`discoverProjectFn\(\)`)
	workingCopyLoad = regexp.MustCompile(`config\.Load\(`)
)

// Every command that acts on a project finds it through resolveProject:
// only the resolver discovers the project folder, and no command parses
// the working copy.
func TestEveryProjectCommandResolvesThroughResolveProject(t *testing.T) {
	// No command parses the working copy: the daemon validates it and
	// renders approve's review.
	workingCopyReaders := map[string]bool{}
	discoverers := map[string]bool{
		"project_resolve.go": true, "project_discovery.go": true,
		"approve.go": true, "validate.go": true,
	}
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		require.NoError(t, err)
		src := string(b)
		if discoverCall.MatchString(src) && !discoverers[f] {
			t.Errorf("%s finds its project without resolveProject", f)
		}
		if workingCopyLoad.MatchString(src) && !workingCopyReaders[f] {
			t.Errorf("%s parses the working copy; the daemon reads devm.yaml", f)
		}
	}
}

// With no daemon there is nothing to say which project the folder
// belongs to: the command fails saying the daemon is not running.
func TestResolveProject_DaemonDown(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sapi-down-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	project := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(project, "devm.yaml"), []byte("project:\n  name: p\n"), 0o644))
	stubResolveProjectFn(t, "p", project)

	_, err = resolveProject(identity.Prod)
	var down *client.DaemonDownError
	require.ErrorAs(t, err, &down)
	assert.Equal(t, "the devm daemon is not running (nothing answers on "+identity.Prod.SocketPath()+"); start it with `devm service start`", err.Error())
}

// cliPackageDirs are the CLI's packages, relative to cmd/devm.
var cliPackageDirs = []string{".", "../../internal/orchestrator"}

// configUses are the names of internal/config and internal/schema the
// CLI may use: every command reads only project.name from devm.yaml and
// leaves the rest to the daemon.
var configUses = []string{"config.ReadProjectName", "config.ErrNoConfig"}

// configPackages are the import paths configUses names, by name.
var configPackages = map[string]string{
	"github.com/mdubb86/devm/internal/config": "config",
	"github.com/mdubb86/devm/internal/schema": "schema",
}

func TestCLIReadsOnlyTheProjectName(t *testing.T) {
	var files []string
	for _, dir := range cliPackageDirs {
		matches, err := filepath.Glob(filepath.Join(dir, "*.go"))
		require.NoError(t, err)
		require.NotEmpty(t, matches, dir)
		files = append(files, matches...)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		require.NoError(t, err)
		imported := map[string]string{}
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			require.NoError(t, err)
			pkg, ok := configPackages[path]
			if !ok {
				continue
			}
			name := pkg
			if imp.Name != nil {
				name = imp.Name.Name
			}
			imported[name] = pkg
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); ok && imported[id.Name] != "" {
				if use := imported[id.Name] + "." + sel.Sel.Name; !slices.Contains(configUses, use) {
					t.Errorf("%s uses %s; the daemon reads devm.yaml", file, use)
				}
			}
			return true
		})
	}
}

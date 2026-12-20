package mutagen

import (
	"go/ast"
	"go/types"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

// Every flush in devm goes through CLI.Flush, which reconnects the
// session and waits for it to synchronize first: mutagen refuses a flush
// before then. Nothing outside it runs `mutagen sync flush` or calls
// syncFlush.
func TestEveryFlushGoesThroughFlush(t *testing.T) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}").Output()
	require.NoError(t, err)
	root := strings.TrimSpace(string(out))
	rawFlush := regexp.MustCompile(`"sync",\s*"flush"`)
	call := regexp.MustCompile(`\.syncFlush\(`)
	var raw, calls []string
	for _, dir := range []string{"cmd", "internal"} {
		require.NoError(t, filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			for range rawFlush.FindAllIndex(b, -1) {
				raw = append(raw, rel)
			}
			for range call.FindAllIndex(b, -1) {
				calls = append(calls, rel)
			}
			return nil
		}))
	}
	flushGo := filepath.Join("internal", "mutagen", "flush.go")
	assert.Equal(t, []string{flushGo}, raw, "only syncFlush runs `mutagen sync flush`")
	assert.Equal(t, []string{flushGo}, calls, "only CLI.Flush calls syncFlush")
}

// Every flush runs in the daemon, under the project lock, so a stop or
// start cannot pause or resume a session in the middle of one; the CLI
// never flushes. The test builds the type-resolved static call graph of cmd/ and internal/ and finds
// every function that flushes, directly or through any chain of calls:
// CLI.Flush, syncFlush and RetireUnlabeled, then everything that reaches
// them (FlushAll, StopPhase, SetupVolumesPhase, reconcile.ApplyLive, the
// route handlers, ...). Each must be daemon-side: in internal/host,
// internal/mutagen or internal/reconcile (whose flushing apply only the
// daemon's reconcile handler reaches), or the daemon's entry point. A
// CLI-side function that calls or takes a reference to any of them
// fails the test.
//
// Its limit: a call through an interface method links to the interface
// method, not to the implementations, so a flushing implementation
// reached only through an interface (the daemon's ApplyLiver is one) is
// not followed to its callers. The implementation itself is still
// checked, so one defined outside the daemon side still fails.
func TestOnlyTheDaemonFlushes(t *testing.T) {
	const mod = "github.com/mdubb86/devm/"
	pkgs, err := packages.Load(&packages.Config{
		Mode: packages.NeedName | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
		Dir:  "../..",
	}, "./cmd/...", "./internal/...")
	require.NoError(t, err)
	require.Zero(t, packages.PrintErrors(pkgs), "the packages must load")

	// Calls, keyed by the calling function's full name; a package's
	// top-level declarations other than functions count as its init.
	graph := map[string]map[string]bool{}
	for _, p := range pkgs {
		for _, f := range p.Syntax {
			for _, decl := range f.Decls {
				caller := p.PkgPath + ".init"
				if fd, ok := decl.(*ast.FuncDecl); ok {
					obj, ok := p.TypesInfo.Defs[fd.Name].(*types.Func)
					require.True(t, ok, fd.Name.Name)
					caller = obj.FullName()
				}
				if graph[caller] == nil {
					graph[caller] = map[string]bool{}
				}
				// Every reference to a function counts, not only a call:
				// a method value (f := cli.Flush) or a function passed on
				// flushes wherever it is called.
				ast.Inspect(decl, func(n ast.Node) bool {
					if id, ok := n.(*ast.Ident); ok {
						if fn, ok := p.TypesInfo.Uses[id].(*types.Func); ok {
							graph[caller][fn.FullName()] = true
						}
					}
					return true
				})
			}
		}
	}

	flushes := map[string]bool{
		"(*" + mod + "internal/mutagen.CLI).Flush":           true,
		"(*" + mod + "internal/mutagen.CLI).syncFlush":       true,
		"(*" + mod + "internal/mutagen.CLI).RetireUnlabeled": true,
	}
	for changed := true; changed; {
		changed = false
		for caller, calls := range graph {
			if flushes[caller] {
				continue
			}
			for callee := range calls {
				if flushes[callee] {
					flushes[caller], changed = true, true
					break
				}
			}
		}
	}
	require.True(t, flushes[mod+"internal/host.FlushAll"], "the call graph must see FlushAll flush")

	daemonPkgs := []string{mod + "internal/host.", mod + "internal/mutagen.", mod + "internal/reconcile."}
	daemonEntry := "(*" + mod + "internal/installer.kardianosProgram).Start"
	var outside []string
	for fn := range flushes {
		name := strings.TrimPrefix(strings.TrimPrefix(fn, "("), "*")
		daemon := false
		for _, p := range daemonPkgs {
			daemon = daemon || strings.HasPrefix(name, p)
		}
		if daemon || fn == daemonEntry {
			continue
		}
		outside = append(outside, strings.TrimPrefix(fn, mod))
	}
	sort.Strings(outside)
	assert.Empty(t, outside, "these flush outside the daemon: flush in a daemon operation instead")
}

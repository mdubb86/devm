package boundary

import (
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

// installerImporter is the one package, relative to Module, that may
// import the installer.
const installerImporter = "cmd/devm"

// forbidden reports whether a package of class from may not reach one
// of class to. The CLI reaches neither half nor the root, and no class
// may import the installer: violations lets installerImporter alone
// through, by path.
func forbidden(from, to Class) bool {
	if to == Installer {
		return true
	}
	switch from {
	case Operator:
		return to == Host
	case Host:
		return to == Operator
	case CLI:
		return to == Host || to == Operator || to == Root
	case Shared:
		return to == Host || to == Operator
	}
	return false
}

// loadGraph loads devm's non-test packages and everything they import.
// It sees only the files the build platform's GOOS and GOARCH select:
// an import made only in a file for another platform is not in the
// graph.
func loadGraph(t *testing.T) []*packages.Package {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedImports | packages.NeedDeps,
		Dir:  root,
	}
	pkgs, err := packages.Load(cfg, "./cmd/...", "./internal/...", "./tools/...")
	require.NoError(t, err)
	for _, pkg := range pkgs {
		require.Empty(t, pkg.Errors, "load %s", pkg.PkgPath)
	}
	return pkgs
}

func rel(importPath string) string {
	return strings.TrimPrefix(importPath, Module+"/")
}

func inModule(importPath string) bool {
	return strings.HasPrefix(importPath, Module+"/")
}

// violations returns every forbidden reach from any devm package in
// pkgs or their imports, keyed "from → to", with the import chain that
// makes it. Each chain stops at its first forbidden package, since what
// lies behind it is that package's own violation, and at the installer:
// the walk from installerImporter goes no further, and any other
// package reaching it is a violation.
func violations(pkgs []*packages.Package) map[string]string {
	var all []*packages.Package
	packages.Visit(pkgs, func(pkg *packages.Package) bool {
		if inModule(pkg.PkgPath) {
			all = append(all, pkg)
		}
		return true
	}, nil)
	got := map[string]string{}
	for _, pkg := range all {
		from, ok := ClassOf(pkg.PkgPath)
		if !ok {
			continue
		}
		chains := map[string][]string{pkg.PkgPath: {rel(pkg.PkgPath)}}
		queue := []*packages.Package{pkg}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			paths := make([]string, 0, len(cur.Imports))
			for path := range cur.Imports {
				paths = append(paths, path)
			}
			sort.Strings(paths)
			for _, path := range paths {
				if _, seen := chains[path]; seen || !inModule(path) {
					continue
				}
				chain := append(append([]string{}, chains[cur.PkgPath]...), rel(path))
				chains[path] = chain
				to, ok := ClassOf(path)
				if ok && to == Installer && rel(pkg.PkgPath) == installerImporter {
					continue
				}
				if ok && forbidden(from, to) {
					got[rel(pkg.PkgPath)+" → "+rel(path)] = strings.Join(chain, " → ")
					continue
				}
				queue = append(queue, cur.Imports[path])
			}
		}
	}
	return got
}

// TestImportGraph fails when a package reaches, through any chain of
// imports, a package its class may not: operator and host may not reach
// each other, the CLI reaches neither half nor the root, shared code
// reaches neither half, and only cmd/devm may import the installer.
// The walk stops at the installer, so what cmd/devm reaches through it
// is not a crossing.
func TestImportGraph(t *testing.T) {
	got := violations(loadGraph(t))
	keys := make([]string, 0, len(got))
	for k := range got {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		t.Errorf("%s (via %s)", k, got[k])
	}
}

// TestEveryPackageClassified fails on a devm package, loaded or
// imported, that Packages and the prefixes don't place, and on a
// Packages entry that names no package or sits under a prefix, so each
// package has exactly one class.
func TestEveryPackageClassified(t *testing.T) {
	seen := map[string]bool{}
	packages.Visit(loadGraph(t), func(pkg *packages.Package) bool {
		if inModule(pkg.PkgPath) {
			seen[pkg.PkgPath] = true
		}
		return true
	}, nil)
	var missing []string
	for path := range seen {
		if _, ok := ClassOf(path); !ok {
			missing = append(missing, rel(path))
		}
	}
	sort.Strings(missing)
	require.Empty(t, missing, "add these to boundary.Packages")
	for path := range Packages {
		if !seen[Module+"/"+path] {
			t.Errorf("Packages names %s, which no devm package imports or is: delete it", path)
		}
		for _, p := range prefixes {
			if path == strings.TrimSuffix(p.prefix, "/") || strings.HasPrefix(path, p.prefix) {
				t.Errorf("Packages names %s, which the %s prefix already classes", path, p.prefix)
			}
		}
	}
}

// A prefix classes the package at its own path, and no package whose
// path merely starts with the same letters.
func TestClassOf_PrefixOwnPath(t *testing.T) {
	c, ok := ClassOf(Module + "/internal/operator")
	require.True(t, ok)
	require.Equal(t, Operator, c)

	c, ok = ClassOf(Module + "/internal/operatorx")
	require.False(t, ok && c == Operator, "internal/operatorx is not under the operator prefix")
}

// TestHalvesTestsStayOnTheirSide fails when a test of an operator or a
// host package reaches, through any chain of imports, a package its
// class may not. TestImportGraph reads non-test files only, so this is
// the check that keeps each half's tests on its own side.
func TestHalvesTestsStayOnTheirSide(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	for _, tree := range []struct {
		pattern string
		class   Class
	}{
		{"./internal/operator/...", Operator},
		{"./internal/host/...", Host},
	} {
		cfg := &packages.Config{
			Mode:  packages.NeedName | packages.NeedImports | packages.NeedDeps | packages.NeedForTest,
			Dir:   root,
			Tests: true,
		}
		pkgs, err := packages.Load(cfg, tree.pattern)
		require.NoError(t, err)
		var loaded int
		for _, pkg := range pkgs {
			require.Empty(t, pkg.Errors, "load %s", pkg.ID)
			if c, ok := ClassOf(pkg.PkgPath); ok && c == tree.class {
				loaded++
			}
		}
		require.NotZero(t, loaded, "no %s package loaded from %s", tree.class, tree.pattern)

		for _, pkg := range pkgs {
			// A test binary's generated main has the path "<pkg>.test"
			// and imports only the package's test variants, which are
			// loaded and walked here in their own right.
			if pkg.ID == pkg.PkgPath && strings.HasSuffix(pkg.PkgPath, ".test") {
				continue
			}
			// A test variant (ID "<pkg> [<pkg>.test]") shares its
			// package's PkgPath, but an external test package's PkgPath
			// is "<pkg>_test": both name the package they test in
			// ForTest, and take its class.
			classPath := pkg.PkgPath
			if pkg.ForTest != "" {
				classPath = pkg.ForTest
			}
			from, ok := ClassOf(classPath)
			if !ok {
				t.Errorf("%s has no class: add it to boundary.Packages", pkg.ID)
				continue
			}
			chains := map[string][]string{pkg.ID: {pkg.ID}}
			queue := []*packages.Package{pkg}
			for len(queue) > 0 {
				cur := queue[0]
				queue = queue[1:]
				paths := make([]string, 0, len(cur.Imports))
				for path := range cur.Imports {
					paths = append(paths, path)
				}
				sort.Strings(paths)
				for _, path := range paths {
					dep := cur.Imports[path]
					if _, seen := chains[dep.ID]; seen || !inModule(dep.PkgPath) {
						continue
					}
					chain := append(append([]string{}, chains[cur.ID]...), rel(dep.PkgPath))
					chains[dep.ID] = chain
					if to, ok := ClassOf(dep.PkgPath); ok && forbidden(from, to) {
						t.Errorf("%s (%s) reaches %s package %s (via %s)", pkg.ID, from, to, rel(dep.PkgPath), strings.Join(chain, " → "))
						continue
					}
					queue = append(queue, dep)
				}
			}
		}
	}
}

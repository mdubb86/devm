package boundary

import (
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

// graph builds a package graph from edges {from, to}, each path
// relative to Module, and returns every package it names.
func graph(edges ...[2]string) []*packages.Package {
	byPath := map[string]*packages.Package{}
	pkg := func(path string) *packages.Package {
		full := Module + "/" + path
		if p, ok := byPath[full]; ok {
			return p
		}
		p := &packages.Package{ID: full, PkgPath: full, Imports: map[string]*packages.Package{}}
		byPath[full] = p
		return p
	}
	for _, e := range edges {
		from, to := pkg(e[0]), pkg(e[1])
		from.Imports[to.PkgPath] = to
	}
	roots := make([]*packages.Package, 0, len(byPath))
	for _, p := range byPath {
		roots = append(roots, p)
	}
	return roots
}

func TestViolations_StopsAtTheInstaller(t *testing.T) {
	got := violations(graph(
		[2]string{"cmd/devm", "internal/installer"},
		[2]string{"internal/installer", "internal/host"},
	))
	require.Empty(t, got)
}

// The installer stops the CLI's walk, not the walks of the packages
// behind it: a crossing past the installer is still that package's own.
func TestViolations_TheInstallerHidesNothingBehindIt(t *testing.T) {
	got := violations(graph(
		[2]string{"cmd/devm", "internal/installer"},
		[2]string{"internal/installer", "internal/route"},
		[2]string{"internal/route", "internal/host"},
	))
	require.Equal(t, map[string]string{
		"internal/route → internal/host": "internal/route → internal/host",
	}, got)
}

func TestViolations_CLIMayNotReachOperatorOrRoot(t *testing.T) {
	for _, to := range []string{"internal/operator", "internal/daemon"} {
		t.Run(to, func(t *testing.T) {
			got := violations(graph([2]string{"cmd/devm", to}))
			require.Len(t, got, 1)
			require.Contains(t, got, "cmd/devm → "+to)
		})
	}
}

// Only cmd/devm may import the installer: another CLI package doing so
// would reach the host through it.
func TestViolations_OnlyCmdDevmImportsTheInstaller(t *testing.T) {
	for _, from := range []string{"internal/orchestrator", "internal/client", "internal/operator", "internal/host", "internal/route", "internal/daemon", "cmd/gdevm"} {
		t.Run(from, func(t *testing.T) {
			got := violations(graph([2]string{from, "internal/installer"}))
			require.Equal(t, map[string]string{
				from + " → internal/installer": from + " → internal/installer",
			}, got)
		})
	}
}

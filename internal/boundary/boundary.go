// Package boundary classifies every devm package by which side of the
// daemon split it belongs to: the host, which drives VMs and runs as
// root; the operator, which faces the user's browser; the CLI; code
// shared by all of them; and the binaries that may reach anything.
// TestImportGraph enforces which class may import which.
package boundary

import "strings"

// Module is devm's module path; Packages keys are relative to it.
const Module = "github.com/mdubb86/devm"

// Class is the side of the split a package belongs to.
type Class string

const (
	// Host packages drive the VM and the host and may not reach the
	// operator.
	Host Class = "host"
	// Operator packages face the user and may not reach the host.
	Operator Class = "operator"
	// CLI packages talk to the daemon over its API and may not reach
	// the host.
	CLI Class = "cli"
	// Shared packages are imported from both halves, so they may reach
	// neither.
	Shared Class = "shared"
	// Installer packages install and start the daemons; they may reach
	// anything, and only cmd/devm may import them.
	Installer Class = "installer"
	// Root packages wire the halves together; they may reach anything.
	Root Class = "root"
	// Tool packages are standalone binaries and build tools; they may
	// reach anything.
	Tool Class = "tool"
)

// prefixes class whole subtrees, each prefix's own package among them,
// including packages not yet written.
var prefixes = []struct {
	prefix string
	class  Class
}{
	{"internal/host/", Host},
	{"internal/operator/", Operator},
	{"tools/", Tool},
}

// Packages classes each package outside the prefixed subtrees, keyed by
// import path relative to Module.
var Packages = map[string]Class{
	"internal/approve":               Host,
	"internal/bundlerefresh":         Host,
	"internal/caenv":                 Host,
	"internal/devmbundle":            Host,
	"internal/docker":                Host,
	"internal/guestexec":             Host,
	"internal/hostinfo":              Host,
	"internal/image":                 Host,
	"internal/ironproxy":             Host,
	"internal/ironproxy/transformv1": Host,
	"internal/mutagen":               Host,
	"internal/mutagen/mutagentest":   Host,
	"internal/policymatch":           Host,
	"internal/provision":             Host,
	"internal/recipes":               Host,
	"internal/reconcile":             Host,
	"internal/render":                Host,
	"internal/sandbox/tart":          Host,
	"internal/secret":                Host,
	"internal/setsidshim":            Host,
	"internal/snapshot":              Host,
	"internal/softnet":               Host,
	"internal/supervisor":            Host,
	"internal/syncguard":             Host,
	"internal/tartmutagenssh":        Host,

	"internal/installer": Installer,

	"internal/daemon":            Root,
	"internal/daemon/daemontest": Root,

	"cmd/devm":              CLI,
	"internal/client":       CLI,
	"internal/orchestrator": CLI,

	"cmd/demo-shell-ux":    Tool,
	"cmd/devm-docker-shim": Tool,
	"cmd/devm-helper":      Tool,
	"cmd/devm-runc-shim":   Tool,
	"cmd/devm-setsid-shim": Tool,
	"cmd/devm-testproxy":   Tool,
	"cmd/gdevm":            Tool,
	"cmd/tart-mutagen-ssh": Tool,

	"image":                            Shared,
	"internal/boundary":                Shared,
	"internal/config":                  Shared,
	"internal/cronspec":                Shared,
	"internal/daemonlog":               Shared,
	"internal/devmca":                  Shared,
	"internal/gittest":                 Shared,
	"internal/gofmtcheck":              Shared,
	"internal/guestbin":                Shared,
	"internal/guesthost":               Shared,
	"internal/guestpath":               Shared,
	"internal/helper":                  Shared,
	"internal/helper/helperwire":       Shared,
	"internal/hostapi":                 Shared,
	"internal/hostapi/hostv1":          Shared,
	"internal/hostexec":                Shared,
	"internal/identity":                Shared,
	"internal/logstore":                Shared,
	"internal/maccheck":                Shared,
	"internal/mutagen/syncname":        Shared,
	"internal/porttest":                Shared,
	"internal/procid":                  Shared,
	"internal/projectdir":              Shared,
	"internal/projectname":             Shared,
	"internal/release":                 Shared,
	"internal/repohelpers":             Shared,
	"internal/route":                   Shared,
	"internal/schema":                  Shared,
	"internal/scriptfile":              Shared,
	"internal/scripts":                 Shared,
	"internal/setsidshim/shimargs":     Shared,
	"internal/shellquote":              Shared,
	"internal/skills":                  Shared,
	"internal/sshkeys":                 Shared,
	"internal/status":                  Shared,
	"internal/syncguard/syncguardtest": Shared,
	"internal/termsafe":                Shared,
	"internal/wire":                    Shared,
}

// ClassOf returns the class of the package at the full importPath. A
// path outside Module has no class.
func ClassOf(importPath string) (Class, bool) {
	rel, ok := strings.CutPrefix(importPath, Module+"/")
	if !ok {
		return "", false
	}
	if c, ok := Packages[rel]; ok {
		return c, true
	}
	for _, p := range prefixes {
		if rel == strings.TrimSuffix(p.prefix, "/") || strings.HasPrefix(rel, p.prefix) {
			return p.class, true
		}
	}
	return "", false
}

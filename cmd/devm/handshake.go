package main

import (
	"context"
	"fmt"
	"os"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/wire"
)

// daemonHandshake does the daemon-sync fingerprint check (same as
// requireDaemonInSync — kept in cmd/devm because it needs the package
// Fingerprint var) and, when the daemon reports this
// project's iron-proxy unhealthy, warns on stderr — reporting only, never
// mutating. The daemon heals a dead iron-proxy itself; `devm reconcile`
// heals what it cannot.
//
// ident is the daemon identity (prod vs. e2e); callers pass their own
// captured ident because their project config shadows the
// package-level identity cfg. projectName is the project whose
// iron-proxy health is checked; it takes only the name so `devm stop`
// and `devm teardown` can handshake for a project whose config no
// longer loads.
func daemonHandshake(ctx context.Context, ident identity.Config, projectName string) error {
	c := client.New(ident)
	hs, err := c.Handshake(ctx, projectName)
	if err != nil {
		return nil // daemon down/unreachable — tolerated
	}
	if err := checkDaemonBuild(hs.Build); err != nil {
		return err
	}
	if hs.Proxy != nil && hs.Proxy.Status != wire.ProxyOK && vmIsRunning(ctx, c, projectName) {
		// Skipped when the VM is stopped: `devm start` respawns
		// iron-proxy fresh, so the drift is transient and not actionable. If we can't tell
		// (endpoint missing, error), default to warning so real drift on
		// warm-attach paths still surfaces.
		fmt.Fprintf(os.Stderr, "warning: iron-proxy for %s is %s — run 'devm reconcile' to restore\n", projectName, hs.Proxy.Status)
	}
	return nil
}

// handshakeProject is how a command that acts on the cwd's project in
// the daemon begins: it checks the daemon is in sync before asking it
// anything (a daemon from another build answers differently), resolves
// the project, and warns when the project's iron-proxy is unhealthy
// (daemonHandshake).
func handshakeProject(ctx context.Context, ident identity.Config) (LocalProject, error) {
	if err := daemonInSync(ctx, ident); err != nil {
		return LocalProject{}, err
	}
	project, err := resolveProject(ident)
	if err != nil {
		return LocalProject{}, err
	}
	if err := daemonHandshake(ctx, ident, project.Name); err != nil {
		return LocalProject{}, err
	}
	return project, nil
}

// vmIsRunning asks the daemon whether the project's VM is currently up.
// Returns true on any error so callers err on the side of surfacing drift
// warnings when the state is unknowable.
func vmIsRunning(ctx context.Context, c *client.Client, projectName string) bool {
	resp, err := c.VMStatus(ctx, projectName)
	if err != nil {
		return true
	}
	return resp.GetRunning()
}

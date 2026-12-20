package host

import (
	"context"

	"github.com/mdubb86/devm/internal/route"
)

// removeProjectRoutes drops every route of name from the live table and
// lets the LAN listener go when no exposed route is left.
func removeProjectRoutes(ctx context.Context, routes *route.Routes, proxy *ProxyServer, name string) {
	routes.Remove(name)
	// The project has no routes left, so a listener failure is another
	// project's, logged by reconcileLANFor.
	_ = reconcileLANFor(ctx, proxy, routes, name, nil)
}

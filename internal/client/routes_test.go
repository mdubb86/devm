package client

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/route"
)

// routesDaemon answers /routes with routes, keyed by project.
func routesDaemon(t *testing.T, routes map[string][]route.Route) *Client {
	t.Helper()
	body, err := json.Marshal(routes)
	require.NoError(t, err)
	return fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/routes" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	})
}

// TestRoutingStatusFromDaemon_DialUsesBackendHost verifies a proxied
// route's Dial is its BackendHost and port, and a direct route, which
// the proxy never dials, shows as "direct".
func TestRoutingStatusFromDaemon_DialUsesBackendHost(t *testing.T) {
	c := routesDaemon(t, map[string][]route.Route{"proj": {
		{Hostname: "api.test", BackendHost: "127.42.0.7", BackendPort: 8080},
		{Hostname: "db.test", BackendPort: 5432, Direct: true},
	}})

	rs, err := c.RoutingStatusFromDaemon(context.Background())
	require.NoError(t, err)
	dials := map[string]string{}
	for _, r := range rs.Routes {
		dials[r.Hostname] = r.Dial
	}
	assert.Equal(t, map[string]string{"api.test": "127.42.0.7:8080", "db.test": "direct"}, dials)
}

// TestRoutingStatusFromDaemon_CountsLANExposedRoutes verifies
// LANExposedCount reflects the number of ExposeHost routes across all
// projects — the signal `devm status`'s LAN listener row renders from.
func TestRoutingStatusFromDaemon_CountsLANExposedRoutes(t *testing.T) {
	c := routesDaemon(t, map[string][]route.Route{
		"proj-a": {
			{Hostname: "api.test", BackendPort: 8080, ExposeHost: true},
			{Hostname: "internal.test", BackendPort: 9090},
		},
		"proj-b": {
			{Hostname: "web.test", BackendPort: 3000, ExposeHost: true},
		},
	})

	rs, err := c.RoutingStatusFromDaemon(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, rs.LANExposedCount)
}

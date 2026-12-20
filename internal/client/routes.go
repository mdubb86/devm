package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"

	"github.com/mdubb86/devm/internal/route"
)

// RoutingStatus is what `devm status` displays for the Routing
// section. RoutingStatusFromDaemon builds it from the daemon's /routes
// answer.
type RoutingStatus struct {
	Proxy          string         `json:"proxy"`
	ProxyReachable bool           `json:"proxy_reachable"`
	Routes         []RoutingEntry `json:"routes"`
	// LANExposedCount is the number of routes (across all projects)
	// with ExposeHost=true — i.e. how many hostnames are opted into
	// the shared LAN dispatcher (0.0.0.0:route.LANDispatchPort).
	// Daemon-scope, not per-project: reconcileLAN binds the listener
	// whenever this is > 0 and stops it when it drops to 0, so the count
	// alone tells the CLI whether the listener is bound. Computed from
	// /routes rather than a dedicated endpoint — the data's already in
	// that response.
	LANExposedCount int `json:"lan_exposed_count"`
}

// RoutingEntry is one row of the routing section in `devm status`.
type RoutingEntry struct {
	Hostname string `json:"hostname"`
	Dial     string `json:"dial"`
	// Project is the owning project ID. Needed by the format layer to
	// recognize the reserved files.<project>.<tld> filestash route
	// (IsReservedFilesHostname), which — unlike the `_devm.` prefix
	// family — can't be identified from the hostname alone.
	Project string `json:"project,omitempty"`
}

// RoutingStatusFromDaemon queries the daemon's /routes endpoint and
// composes a RoutingStatus suitable for `devm status` rendering.
// The daemon being reachable implies the proxy is alive; we report
// "proxy: devm" and ProxyReachable: true.
//
// When the daemon is down or returns an error, the caller should
// substitute a zero RoutingStatus (Proxy: "" + ProxyReachable: false)
// — the formatRouting code handles that as "unreachable".
func (c *Client) RoutingStatusFromDaemon(ctx context.Context) (RoutingStatus, error) {
	routes, err := c.ListRoutes(ctx)
	if err != nil {
		return RoutingStatus{}, err
	}
	out := RoutingStatus{
		Proxy:          "devm",
		ProxyReachable: true,
	}
	// Flatten per-project routes into a single slice, ordered by
	// project ID.
	projIDs := make([]string, 0, len(routes))
	for id := range routes {
		projIDs = append(projIDs, id)
	}
	sort.Strings(projIDs)
	for _, projID := range projIDs {
		for _, r := range routes[projID] {
			out.Routes = append(out.Routes, RoutingEntry{
				Hostname: r.Hostname,
				Dial:     dialFromRoute(r),
				Project:  projID,
			})
			if r.ExposeHost {
				out.LANExposedCount++
			}
		}
	}
	return out, nil
}

// dialFromRoute returns what the proxy dials for a resolved route as
// "host:port", or "direct" for a direct route, which the proxy never
// dials.
func dialFromRoute(r route.Route) string {
	if r.Direct {
		return "direct"
	}
	return fmt.Sprintf("%s:%d", r.BackendHost, r.BackendPort)
}

// ListRoutes returns all routes the daemon knows about, keyed by
// project_id.
func (c *Client) ListRoutes(ctx context.Context) (map[string][]route.Route, error) {
	req, err := http.NewRequestWithContext(ctx, "GET",
		"http://localhost/routes", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.send(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("routes: status %d", resp.StatusCode)
	}
	var out map[string][]route.Route
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

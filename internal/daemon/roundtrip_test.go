package daemon_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/daemon/daemontest"
	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/wire"
)

// serveRoundTrip serves a test daemon on cache and routes under a fresh
// short $HOME (a unix socket path is limited to 104 bytes) until the
// test ends, and returns a client of it.
func serveRoundTrip(t *testing.T, cache *host.StateCache, routes *route.Routes) (*client.Client, *host.StopOpsForTest) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "daemon-rt-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	require.NoError(t, identity.Prod.EnsureRuntimeDir())
	srv, ops := daemontest.New(t, identity.Prod, wire.Build{}, cache, routes)
	ln, err := srv.Listen()
	require.NoError(t, err)
	srv.ServeForTest(t, ln)
	return client.New(identity.Prod), ops
}

// A route in the host's table reaches the CLI's route listing.
func TestRoundTrip_ListRoutes(t *testing.T) {
	routes := route.New(identity.Prod.TLD)
	want := route.Route{Hostname: "web.p.test", BackendHost: "127.42.0.7", BackendPort: 8080, Project: "p"}
	require.NoError(t, routes.Apply("p", []route.Route{want}))
	c, _ := serveRoundTrip(t, host.NewStateCache(), routes)

	got, err := c.ListRoutes(t.Context())

	require.NoError(t, err)
	assert.Equal(t, map[string][]route.Route{"p": {want}}, got)
}

// An attach the host refuses, because the running VM never finished
// provisioning, reaches the CLI as a refusal carrying the host's own
// text.
func TestRoundTrip_HostRefusalReachesTheCLI(t *testing.T) {
	c, ops := serveRoundTrip(t, host.NewStateCache(), route.New(identity.Prod.TLD))
	ops.Running = true
	ops.Provisioned = false

	_, err := c.AttachProject(t.Context(), "p")

	var refusal *client.HostRefusal
	require.ErrorAs(t, err, &refusal)
	assert.Equal(t, "not started — run `devm start`", refusal.Text)
}

// A project in the host's cache reaches the CLI's status listing, and
// nothing else does. That no package-level host state leaks into what
// the host reports is pinned in internal/host's
// TestServeTestHost_WatchHoldsOnlyItsHostsProjects.
func TestRoundTrip_HostsProjectReachesTheStatusListing(t *testing.T) {
	cache := host.NewStateCache()
	cache.AddProject("mine")
	c, _ := serveRoundTrip(t, cache, route.New(identity.Prod.TLD))

	rows, err := c.StatusAll(t.Context())

	require.NoError(t, err)
	var names []string
	for _, r := range rows {
		names = append(names, r.Name)
	}
	assert.Equal(t, []string{"mine"}, names)
}

package host

import (
	"errors"
	"net"
	"testing"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// projectUserRoutes returns the routes project has in the table, less
// the daemon's reserved ones.
func projectUserRoutes(routes *route.Routes, project, tld string) []route.Route {
	var out []route.Route
	for _, r := range routes.AllByProject()[project] {
		if !route.IsReserved(r.Hostname, project, tld) {
			out = append(out, r)
		}
	}
	return out
}

// TestInstallConfigRoutes_ReplacesLeftovers pins that the routes a
// start or reconcile installs are the config's: a hostname approved
// while the VM was stopped is installed, and a proxied route dials the
// project's IP.
func TestInstallConfigRoutes_ReplacesLeftovers(t *testing.T) {
	const project = "p"
	ironProxyState.put(project, projectInfo{ProjectIP: "127.42.0.7"})
	t.Cleanup(func() { ironProxyState.del(project) })
	routes := route.New(identity.Prod.TLD)
	require.NoError(t, routes.Apply(project, []route.Route{{Hostname: "old.test", BackendHost: "127.42.0.7", BackendPort: 3000, Project: project}}))

	warning, err := installConfigRoutes(t.Context(), routes, nil, project, schema.Config{
		Project: schema.Project{Name: project},
		Services: schema.OrderedMapOf(map[string]schema.Service{
			"web": {Port: 3000, Hostname: "web.test"},
			"api": {Port: 4000, Hostname: "api.test"},
		}),
	})
	require.NoError(t, err)
	assert.Empty(t, warning)
	assert.Len(t, projectUserRoutes(routes, project, identity.Prod.TLD), 2)
	_, ok := routes.Lookup("old.test", project)
	assert.False(t, ok, "a leftover hostname the config no longer declares goes")
	for _, h := range []string{"web.test", "api.test"} {
		r, ok := routes.Lookup(h, project)
		require.True(t, ok, h)
		assert.Equal(t, "127.42.0.7", r.BackendHost, h)
	}
}

// TestStopDropsEveryUserRoute pins that a stop takes out every route
// the project declared, proxied and direct alike, and keeps the daemon's
// reserved routes, as every change to its user routes does.
func TestStopDropsEveryUserRoute(t *testing.T) {
	const project = "p-stop"
	const ip = "127.42.0.7"
	routes := route.New(identity.Prod.TLD)
	require.NoError(t, routes.ApplyReserved(project, route.ReservedHealth(project, ip, identity.Prod.TLD)))
	require.NoError(t, routes.Apply(project, []route.Route{
		{Hostname: "web.test", BackendHost: ip, BackendPort: 3000, Project: project, ExposeHost: true},
		{Hostname: "db.test", BackendPort: 5432, Project: project, Direct: true},
	}))

	require.NoError(t, dropUserRoutes(t.Context(), routes, nil, project))

	assert.Empty(t, projectUserRoutes(routes, project, identity.Prod.TLD))
	assert.Zero(t, routes.CountLANRoutes())
	_, ok := findRoute(routes, "_devm."+project+"."+identity.Prod.TLD)
	assert.True(t, ok, "the reserved health route is not a user route")
}

// TestInstallConfigRoutes_CollisionIsAWarning pins that a hostname
// another project holds is the user's to fix: a warning, not a failure,
// and the refused install leaves the project's routes as they were.
func TestInstallConfigRoutes_CollisionIsAWarning(t *testing.T) {
	routes := route.New(identity.Prod.TLD)
	ironProxyState.put("p", projectInfo{ProjectIP: "127.42.0.7"})
	t.Cleanup(func() { ironProxyState.del("p") })
	require.NoError(t, routes.Apply("other", []route.Route{{Hostname: "web.test", BackendHost: "127.42.0.8", BackendPort: 3000, Project: "other"}}))
	require.NoError(t, routes.Apply("p", []route.Route{{Hostname: "api.test", BackendHost: "127.42.0.7", BackendPort: 4000, Project: "p"}}))

	warning, err := installConfigRoutes(t.Context(), routes, nil, "p", schema.Config{
		Project: schema.Project{Name: "p"},
		Services: schema.OrderedMapOf(map[string]schema.Service{
			"web": {Port: 3000, Hostname: "web.test"},
			"api": {Port: 4000, Hostname: "api.test"},
		}),
	})
	require.NoError(t, err)
	assert.Contains(t, warning, "already registered by project")
	installed := projectUserRoutes(routes, "p", identity.Prod.TLD)
	require.Len(t, installed, 1, "the project's routes as they stand")
	assert.Equal(t, "api.test", installed[0].Hostname)
}

// TestInstallConfigRoutes_OtherFailuresAreFailures pins that only a
// hostname collision is a warning: a project with no IP, or a LAN
// listener that cannot bind, fails the install.
func TestInstallConfigRoutes_OtherFailuresAreFailures(t *testing.T) {
	cfgWith := func(svc schema.Service) schema.Config {
		return schema.Config{Project: schema.Project{Name: "p-fail"}, Services: schema.OrderedMapOf(map[string]schema.Service{"web": svc})}
	}
	withIP := func(t *testing.T) {
		ironProxyState.put("p-fail", projectInfo{ProjectIP: "127.42.0.7"})
		t.Cleanup(func() { ironProxyState.del("p-fail") })
	}

	t.Run("no project IP", func(t *testing.T) {
		warning, err := installConfigRoutes(t.Context(), route.New(identity.Prod.TLD), nil, "p-fail", cfgWith(schema.Service{Port: 3000, Hostname: "web.test"}))
		var noIP *NoProjectIPError
		assert.True(t, errors.As(err, &noIP), "got %v", err)
		assert.Empty(t, warning)
	})

	t.Run("LAN listener another project needs", func(t *testing.T) {
		withIP(t)
		held, err := net.Listen("tcp", "0.0.0.0:0")
		require.NoError(t, err)
		t.Cleanup(func() { held.Close() })
		orig := lanDispatchPort
		lanDispatchPort = held.Addr().(*net.TCPAddr).Port
		t.Cleanup(func() { lanDispatchPort = orig })
		routes := route.New(identity.Prod.TLD)
		require.NoError(t, routes.Apply("p-a", []route.Route{{Hostname: "a.test", BackendHost: "127.42.0.8", BackendPort: 3000, Project: "p-a", ExposeHost: true}}))
		require.NoError(t, routes.Apply("p-fail", []route.Route{{Hostname: "old.test", BackendHost: "127.42.0.7", BackendPort: 3000, Project: "p-fail"}}))
		_, guestCA := newTestCAs(t, identity.Prod)
		proxy := NewProxyServer(identity.Prod, routes, guestCA)
		t.Cleanup(proxy.StopAll)
		errs := captureDaemonErrors(t)

		warning, err := installConfigRoutes(t.Context(), routes, proxy, "p-fail", cfgWith(schema.Service{Port: 3000, Hostname: "web.test"}))
		require.NoError(t, err, "a project that exposes nothing is not failed for another project's listener")
		assert.Empty(t, warning)
		_, ok := routes.Lookup("web.test", "p-fail")
		require.True(t, ok)
		assert.Contains(t, errs.String(), "LAN listener", "the listener failure is still a daemon error")
	})

	t.Run("LAN listener", func(t *testing.T) {
		withIP(t)
		held, err := net.Listen("tcp", "0.0.0.0:0")
		require.NoError(t, err)
		t.Cleanup(func() { held.Close() })
		orig := lanDispatchPort
		lanDispatchPort = held.Addr().(*net.TCPAddr).Port
		t.Cleanup(func() { lanDispatchPort = orig })

		routes := route.New(identity.Prod.TLD)
		require.NoError(t, routes.Apply("p-fail", []route.Route{{Hostname: "old.test", BackendHost: "127.42.0.7", BackendPort: 3000, Project: "p-fail"}}))
		_, guestCA := newTestCAs(t, identity.Prod)
		proxy := NewProxyServer(identity.Prod, routes, guestCA)
		t.Cleanup(proxy.StopAll)

		warning, err := installConfigRoutes(t.Context(), routes, proxy, "p-fail", cfgWith(schema.Service{Port: 3000, Hostname: "web.test", ExposeHost: true}))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "LAN listener")
		assert.Empty(t, warning)
		_, ok := routes.Lookup("web.test", "p-fail")
		require.True(t, ok, "Apply installed the routes before the listener failed")
	})
}

// TestRoutesForConfig_LeavesBackendHostUnset pins that RoutesForConfig
// emits one route per service with both a hostname and a port, and
// leaves BackendHost unset: a proxied route's is the project's IP,
// substituted when the routes are applied, and a direct route has none.
func TestRoutesForConfig_LeavesBackendHostUnset(t *testing.T) {
	cfg := schema.Config{
		Project: schema.Project{Name: "proj"},
		Services: schema.OrderedMapOf(map[string]schema.Service{
			"web":    {Port: 8080, Hostname: "web.test"},
			"db":     {Port: 54322, Hostname: "db.test", Direct: true},
			"worker": {Port: 9000},
		}),
	}
	routes := RoutesForConfig(cfg)
	require.Len(t, routes, 2, "a service without a hostname has no route")

	byHost := map[string]route.Route{}
	for _, r := range routes {
		byHost[r.Hostname] = r
	}
	assert.False(t, byHost["web.test"].Direct)
	assert.Equal(t, 8080, byHost["web.test"].BackendPort)
	assert.Empty(t, byHost["web.test"].BackendHost, "the project's IP is substituted at apply time")
	require.True(t, byHost["db.test"].Direct, "direct service must produce a Direct route")
	assert.Equal(t, "proj", byHost["db.test"].Project)
	assert.Empty(t, byHost["db.test"].BackendHost, "direct routes carry no backend")
}

func TestBuildRoutes_PropagatesExposeHost(t *testing.T) {
	cfg := schema.Config{
		Project: schema.Project{Name: "alpha"},
		Services: schema.OrderedMapOf(map[string]schema.Service{
			"api": {
				Port:       80,
				Hostname:   "api.alpha.test",
				ExposeHost: true,
			},
			"internal": {
				Port:       8080,
				Hostname:   "internal.alpha.test",
				ExposeHost: false,
			},
		}),
	}
	routes := RoutesForConfig(cfg)
	byHost := make(map[string]route.Route)
	for _, r := range routes {
		byHost[r.Hostname] = r
	}
	assert.True(t, byHost["api.alpha.test"].ExposeHost)
	assert.False(t, byHost["internal.alpha.test"].ExposeHost)
}

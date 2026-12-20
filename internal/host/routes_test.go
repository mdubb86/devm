package host

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
)

func TestApplyProjectRoutes_SubstitutesProjectIP_ForNonDirect(t *testing.T) {
	ironProxyState = newIronProxyStore()
	ironProxyState.put("proj-a", projectInfo{ProjectIP: "127.42.0.7"})
	t.Cleanup(func() { ironProxyState = newIronProxyStore() })
	routes := route.New(identity.Prod.TLD)

	require.NoError(t, applyProjectRoutes(t.Context(), routes, nil, "proj-a", []route.Route{{Hostname: "api.test", BackendPort: 8080, Project: "proj-a"}}))

	// The stored route (what proxy.go will dial) has the substituted value.
	stored, ok := routes.Lookup("api.test", "proj-a")
	require.True(t, ok)
	assert.Equal(t, "127.42.0.7", stored.BackendHost,
		"BackendHost must be substituted to the project's allocated IP")
}

func TestApplyProjectRoutes_ErrorsWhenProjectIPUnallocated(t *testing.T) {
	// ironProxyState has no entry for "proj-b" — VM never started.
	ironProxyState = newIronProxyStore()
	t.Cleanup(func() { ironProxyState = newIronProxyStore() })
	routes := route.New(identity.Prod.TLD)

	err := applyProjectRoutes(t.Context(), routes, nil, "proj-b", []route.Route{{Hostname: "api.test", BackendPort: 8080, Project: "proj-b"}})

	var noIP *NoProjectIPError
	require.ErrorAs(t, err, &noIP)
	assert.Contains(t, err.Error(), "no projectIP allocated")
	assert.Contains(t, err.Error(), "proj-b")
	assert.Contains(t, err.Error(), "devm start", "error must include the fix hint")
	_, ok := routes.Lookup("api.test", "proj-b")
	assert.False(t, ok, "no route should be stored when substitution fails")
}

func TestApplyProjectRoutes_DirectPassthrough(t *testing.T) {
	// Direct services are NOT substituted — DNS handles them.
	ironProxyState = newIronProxyStore()
	ironProxyState.put("proj-d", projectInfo{ProjectIP: "127.42.0.9"})
	t.Cleanup(func() { ironProxyState = newIronProxyStore() })
	routes := route.New(identity.Prod.TLD)

	require.NoError(t, applyProjectRoutes(t.Context(), routes, nil, "proj-d", []route.Route{{Hostname: "db.test", BackendPort: 5432, Project: "proj-d", Direct: true}}))

	stored, ok := findRoute(routes, "db.test")
	require.True(t, ok)
	assert.Empty(t, stored.BackendHost, "direct routes are not substituted")
}

// TestRemoveProjectRoutes_LANFailureIsLogged pins that removing a
// project's routes, which leaves it needing no LAN listener, goes on
// when the listener another project's exposed route keeps wanted cannot
// bind, and logs that as a daemon error.
func TestRemoveProjectRoutes_LANFailureIsLogged(t *testing.T) {
	held, err := net.Listen("tcp", "0.0.0.0:0")
	require.NoError(t, err)
	t.Cleanup(func() { held.Close() })
	orig := lanDispatchPort
	lanDispatchPort = held.Addr().(*net.TCPAddr).Port
	t.Cleanup(func() { lanDispatchPort = orig })

	routes := route.New(identity.Prod.TLD)
	require.NoError(t, routes.Apply("lan-a", []route.Route{{Hostname: "a.test", BackendHost: "127.42.0.7", BackendPort: 3000, Project: "lan-a", ExposeHost: true}}))
	require.NoError(t, routes.Apply("lan-b", []route.Route{{Hostname: "b.test", BackendHost: "127.42.0.8", BackendPort: 3000, Project: "lan-b"}}))
	proxy := NewProxyServer(identity.Prod, routes, nil)
	t.Cleanup(proxy.StopAll)
	errs := captureDaemonErrors(t)

	removeProjectRoutes(t.Context(), routes, proxy, "lan-b")

	assert.Contains(t, errs.String(), "LAN listener")
	assert.Empty(t, routes.AllByProject()["lan-b"])
}

// findRoute looks a hostname up across every project in the route
// table. Tests use it to observe routes the proxy dial path
// deliberately excludes (direct services), which Lookup won't return.
func findRoute(r *route.Routes, hostname string) (route.Route, bool) {
	for _, routes := range r.AllByProject() {
		for _, rt := range routes {
			if rt.Hostname == hostname {
				return rt, true
			}
		}
	}
	return route.Route{}, false
}

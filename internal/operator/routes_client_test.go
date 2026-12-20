package operator

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/wire"
)

// The client lists the routes the operator's view of the host holds.
func TestClient_ListRoutes(t *testing.T) {
	srv, c := serveRelayStub(t, &relayStub{})
	srv.view.put(&hostv1.ProjectRecord{Project: "p1", RouteSet: &hostv1.RouteSet{Routes: []*hostv1.Route{
		{Hostname: "app.test", BackendHost: proto.String("127.42.0.1"), BackendPort: 51001, Project: "p1"},
		{Hostname: "api.test", BackendHost: proto.String("127.42.0.1"), BackendPort: 51002, Project: "p1"},
	}}})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	got, err := c.ListRoutes(ctx)
	require.NoError(t, err)
	assert.Equal(t, map[string][]route.Route{"p1": {
		{Hostname: "app.test", BackendHost: "127.42.0.1", BackendPort: 51001, Project: "p1"},
		{Hostname: "api.test", BackendHost: "127.42.0.1", BackendPort: 51002, Project: "p1"},
	}}, got)
}

// GET /routes serves the operator's view of the host's routes: a
// project whose route set is empty still appears, with no routes.
func TestRoutes_GETServesTheViewCopy(t *testing.T) {
	srv := NewServer(identity.Prod.SocketPath(), wire.Build{}, nil)
	srv.view = viewOfHostHolding(t, webRecord("p1", "web.p1.test", "127.42.0.3"), &hostv1.ProjectRecord{Project: "empty", RouteSet: &hostv1.RouteSet{}})

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest("GET", "/routes", nil))
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	var got map[string][]route.Route
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, map[string][]route.Route{
		"p1":    {{Hostname: "web.p1.test", BackendHost: "127.42.0.3", BackendPort: 80, Project: "p1"}},
		"empty": {},
	}, got)
	assert.JSONEq(t, `{"p1":[{"hostname":"web.p1.test","backend_host":"127.42.0.3","backend_port":80,"project":"p1"}],"empty":[]}`, rec.Body.String())
}

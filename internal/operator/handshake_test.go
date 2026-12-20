package operator

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/wire"
)

// /handshake reports a project's proxy health from the operator's view
// of the host, not from the server's own cache.
func TestHandshake_ReadsProxyHealthFromView(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	build := wire.Build{Version: "dev", Commit: "abc123", Fingerprint: "fp1"}
	srv := NewServer(identity.Prod.SocketPath(), build, newTestOperatorProxy(t, route.New(identity.Prod.TLD), newFakeBinder()))
	srv.view = viewOfHostHolding(t, &hostv1.ProjectRecord{Project: "p", IronProxyHealth: &hostv1.ProxyHealth{Status: proto.String(string(wire.ProxyMissing)), NeedsSecrets: true}})

	resp := getHandshake(t, srv, "/handshake?name=p")
	assert.Equal(t, build, resp.Build)
	require.NotNil(t, resp.Proxy)
	assert.Equal(t, wire.ProxyMissing, resp.Proxy.Status)
	assert.True(t, resp.Proxy.NeedsSecrets)

	resp = getHandshake(t, srv, "/handshake?name=never-started")
	assert.Nil(t, resp.Proxy, "a project the host holds no record of has no proxy health to report")
}

// /handshake merges the operator's browser-listener rebind outcome into
// the host's.
func TestHandshake_CombinesRebind(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv := NewServer(identity.Prod.SocketPath(), wire.Build{}, newTestOperatorProxy(t, route.New(identity.Prod.TLD), newFakeBinder()))
	srv.view = viewOfHostHolding(t, &hostv1.ProjectRecord{Project: "p", IronProxyHealth: &hostv1.ProxyHealth{
		Status: proto.String(string(wire.ProxyOK)),
		Rebind: &hostv1.Rebind{State: string(wire.RebindFailed), Attempts: 1, LastError: proto.String("ssh rebind: no known_hosts")},
	}})
	srv.proxy.recordRebind("p", wire.RebindStatus{State: wire.RebindFailed, Attempts: 3, LastError: "bind :80: in use"})

	resp := getHandshake(t, srv, "/handshake?name=p")
	require.NotNil(t, resp.Proxy)
	assert.Equal(t, &wire.RebindReport{State: wire.RebindFailed, Attempts: 3, LastError: "bind :80: in use; ssh rebind: no known_hosts"}, resp.Proxy.Rebind)
}

func TestHandshake_NoProjectID(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	build := wire.Build{Version: "dev", Commit: "abc123", Fingerprint: "fp1"}
	srv := NewServer(identity.Prod.SocketPath(), build, nil)

	resp := getHandshake(t, srv, "/handshake")
	assert.Equal(t, build, resp.Build)
	assert.Nil(t, resp.Proxy)
}

func getHandshake(t *testing.T, srv *Server, target string) wire.HandshakeResponse {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest("GET", target, nil))
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	var resp wire.HandshakeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return resp
}

package operator

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/wire"
)

// statusAllServer is a server whose host answers StatusAll with resp,
// or fails it with err.
func statusAllServer(t *testing.T, resp *hostv1.StatusAllResponse, err error) *Server {
	t.Helper()
	host, hc := newFakeHost(t)
	host.answer(hostv1.HostService_StatusAll_FullMethodName, resp, err)
	srv := NewServer(identity.Prod.SocketPath(), wire.Build{}, newTestOperatorProxy(t, route.New(identity.Prod.TLD), newFakeBinder()))
	srv.listeners = newOperatorListenerCheck(nil, srv.proxy, nil, identity.Prod.TLD, testCheckInterval)
	srv.hostClient = hc
	return srv
}

// getStatusAll is srv's answer to GET /status/all.
func getStatusAll(srv *Server) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest("GET", "/status/all", nil))
	return rec
}

// /status/all renders the host's StatusAll in exactly the bytes the
// menu app reads (testdata/status_all.golden.json). The host's answer
// is the proto golden its own test pins.
func TestStatusAll_JSONMatchesTodaysShape(t *testing.T) {
	// Written by the host's TestStatusAll_HostAnswerMatchesTheProtoGolden.
	b, err := os.ReadFile("../hostapi/testdata/status_all.proto.json")
	require.NoError(t, err)
	resp := &hostv1.StatusAllResponse{}
	require.NoError(t, protojson.Unmarshal(b, resp))

	rec := getStatusAll(statusAllServer(t, resp, nil))

	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	golden, err := os.ReadFile(filepath.Join("testdata", "status_all.golden.json"))
	require.NoError(t, err)
	assert.Equal(t, string(golden), rec.Body.String())
}

// No project is an empty list, never null.
func TestStatusAll_NoProjects_EmptyList(t *testing.T) {
	rec := getStatusAll(statusAllServer(t, &hostv1.StatusAllResponse{}, nil))

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "[]\n", rec.Body.String())
}

// What the host leaves unset is left out of the JSON, not written as
// null or an empty value.
func TestStatusAll_OmitsWhatTheHostLeftUnset(t *testing.T) {
	rec := getStatusAll(statusAllServer(t, &hostv1.StatusAllResponse{Projects: []*hostv1.ProjectSummary{
		{Name: "proj", VmRunning: true, Proxy: &hostv1.ProxyHealth{}},
	}}, nil))

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, `[{"name":"proj","vm_running":true,"proxy":{"status":"","needs_secrets":false},"proxy_listener_health":false}]`+"\n", rec.Body.String())
}

// The host failing StatusAll answers 500 with its reason, logged once
// as the request's failure.
func TestStatusAll_HostFailureIs500(t *testing.T) {
	errs := captureDaemonErrors(t)

	rec := getStatusAll(statusAllServer(t, nil, status.Error(codes.Internal, "status all: tart list: tart list failed")))

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Contains(t, rec.Body.String(), "tart list failed")
	assert.Equal(t, 1, strings.Count(errs.String(), "tart list failed"), "logs: %s", errs.String())
	assert.Contains(t, errs.String(), "status/all")
}

// /status/all reports a project's listeners healthy only when both
// halves find their own healthy, and merges their rebind outcomes.
func TestStatusAll_CombinesListenerHealth(t *testing.T) {
	summary := func(name string) *hostv1.ProjectSummary {
		return &hostv1.ProjectSummary{Name: name, VmRunning: true, ProxyListenerHealth: true,
			Proxy: &hostv1.ProxyHealth{Status: proto.String(string(wire.ProxyOK)), Rebind: &hostv1.Rebind{State: string(wire.RebindOK), Attempts: 1}}}
	}
	srv := statusAllServer(t, &hostv1.StatusAllResponse{Projects: []*hostv1.ProjectSummary{summary("p"), summary("q")}}, nil)
	srv.proxy.recordRebind("p", wire.RebindStatus{State: wire.RebindFailed, Attempts: 3, LastError: "bind :80: in use"})
	srv.listeners.record("p", false)

	rec := getStatusAll(srv)

	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	var rows []wire.ProjectStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rows))
	byName := map[string]wire.ProjectStatus{}
	for _, r := range rows {
		byName[r.Name] = r
	}
	assert.False(t, byName["p"].ProxyListenerHealth, "host healthy and operator unhealthy is unhealthy")
	assert.Equal(t, &wire.RebindReport{State: wire.RebindFailed, Attempts: 3, LastError: "bind :80: in use"}, byName["p"].Proxy.Rebind)
	assert.True(t, byName["q"].ProxyListenerHealth, "an operator verdict not yet taken leaves the host's")
	assert.Equal(t, &wire.RebindReport{State: wire.RebindOK, Attempts: 1}, byName["q"].Proxy.Rebind)
}

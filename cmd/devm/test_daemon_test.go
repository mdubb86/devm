package main

import (
	"io"
	"net/http"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/mdubb86/devm/internal/daemon/daemontest"
	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/operator"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/wire"
)

// newTestDaemon returns a real operator.Server on identity.Prod's
// socket under a fresh short $HOME (a unix socket path is limited to
// 104 bytes), whose host API resolves projects from that HOME's folder
// records as the daemon does. The caller registers what else the test
// needs, then serveTestDaemon.
func newTestDaemon(t *testing.T) *operator.Server {
	t.Helper()
	srv, _ := newTestDaemonWithStops(t)
	return srv
}

// newTestDaemonWithStops is newTestDaemon whose host runs stops through
// the returned ops.
func newTestDaemonWithStops(t *testing.T) (*operator.Server, *host.StopOpsForTest) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sapi-cli-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)
	srv, ops := daemontest.New(t, identity.Prod, wire.Build{}, host.NewStateCache(), route.New(identity.Prod.TLD))
	return srv, ops
}

// noDaemonHome points HOME at a runtime dir with no daemon socket.
func noDaemonHome(t *testing.T) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sapi-refuse-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)
}

// serveTestDaemon serves srv until the test ends.
func serveTestDaemon(t *testing.T, srv *operator.Server) func() {
	t.Helper()
	ln, err := srv.Listen()
	require.NoError(t, err)
	return srv.ServeForTest(t, ln)
}

// startResolveDaemon serves a daemon that answers only what
// newTestDaemon's does, whose host runs stops through the returned ops.
func startResolveDaemon(t *testing.T) *host.StopOpsForTest {
	t.Helper()
	srv, ops := newTestDaemonWithStops(t)
	serveTestDaemon(t, srv)
	return ops
}

// handleResolveEcho answers POST /project/resolve on mux, for a fake
// daemon, with the name the request gives: the folder check is not what
// the test is about.
func handleResolveEcho(t *testing.T, mux *http.ServeMux) {
	mux.HandleFunc("/project/resolve", func(w http.ResponseWriter, r *http.Request) {
		req := &hostv1.ResolveProjectRequest{}
		body, err := io.ReadAll(r.Body)
		if err == nil {
			err = protojson.Unmarshal(body, req)
		}
		if err != nil {
			t.Errorf("fake daemon: project/resolve: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		out, err := protojson.Marshal(&hostv1.ResolveProjectResponse{Project: req.GetProject()})
		if err != nil {
			t.Errorf("fake daemon: project/resolve: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
	})
}

// failOnFolderSkip is a host.SkipReporter that fails t: a test's
// folder records have nothing to pass over.
func failOnFolderSkip(t *testing.T) host.SkipReporter {
	return func(err error) { t.Errorf("folder check passed over: %v", err) }
}

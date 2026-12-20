package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/orchestrator"
	"github.com/mdubb86/devm/internal/wire"
)

// serveOutOfSyncDaemon serves, on the prod socket under a fresh HOME, a
// daemon built from other source than this CLI: it answers /health,
// /version and /handshake, and fails t for any other call, which a
// command must not make before it has checked the two are in sync.
func serveOutOfSyncDaemon(t *testing.T) {
	t.Helper()
	origFingerprint := Fingerprint
	Fingerprint = "fp-cli"
	t.Cleanup(func() { Fingerprint = origFingerprint })
	noDaemonHome(t)
	build := wire.Build{Version: "old", Fingerprint: "fp-daemon", BinaryPath: "/daemon/old"}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {})
	mux.HandleFunc("/version", func(w http.ResponseWriter, _ *http.Request) {
		require.NoError(t, json.NewEncoder(w).Encode(build))
	})
	mux.HandleFunc("/handshake", func(w http.ResponseWriter, _ *http.Request) {
		require.NoError(t, json.NewEncoder(w).Encode(wire.HandshakeResponse{Build: build}))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("asked the daemon %s %s before checking it is in sync", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	ln, err := net.Listen("unix", identity.Prod.SocketPath())
	require.NoError(t, err)
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

// Every command that asks the daemon anything first checks that the
// daemon was built from the same source, so a daemon that drifted says
// "out of sync … Recovery: `devm install`" instead of a 404 or an
// unknown field from a route it answers differently.
func TestEveryDaemonCommand_ChecksDaemonSyncFirst(t *testing.T) {
	sub := func(parent *cobra.Command, name string) *cobra.Command {
		for _, c := range parent.Commands() {
			if c.Name() == name {
				return c
			}
		}
		t.Fatalf("%s has no subcommand %s", parent.Name(), name)
		return nil
	}
	for _, tc := range []struct {
		cmd  *cobra.Command
		args []string
	}{
		{startCmd, nil},
		{stopCmd, nil},
		{teardownCmd, nil},
		{shellCmd, nil},
		{execCmd, []string{"true"}},
		{sub(snapshotCmd, "create"), []string{"e"}},
		{sub(snapshotCmd, "restore"), []string{"e"}},
		{sub(snapshotCmd, "list"), nil},
		{sub(snapshotCmd, "prune"), []string{"e"}},
		{sub(snapshotCmd, "clear"), []string{"e"}},
		{sub(snapshotCmd, "show"), []string{"e"}},
		{denialsCmd, nil},
		{sub(passthroughCmd, "open"), []string{"5m"}},
		{sub(passthroughCmd, "close"), nil},
		{sub(passthroughCmd, "approve"), nil},
		{sub(passthroughCmd, "deny"), nil},
		{proposeCmd, nil},
		{reconcileCmd, nil},
		{runCmd, []string{"fn"}},
		{secretSetCmd, []string{"TOKEN"}},
		{secretGetCmd, []string{"TOKEN"}},
		{secretListCmd, nil},
		{secretDeleteCmd, []string{"TOKEN"}},
		{sub(volumeCmd, "ls"), nil},
		{validateCmd, nil},
		{purgeCmd, nil},
		{sub(recipesCmd, "list"), nil},
		{sub(recipesCmd, "status"), nil},
		{approveCmd, nil},
		{cpCmd, []string{"./x", ":/tmp/x"}},
	} {
		name := strings.TrimPrefix(tc.cmd.CommandPath(), "devm ")
		t.Run(name, func(t *testing.T) {
			serveOutOfSyncDaemon(t)
			stubResolveProjectFn(t, "p", t.TempDir())
			tc.cmd.SetContext(context.Background())
			err := tc.cmd.RunE(tc.cmd, tc.args)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "devm daemon is out of sync with this CLI")
			assert.Contains(t, err.Error(), "Recovery: `devm install`")
		})
	}
}

// `devm status` in a project with a daemon out of sync shows the
// daemon-only view, whose daemon row says so, rather than failing on a
// call the other build answers differently.
func TestStatus_DaemonOutOfSyncShowsTheDaemonView(t *testing.T) {
	serveOutOfSyncDaemon(t)
	stubResolveProjectFn(t, "p", t.TempDir())
	res, err := projectStatus(context.Background(), identity.Prod)
	require.NoError(t, err)
	assert.False(t, res.HasProject)
	assert.Equal(t, "fp-daemon", res.Daemon.Fingerprint)
	assert.False(t, res.Daemon.FingerprintMatchesCLI)
	out := orchestrator.FormatStatusText(res)
	assert.Contains(t, out, "\n(the devm daemon is out of sync with this CLI — project sections skipped)\n")
	assert.NotContains(t, out, "no devm.yaml")
}

// Outside a project the out-of-sync daemon is not why the project
// sections are missing: there is no devm.yaml, and the line says so.
func TestStatus_DaemonOutOfSyncOutsideAProject(t *testing.T) {
	serveOutOfSyncDaemon(t)
	withDiscoverProject(t, LocalProject{}, config.ErrNoConfig)
	res, err := projectStatus(context.Background(), identity.Prod)
	require.NoError(t, err)
	assert.False(t, res.HasProject)
	assert.Nil(t, res.ProjectSkipped)
	assert.Contains(t, orchestrator.FormatStatusText(res), "\n(no devm.yaml in cwd — project sections skipped)\n")
}

// `devm status` in a project with no daemon shows the daemon-only view
// and says why the project's sections are missing: devm.yaml is there.
func TestStatus_DaemonDownSaysWhyTheProjectIsSkipped(t *testing.T) {
	noDaemonHome(t)
	stubResolveProjectFn(t, "p", t.TempDir())
	res, err := projectStatus(context.Background(), identity.Prod)
	require.NoError(t, err)
	assert.False(t, res.HasProject)
	out := orchestrator.FormatStatusText(res)
	assert.Contains(t, out, "\n(the devm daemon is not running — project sections skipped)\n")
	assert.NotContains(t, out, "no devm.yaml")
}

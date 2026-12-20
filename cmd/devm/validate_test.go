package main

import (
	"net"
	"net/http"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/identity"
)

// validateHome is a fresh HOME with devm's runtime dir, for a daemon
// on identity.Prod's socket or none.
func validateHome(t *testing.T) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sapi-validate-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)
}

// `devm validate` needs the daemon, which does the validating: with
// none listening it fails saying so.
func TestValidate_DaemonDown(t *testing.T) {
	validateHome(t)
	stubResolveProjectFn(t, "p", t.TempDir())
	err := runE(validateCmd, nil)
	var down *client.DaemonDownError
	require.ErrorAs(t, err, &down)
}

// An answer with neither errors nor a service count fails instead of
// reporting the files valid.
func TestValidate_EmptyAnswerFails(t *testing.T) {
	validateHome(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/project/validate", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	})
	ln, err := net.Listen("unix", identity.Prod.SocketPath())
	require.NoError(t, err)
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	stubResolveProjectFn(t, "p", t.TempDir())

	var runErr error
	out := captureStdout(t, func() { runErr = runE(validateCmd, nil) })
	require.EqualError(t, runErr, "project/validate: the daemon answered neither errors nor a service count")
	assert.Empty(t, out)
}

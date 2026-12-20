package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
)

// startAttachDaemon serves a daemon whose host answers attaches to
// project p, the cwd's project, from the returned ops; with no running
// start and a guest whose devm.target is active, an attach succeeds
// once ops says the VM is provisioned.
func startAttachDaemon(t *testing.T) *host.StopOpsForTest {
	t.Helper()
	ops := startResolveDaemon(t)
	stubResolveProjectFn(t, "p", t.TempDir())
	return ops
}

// startRefusingAttachDaemon serves, on identity.Prod's socket under a
// fresh HOME, a fake daemon that resolves the cwd's project p and
// refuses its attach (409) with text.
func startRefusingAttachDaemon(t *testing.T, text string) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sapi-attach-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)

	mux := http.NewServeMux()
	handleResolveEcho(t, mux)
	mux.HandleFunc("/project/attach", func(w http.ResponseWriter, r *http.Request) {
		req := &hostv1.AttachProjectRequest{}
		body, err := io.ReadAll(r.Body)
		if err == nil {
			err = protojson.Unmarshal(body, req)
		}
		if err != nil {
			t.Errorf("fake daemon: project/attach: %v", err)
		}
		assert.Equal(t, "p", req.GetProject())
		// The daemon's refusal body is the host's text, exactly.
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(text))
	})
	ln, err := net.Listen("unix", identity.Prod.SocketPath())
	require.NoError(t, err)
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	stubResolveProjectFn(t, "p", t.TempDir())
}

func TestExecRefusesWhenNotStarted(t *testing.T) {
	startAttachDaemon(t)
	execCmd.SetContext(context.Background())
	var err error
	stderr := captureStderr(t, func() { err = execCmd.RunE(execCmd, []string{"true"}) })
	require.Error(t, err)
	assert.Equal(t, "not started — run `devm start`", err.Error())
	assert.Empty(t, stderr, "a refusal is the host's text alone, which cobra prints")
}

func TestExecRefusesWhileStarting(t *testing.T) {
	startRefusingAttachDaemon(t, "a start is running for p; `devm status` shows it")
	execCmd.SetContext(context.Background())
	err := execCmd.RunE(execCmd, []string{"true"})
	require.Error(t, err)
	assert.Equal(t, "a start is running for p; `devm status` shows it", err.Error())
}

func TestShellRefusesWhileStarting(t *testing.T) {
	startRefusingAttachDaemon(t, "a start is running for p; `devm status` shows it")
	shellCmd.SetContext(context.Background())
	err := shellCmd.RunE(shellCmd, nil)
	require.Error(t, err)
	assert.Equal(t, "a start is running for p; `devm status` shows it", err.Error())
}

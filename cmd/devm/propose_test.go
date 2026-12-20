package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/daemon/daemontest"
	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
)

// TestProposeCmd_FingerprintDrift_SurfacesActionableErrorBeforeDaemon
// pins that `devm propose` runs the daemon fingerprint handshake at
// RunE entry and short-circuits with the "run `devm install`" error
// when the daemon is stale. Without this gate, propose would fall
// through to the daemon's propose route and surface whatever field-
// level rejection the old daemon produced (e.g. "unknown field:
// swap" from a pre-swap daemon), which looks like a devm.yaml bug
// to the user after a `brew upgrade` had swapped the CLI but not
// the daemon.
func TestProposeCmd_FingerprintDrift_SurfacesActionableErrorBeforeDaemon(t *testing.T) {
	origFingerprint := Fingerprint
	Fingerprint = "fp-cli-new"
	t.Cleanup(func() { Fingerprint = origFingerprint })

	// Stand up a handshake daemon with a different fingerprint. Its
	// host answers resolve and propose, so if the handshake gate were
	// missing, runPropose would resolve the project, propose it to that
	// host and never report the drift. The gate catches it first and
	// returns the actionable error.
	cleanup := startHandshakeDaemon(t,
		wire.Build{Fingerprint: "fp-daemon-old", BinaryPath: "/daemon/old"},
		nil)
	defer cleanup()

	// The RunE needs a project identity to propose for, but drift
	// check runs first and short-circuits before discoverProject
	// would matter. Stub it anyway so a regression-missing gate
	// wouldn't fail for the wrong reason.
	withDiscoverProject(t, LocalProject{MacCwd: "/tmp/proj", Name: "p"}, nil)

	proposeCmd.SetContext(context.Background())
	err := proposeCmd.RunE(proposeCmd, nil)
	require.Error(t, err, "propose must fail-fast on fingerprint drift")
	assert.Contains(t, err.Error(), "devm daemon is out of sync with this CLI")
	assert.Contains(t, err.Error(), "fp-daemon-old")
	assert.Contains(t, err.Error(), "fp-cli-new")
	assert.Contains(t, err.Error(), "devm install",
		"error must name the exact recovery command")

	// identity.Prod pulled in so the import is used even if the
	// test body ever stops referencing it directly.
	_ = identity.Prod
}

func withDiscoverProject(t *testing.T, rp LocalProject, err error) {
	t.Helper()
	orig := discoverProjectFn
	discoverProjectFn = func() (LocalProject, error) {
		return rp, err
	}
	t.Cleanup(func() { discoverProjectFn = orig })
}

// proposeDaemon serves a daemon that resolves projects as the daemon
// does, and one that answers the propose route with h, and returns the
// second's client and the folder of the cwd's project, p.
func proposeDaemon(t *testing.T, h http.HandlerFunc) (*client.Client, string) {
	t.Helper()
	serveTestDaemon(t, newTestDaemon(t))
	mux := http.NewServeMux()
	mux.HandleFunc("/project/propose", h)
	srv := unixTestServer(mux)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	withDiscoverProject(t, LocalProject{MacCwd: dir, Name: "p"}, nil)
	return client.NewWithSocket(srv.Listener.Addr().String()), dir
}

// proposeRequest is the propose request r carries.
func proposeRequest(t *testing.T, r *http.Request) *hostv1.ProposeRequest {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	req := &hostv1.ProposeRequest{}
	require.NoError(t, protojson.Unmarshal(body, req))
	return req
}

// runProposeTest runs `devm propose`'s work against c's daemon.
func runProposeTest(t *testing.T, c *client.Client, reason string) int {
	t.Helper()
	return runPropose(t.Context(), c, reason)
}

func TestPropose_SendsMetadata(t *testing.T) {
	var captured *hostv1.ProposeRequest
	c, dir := proposeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		captured = proposeRequest(t, r)
		writeProto(t, w, &hostv1.ProposeResponse{Message: "propose: recorded — changed: devm.yaml; approve it on the Mac with `devm approve`\n"})
	})

	code := runProposeTest(t, c, "add example.com")
	assert.Equal(t, 0, code)
	require.NotNil(t, captured)
	assert.Equal(t, "p", captured.GetProject())
	assert.Equal(t, dir, captured.GetMacCwd())
	assert.Equal(t, "add example.com", captured.GetReason())
}

// No reason is sent as none.
func TestPropose_EmptyReasonOK(t *testing.T) {
	var captured *hostv1.ProposeRequest
	c, _ := proposeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		captured = proposeRequest(t, r)
		writeProto(t, w, &hostv1.ProposeResponse{Message: "propose: recorded — changed: devm.yaml; approve it on the Mac with `devm approve`\n"})
	})

	code := runProposeTest(t, c, "")
	assert.Equal(t, 0, code)
	require.NotNil(t, captured)
	assert.Nil(t, captured.Reason)
}

// The daemon answers a proposal with 200 and says what it recorded, or
// that nothing changed (the host's recordProposal); both are a
// success, and the answer is shown on stdout.
func TestPropose_PrintsTheDaemonsAnswer(t *testing.T) {
	for _, answer := range []string{
		"propose: recorded — changed: devm.yaml, devm.sh; approve it on the Mac with `devm approve`\n",
		"propose: no changes since last approval — nothing to review\n",
	} {
		t.Run(answer, func(t *testing.T) {
			c, _ := proposeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				writeProto(t, w, &hostv1.ProposeResponse{Message: answer})
			})

			orig := os.Stdout
			r, w, err := os.Pipe()
			require.NoError(t, err)
			os.Stdout = w
			t.Cleanup(func() { os.Stdout = orig })
			code := runProposeTest(t, c, "test")
			require.NoError(t, w.Close())
			os.Stdout = orig
			out, err := io.ReadAll(r)
			require.NoError(t, err)

			assert.Equal(t, 0, code)
			assert.Equal(t, answer, string(out))
		})
	}
}

func TestPropose_DiscoverFails_Returns2(t *testing.T) {
	noDaemonHome(t)
	withDiscoverProject(t, LocalProject{}, errors.New("discover-project: no devm.yaml found"))

	code := runProposeTest(t, client.New(identity.Prod), "test")
	assert.Equal(t, 2, code)
}

// A daemon that is not running exits 1, not 2 — 2 is reserved for the
// daemon refusing the request — and says so as every command does.
func TestPropose_DaemonDown_Returns1(t *testing.T) {
	noDaemonHome(t)
	withDiscoverProject(t, LocalProject{MacCwd: t.TempDir(), Name: "p"}, nil)

	var code int
	out := captureStderr(t, func() { code = runProposeTest(t, client.New(identity.Prod), "test") })
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "the devm daemon is not running (nothing answers on "+identity.Prod.SocketPath()+")")
}

func TestPropose_DaemonRefusal_Returns2(t *testing.T) {
	c, _ := proposeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "propose: invalid yaml", http.StatusConflict)
	})

	code := runProposeTest(t, c, "test")
	assert.Equal(t, 2, code)
}

func TestPropose_DaemonError_Returns1(t *testing.T) {
	c, _ := proposeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "propose: internal error", http.StatusInternalServerError)
	})

	code := runProposeTest(t, c, "test")
	assert.Equal(t, 1, code)
}

// The daemon's refusal can quote config text the guest wrote; its
// escape sequences are shown, not acted on.
func TestPropose_DaemonRefusalIsShownNotActedOn(t *testing.T) {
	c, _ := proposeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "propose: devm.yaml: line 3: \x1b[2Kbad\r value\ufe0f", http.StatusConflict)
	})

	var code int
	out := captureStderr(t, func() { code = runProposeTest(t, c, "test") })
	assert.Equal(t, 2, code)
	assert.Contains(t, out, `line 3: <U+001B>[2Kbad<U+000D> value<U+FE0F>`)
	assert.NotContains(t, out, "\x1b")
}

// The Mac CLI against the daemon's real propose route: a recorded
// proposal exits 0, its answer (with the approve hint) is shown, and the
// metadata is written. Pins the status-code contract between the two
// sides, which hand-written fakes cannot.
func TestPropose_AgainstTheDaemonsHandler(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sapi-propose-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)
	srv, _ := daemontest.New(t, identity.Prod, wire.Build{}, host.NewStateCache(), route.New(identity.Prod.TLD))
	ln, err := srv.Listen()
	require.NoError(t, err)
	srv.ServeForTest(t, ln)

	project := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(project, "devm.yaml"), []byte("project:\n  name: p\n"), 0o644))
	withDiscoverProject(t, LocalProject{MacCwd: project, Name: "p"}, nil)

	orig := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w
	t.Cleanup(func() { os.Stdout = orig })
	code := runProposeTest(t, client.New(identity.Prod), "add x")
	require.NoError(t, w.Close())
	os.Stdout = orig
	out, err := io.ReadAll(r)
	require.NoError(t, err)

	assert.Equal(t, 0, code)
	assert.Contains(t, string(out), "propose: recorded — changed: devm.yaml")
	assert.Contains(t, string(out), "devm approve")
	meta, ok, err := host.ReadLastProposal(identity.Prod, "p")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "mac", meta.Source)
	assert.Equal(t, "add x", meta.Reason)
}

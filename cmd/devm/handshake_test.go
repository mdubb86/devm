package main

import (
	"context"
	"io"
	"os"
	"testing"

	"github.com/mdubb86/devm/internal/daemon/daemontest"
	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureStderr redirects os.Stderr for the duration of fn and returns
// everything written to it. Used to assert daemonHandshake's drift
// warning without needing a real terminal.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stderr = w
	t.Cleanup(func() { os.Stderr = orig })

	fn()

	require.NoError(t, w.Close())
	os.Stderr = orig
	out, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(out)
}

// startHandshakeDaemon spins a real operator.Server of build, bound
// to a temp socket under a $HOME-scoped runtime dir. daemonHandshake
// talks to it via the default client.New(), which resolves
// the socket from identity.Prod.SocketPath(). /handshake serves Build
// and per-project proxy health from the StateCache; projectProxy seeds
// project "p"'s iron-proxy health
// (nil means the project has no cache row — matches a project that
// has never run). Its host reports the project's VM running.
func startHandshakeDaemon(t *testing.T, build wire.Build, projectProxy *wire.ProxyHealth) func() {
	t.Helper()
	// os.MkdirTemp("/tmp", ...) rather than t.TempDir(): the latter nests
	// under a path keyed on the test name, which blows macOS's ~104-byte
	// AF_UNIX path limit for tests with long names.
	dir, err := os.MkdirTemp("/tmp", "sapi-hs-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)

	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)
	cache := host.NewStateCache()
	cache.SetBuild(build)
	if projectProxy != nil {
		cache.AddProject("p")
		cache.SetIronProxyHealth("p", *projectProxy)
	}
	srv, _ := daemontest.New(t, identity.Prod, cache.Global().Build, cache, route.New(identity.Prod.TLD))

	ln, err := srv.Listen()
	require.NoError(t, err)
	stop := srv.ServeForTest(t, ln)

	return stop
}

func TestDaemonHandshake_FingerprintMatch_NoError(t *testing.T) {
	origFingerprint := Fingerprint
	Fingerprint = "fp-match"
	t.Cleanup(func() { Fingerprint = origFingerprint })

	cleanup := startHandshakeDaemon(t, wire.Build{Fingerprint: "fp-match"}, nil)
	defer cleanup()

	cfg := schema.Config{Project: schema.Project{Name: "p"}}
	err := daemonHandshake(context.Background(), identity.Prod, cfg.Project.Name)
	assert.NoError(t, err)
}

func TestDaemonHandshake_FingerprintDrift_ReturnsActionableError(t *testing.T) {
	origFingerprint := Fingerprint
	Fingerprint = "fp-cli"
	t.Cleanup(func() { Fingerprint = origFingerprint })

	cleanup := startHandshakeDaemon(t, wire.Build{Fingerprint: "fp-daemon", BinaryPath: "/daemon/path"}, nil)
	defer cleanup()

	cfg := schema.Config{Project: schema.Project{Name: "p"}}
	err := daemonHandshake(context.Background(), identity.Prod, cfg.Project.Name)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "devm daemon is out of sync with this CLI")
	assert.Contains(t, err.Error(), "fp-daemon")
	assert.Contains(t, err.Error(), "fp-cli")
	assert.Contains(t, err.Error(), "devm install")
}

func TestDaemonHandshake_DaemonUnreachable_ToleratedNoError(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // no daemon listening here
	cfg := schema.Config{Project: schema.Project{Name: "p"}}
	err := daemonHandshake(context.Background(), identity.Prod, cfg.Project.Name)
	assert.NoError(t, err)
}

// TestDaemonHandshake_ProxyDrift_WarnsAndDoesNotHeal covers the CLI's
// part in iron-proxy drift: it only reports it. The daemon heals a dead
// iron-proxy itself, and `devm reconcile` heals what it cannot.
// daemonHandshake only reports it, with a stderr warning, and does not
// fail.
func TestDaemonHandshake_ProxyDrift_WarnsAndDoesNotHeal(t *testing.T) {
	origFingerprint := Fingerprint
	Fingerprint = "fp-match"
	t.Cleanup(func() { Fingerprint = origFingerprint })

	// "p" is seeded into the cache as a known project with a missing
	// iron-proxy — the state a real daemon's watchdog warmup would have
	// already reconciled by the time any /handshake request lands.
	cleanup := startHandshakeDaemon(t, wire.Build{Fingerprint: "fp-match"}, &wire.ProxyHealth{Status: wire.ProxyMissing})
	defer cleanup()

	cfg := schema.Config{Project: schema.Project{Name: "p"}}

	var err error
	stderr := captureStderr(t, func() {
		err = daemonHandshake(context.Background(), identity.Prod, cfg.Project.Name)
	})

	assert.NoError(t, err, "drift must be reported, not surfaced as an error")
	assert.Contains(t, stderr, "warning: iron-proxy for p is missing")
	assert.Contains(t, stderr, "devm reconcile")
}

// TestDaemonHandshake_ProxyDrift_VMStopped_NoWarning pins the "don't
// nag when a cold-start will heal" case: post-upgrade or after any
// stop, ComputeProxyHealth reports ProxyMissing, but `devm shell` /
// `devm start` will cold-start and startVM respawns iron-proxy
// fresh. Warning users to run `devm reconcile` in that state tells
// them to run a command that's redundant with what they just typed.
//
// The test daemon's host here reports the VM not running, which is
// what vmIsRunning reads to suppress the warning. Contrast with the
// previous test, whose host reports it running, so the warning fires.
func TestDaemonHandshake_ProxyDrift_VMStopped_NoWarning(t *testing.T) {
	origFingerprint := Fingerprint
	Fingerprint = "fp-match"
	t.Cleanup(func() { Fingerprint = origFingerprint })

	dir, err := os.MkdirTemp("/tmp", "sapi-hs-vmstop-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)

	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)
	cache := host.NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "fp-match"})
	srv, vm := daemontest.New(t, identity.Prod, cache.Global().Build, cache, route.New(identity.Prod.TLD))
	vm.Present, vm.Running = false, false

	ln, err := srv.Listen()
	require.NoError(t, err)
	srv.ServeForTest(t, ln)

	cfg := schema.Config{Project: schema.Project{Name: "p"}}

	var hsErr error
	stderr := captureStderr(t, func() {
		hsErr = daemonHandshake(context.Background(), identity.Prod, cfg.Project.Name)
	})

	assert.NoError(t, hsErr)
	assert.NotContains(t, stderr, "iron-proxy",
		"warning must be suppressed when the VM is not running — cold-start will heal")
}

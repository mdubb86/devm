package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/volimage"
	"github.com/mdubb86/devm/internal/wire"
)

// purgeDaemon serves a test daemon whose host sees the VMs vms, and
// returns a client for it.
func purgeDaemon(t *testing.T, vms ...string) *client.Client {
	t.Helper()
	srv, ops := newTestDaemonWithStops(t)
	ops.VMNames = vms
	serveTestDaemon(t, srv)
	return client.New(identity.Prod)
}

// runtimeProjectDir makes project's directory on the host with a 4 KiB
// file in it.
func runtimeProjectDir(t *testing.T, project string) string {
	t.Helper()
	dir := filepath.Join(identity.Prod.RuntimeDir(), project)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "data"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "data", "file"), bytes.Repeat([]byte("x"), 4096), 0o644))
	return dir
}

func TestRunPurge_NoOrphans_NoCandidates(t *testing.T) {
	c := purgeDaemon(t, "live")
	live := runtimeProjectDir(t, "live")

	var buf bytes.Buffer
	require.NoError(t, runPurge(context.Background(), c, false, true, &buf))
	assert.Equal(t, "skipped 'live': VM still exists\n", buf.String())
	assert.DirExists(t, live)
}

func TestRunPurge_DryRun_ListsOrphans_DeletesNothing(t *testing.T) {
	c := purgeDaemon(t)
	orphan := runtimeProjectDir(t, "orphan")

	var buf bytes.Buffer
	require.NoError(t, runPurge(context.Background(), c, true, true, &buf)) // yes is ignored under dry-run
	assert.Equal(t, "would delete 'orphan' (4.0K)\n", buf.String())
	assert.DirExists(t, orphan)
}

func TestRunPurge_MixedLiveAndOrphan_SkipsLive_DeletesOrphan(t *testing.T) {
	c := purgeDaemon(t, "live")
	live := runtimeProjectDir(t, "live")
	orphan := runtimeProjectDir(t, "orphan")
	stated := runtimeProjectDir(t, "stated")
	require.NoError(t, host.WriteStateSnapshot(identity.Prod, "stated", host.StateSnapshot{Cfg: schema.Config{Project: schema.Project{Name: "stated"}}}))

	var buf bytes.Buffer
	require.NoError(t, runPurge(context.Background(), c, false, true, &buf))
	assert.Equal(t, "skipped 'live': VM still exists\n"+
		"skipped 'stated': state file exists\n"+
		"candidate 'orphan' (4.0K)\n"+
		"deleted 'orphan'\n", buf.String())
	assert.DirExists(t, live)
	assert.DirExists(t, stated)
	assert.NoDirExists(t, orphan)
}

// A deletion the host cannot do fails the command, naming the project;
// the project it could delete is gone.
func TestRunPurge_FailedDeleteFailsTheCommand(t *testing.T) {
	c := purgeDaemon(t)
	stuck := runtimeProjectDir(t, "stuck")
	orphan := runtimeProjectDir(t, "orphan")
	require.NoError(t, os.Chmod(filepath.Join(stuck, "data"), 0o500))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(stuck, "data"), 0o700) })

	var buf bytes.Buffer
	err := runPurge(context.Background(), c, false, true, &buf)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not delete stuck: ")
	assert.Contains(t, err.Error(), "(deleted: orphan)")
	assert.NotContains(t, buf.String(), "deleted '")
	assert.DirExists(t, stuck)
	assert.NoDirExists(t, orphan)
}

// Each image a candidate holds is listed under it, with the space it
// uses, so the question says what it deletes.
func TestRunPurge_ListsEachImageUnderItsCandidate(t *testing.T) {
	c := purgeDaemon(t)
	orphan := runtimeProjectDir(t, "orphan")
	require.NoError(t, os.MkdirAll(filepath.Join(orphan, "volumes"), 0o700))
	store, err := volimage.Open(identity.Prod, "orphan")
	require.NoError(t, err)
	for _, name := range []string{"app", "data"} {
		_, err := store.Ensure(name, 1<<30)
		require.NoError(t, err)
	}

	var buf bytes.Buffer
	require.NoError(t, runPurge(context.Background(), c, true, false, &buf))
	assert.Regexp(t, `^would delete 'orphan' \(\S+\)\n  image app \(\S+ used\)\n  image data \(\S+ used\)\n$`, buf.String())
}

// A candidate whose size the host cannot tell is shown as unknown,
// with why.
func TestRunPurge_UnknownSize(t *testing.T) {
	c := purgeDaemon(t)
	orphan := runtimeProjectDir(t, "orphan")
	require.NoError(t, os.Chmod(filepath.Join(orphan, "data"), 0o000))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(orphan, "data"), 0o700) })

	var buf bytes.Buffer
	require.NoError(t, runPurge(context.Background(), c, true, false, &buf))
	assert.Regexp(t, `^would delete 'orphan' \(unknown: .*permission denied\)\n$`, buf.String())
}

func TestRunPurge_NothingToPurge(t *testing.T) {
	c := purgeDaemon(t)
	var buf bytes.Buffer
	require.NoError(t, runPurge(context.Background(), c, false, true, &buf))
	assert.Equal(t, "nothing to purge\n", buf.String())
}

// A purge the host refuses, because what it would delete changed since
// the plan, prints the host's text as-is and nothing is deleted.
func TestRunPurge_RefusalIsVerbatim(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sapi-purge-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)
	const refusal = "nothing was purged: 'orphan' is kept now: VM still exists; run `devm purge` again"
	mux := http.NewServeMux()
	mux.HandleFunc("/purge/plan", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"items":[{"project":"orphan","bytes":"1"}]}`))
	})
	mux.HandleFunc("/purge", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(refusal))
	})
	ln, err := net.Listen("unix", identity.Prod.SocketPath())
	require.NoError(t, err)
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	var buf bytes.Buffer
	err = runPurge(context.Background(), client.New(identity.Prod), false, true, &buf)
	var hostRefusal *client.HostRefusal
	require.ErrorAs(t, err, &hostRefusal)
	assert.Equal(t, refusal, err.Error())
	assert.Equal(t, "candidate 'orphan' (1B)\n", buf.String())
}

// Purge needs the daemon: with none listening it fails saying so, and
// deletes nothing.
func TestPurge_DaemonDown(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sapi-purge-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)
	abandoned := runtimeProjectDir(t, "p")

	t.Cleanup(func() { purgeYes = false })
	purgeYes = true
	err = runE(purgeCmd, nil)
	var down *client.DaemonDownError
	require.ErrorAs(t, err, &down)
	assert.Equal(t, "the devm daemon is not running (nothing answers on "+identity.Prod.SocketPath()+"); start it with `devm service start`", err.Error())
	assert.DirExists(t, abandoned)
}

// Against a daemon built from other source, purge and volume ls stop
// with the out-of-sync error before they ask the daemon anything
// else, the project included: the handshake daemon answers nothing
// but its build.
func TestPurgeVolume_DaemonOutOfSync(t *testing.T) {
	origFingerprint := Fingerprint
	Fingerprint = "fp-cli"
	t.Cleanup(func() { Fingerprint = origFingerprint })
	startHandshakeDaemon(t, wire.Build{Fingerprint: "fp-daemon", BinaryPath: "/daemon/path"}, nil)
	stubResolveProjectFn(t, "p", t.TempDir())

	for name, run := range map[string]func() error{
		"purge":     func() error { return runE(purgeCmd, nil) },
		"volume ls": func() error { return runE(volumeLsCmd, nil) },
		"volume rm": func() error { return runE(volumeRmCmd, []string{"old"}) },
	} {
		t.Run(name, func(t *testing.T) {
			err := run()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "devm daemon is out of sync with this CLI")
		})
	}
}

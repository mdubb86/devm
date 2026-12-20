package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/daemon/daemontest"
	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/orchestrator"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// startStatusAllDaemon spins a real operator.Server bound to a temp
// socket — same technique startHandshakeDaemon uses in
// handshake_test.go. /status/all serves its rows from cache, so
// callers pre-seed it.
func startStatusAllDaemon(t *testing.T, cache *host.StateCache) func() {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sapi-sa-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)

	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)
	srv, _ := daemontest.New(t, identity.Prod, cache.Global().Build, cache, route.New(identity.Prod.TLD))

	ln, err := srv.Listen()
	require.NoError(t, err)
	stop := srv.ServeForTest(t, ln)

	return stop
}

// TestStatusAll_ClientRoundTrip exercises the full `devm status --all`
// pipeline the CLI drives: Client.StatusAll against a real daemon,
// then the same exit-decision helper RunE calls. Doesn't invoke RunE
// itself since that os.Exit()s on drift — see anyProjectNeedsReconcile
// for the unit-tested decision logic.
func TestStatusAll_ClientRoundTrip(t *testing.T) {
	cache := host.NewStateCache()
	cache.AddProject("p")
	cache.SetVMState("p", host.VMRunning)
	cache.SetIronProxyHealth("p", wire.ProxyHealth{Status: wire.ProxyMissing})
	cleanup := startStatusAllDaemon(t, cache)
	defer cleanup()

	rows, err := client.New(identity.Prod).StatusAll(context.Background())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "p", rows[0].Name)
	assert.True(t, rows[0].VMRunning)
	assert.Equal(t, wire.ProxyMissing, rows[0].Proxy.Status)
	assert.True(t, anyProjectNeedsReconcile(rows))
}

// TestStatus_DoesNotParseTheWorkingCopy: status parses nothing from
// devm.yaml beyond its project.name, so one that does not validate
// still gets a status; the approve gate line, from the daemon's hash
// compare, is what reports that it changed.
func TestStatus_DoesNotParseTheWorkingCopy(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"),
		[]byte("project:\n  name: p\n  vm_name: legacy\n"), 0o644))
	startResolveDaemon(t)
	stubResolveProjectFn(t, "p", dir)

	res, err := projectStatus(context.Background(), identity.Prod)
	require.NoError(t, err)
	assert.Equal(t, "p", res.Sandbox)
}

// TestAnyProjectNeedsReconcile covers the exit-4 decision `devm status
// --all` makes: reconcile is required only when a *running* VM's
// iron-proxy is unhealthy — stopped VMs are excluded, matching
// FormatStatusAllText's "—" columns for stopped rows.
func TestAnyProjectNeedsReconcile(t *testing.T) {
	cases := []struct {
		name string
		rows []wire.ProjectStatus
		want bool
	}{
		{
			name: "empty",
			rows: nil,
			want: false,
		},
		{
			name: "all ok",
			rows: []wire.ProjectStatus{
				{Name: "a", VMRunning: true, Proxy: wire.ProxyHealth{Status: wire.ProxyOK}},
			},
			want: false,
		},
		{
			name: "running missing",
			rows: []wire.ProjectStatus{
				{Name: "a", VMRunning: true, Proxy: wire.ProxyHealth{Status: wire.ProxyMissing}},
			},
			want: true,
		},
		{
			name: "running stale",
			rows: []wire.ProjectStatus{
				{Name: "a", VMRunning: true, Proxy: wire.ProxyHealth{Status: wire.ProxyStale}},
			},
			want: true,
		},
		{
			name: "stopped missing is excluded",
			rows: []wire.ProjectStatus{
				{Name: "a", VMRunning: false, Proxy: wire.ProxyHealth{Status: wire.ProxyMissing}},
			},
			want: false,
		},
		{
			name: "mixed - one bad running",
			rows: []wire.ProjectStatus{
				{Name: "a", VMRunning: true, Proxy: wire.ProxyHealth{Status: wire.ProxyOK}},
				{Name: "b", VMRunning: true, Proxy: wire.ProxyHealth{Status: wire.ProxyMissing}},
				{Name: "c", VMRunning: false, Proxy: wire.ProxyHealth{Status: wire.ProxyMissing}},
			},
			want: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, anyProjectNeedsReconcile(tc.rows))
		})
	}
}

// startApproveStatusDaemon spins a real operator.Server, whose host
// answers the approve review, on identity.Prod's socket, scoped to a
// temp $HOME so it never collides with a real devm daemon. Returns a
// cleanup.
func startApproveStatusDaemon(t *testing.T) func() {
	t.Helper()
	return serveTestDaemon(t, newTestDaemon(t))
}

// TestStatus_ShowsDivergedApproveState verifies `devm status`'s
// approve-gate line reports the daemon's divergence verdict when the
// on-disk devm.yaml no longer matches the last-approved snapshot.
func TestStatus_ShowsDivergedApproveState(t *testing.T) {
	cleanup := startApproveStatusDaemon(t)
	defer cleanup()

	macCwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"),
		[]byte("project:\n  name: p\nenv:\n  FOO: new\n"), 0644))

	store := approve.NewStore(identity.Prod)
	require.NoError(t, store.Write("p", []byte("project:\n  name: p\nenv:\n  FOO: old\n"), nil, nil, nil, nil, "user"))

	res, err := orchestrator.RunStatus(identity.Prod, "p", macCwd, "")
	require.NoError(t, err)
	require.NotNil(t, res.ApproveState)
	assert.True(t, res.ApproveState.Diverged)

	out := orchestrator.FormatStatusText(res)
	assert.Contains(t, out, "devm.yaml changed since the last approval")
	assert.Contains(t, out, "devm approve")
}

// TestStatus_ShowsUpToDateApproveState verifies `devm status`'s
// approve-gate line reports "up to date" when the on-disk devm.yaml
// matches the last-approved snapshot exactly.
func TestStatus_ShowsUpToDateApproveState(t *testing.T) {
	cleanup := startApproveStatusDaemon(t)
	defer cleanup()

	contents := []byte("project:\n  name: p\nenv:\n  FOO: same\n")
	macCwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), contents, 0644))

	store := approve.NewStore(identity.Prod)
	require.NoError(t, store.Write("p", contents, nil, nil, nil, nil, "user"))

	res, err := orchestrator.RunStatus(identity.Prod, "p", macCwd, "")
	require.NoError(t, err)
	require.NotNil(t, res.ApproveState)
	assert.False(t, res.ApproveState.Diverged)

	out := orchestrator.FormatStatusText(res)
	assert.Contains(t, out, "Approve gate: up to date.")
}

// TestStatus_ApproveStateFailureIsShown: a daemon that cannot answer
// the approve review gets a line saying the check failed, never
// silence that reads as "nothing to approve".
func TestStatus_ApproveStateFailureIsShown(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sapi-approve-fail-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)
	mux := http.NewServeMux()
	handleProjectStatusAnswer(t, mux, &hostv1.ProjectStatusResponse{SandboxState: hostv1.SandboxState_SANDBOX_STATE_STOPPED})
	mux.HandleFunc("/project/approve/review", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "the disk is full", http.StatusInternalServerError)
	})
	ln, err := net.Listen("unix", identity.Prod.SocketPath())
	require.NoError(t, err)
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	res, err := orchestrator.RunStatus(identity.Prod, "p", t.TempDir(), "")
	require.NoError(t, err)
	assert.Nil(t, res.ApproveState)
	assert.Equal(t, "project/approve/review: status 500: the disk is full", res.ApproveError)
	assert.Contains(t, orchestrator.FormatStatusText(res), "Approve gate: check failed: project/approve/review: status 500: the disk is full")
}

// TestStatus_InvalidProjectNameSurfacesError: discovery itself rejects
// a reserved project.name; `devm status` must return that error, not
// fall back to the daemon-only view reserved for "no devm.yaml here".
func TestStatus_InvalidProjectNameSurfacesError(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"),
		[]byte("project:\n  name: mutagen\n"), 0o644))
	t.Chdir(dir)
	t.Setenv("HOME", t.TempDir())

	statusCmd.SetContext(context.Background())
	err := statusCmd.RunE(statusCmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "devm-internal storage dir")
}

// TestStatus_DanglingDevmYAMLSurfacesError: a broken devm.yaml symlink
// is a project devm cannot read, not "no project here".
func TestStatus_DanglingDevmYAMLSurfacesError(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "devm.yaml")))
	t.Chdir(dir)
	t.Setenv("HOME", t.TempDir())

	statusCmd.SetContext(context.Background())
	err := statusCmd.RunE(statusCmd, nil)
	require.Error(t, err)
	assert.NotErrorIs(t, err, config.ErrNoConfig)
}

// status lists the snapshot entries of the config applied to the
// sandbox, which it reads under devm's data directory, never entries
// the working copy names.
func TestStatus_SnapshotsComeFromTheAppliedConfig(t *testing.T) {
	cleanup := startApproveStatusDaemon(t)
	defer cleanup()
	applied := schema.Config{Project: schema.Project{Name: "p"}}
	applied.Snapshots.Entries = map[string]schema.Snapshot{"db": {}}
	applied.Snapshots.Order = []string{"db"}
	require.NoError(t, host.WriteStateSnapshot(identity.Prod, "p", host.StateSnapshot{Cfg: applied}))
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"), []byte("project:\n  name: p\nsnapshots:\n  guestpick: {}\n"), 0o644))

	res, err := orchestrator.RunStatus(identity.Prod, "p", dir, "")
	require.NoError(t, err)
	var names []string
	for _, e := range res.Snapshots {
		names = append(names, e.GetName())
	}
	assert.Equal(t, []string{"db"}, names)
}

// status renders nothing from the working copy: a guest-written
// template that would run for minutes (named as a service template
// whose source is the synced devm.sh) leaves status quick, and the
// files that differ from the approval are named instead. The template
// spins without output, so a regression burns CPU, not memory.
func TestStatus_RendersNothingFromTheWorkingCopy(t *testing.T) {
	cleanup := startApproveStatusDaemon(t)
	defer cleanup()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.yaml"), []byte(
		"project:\n  name: p\nservices:\n  x:\n    port: 8080\n    templates:\n      - source: devm.sh\n        output: /tmp/x\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devm.sh"), []byte(
		"{{range 1000000000}}{{range 1000000000}}{{end}}{{end}}\n"), 0o644))
	require.NoError(t, approve.NewStore(identity.Prod).Write("p", []byte("project:\n  name: p\n"), nil, nil, nil, nil, "user"))
	stubResolveProjectFn(t, "p", dir)

	type result struct {
		res orchestrator.StatusResult
		err error
	}
	done := make(chan result, 1)
	go func() {
		res, err := projectStatus(context.Background(), identity.Prod)
		done <- result{res, err}
	}()
	select {
	case r := <-done:
		require.NoError(t, r.err)
		out := orchestrator.FormatStatusText(r.res)
		assert.Contains(t, out, "devm.yaml, devm.sh changed since the last approval")
		assert.Contains(t, out, "devm approve")
	case <-time.After(5 * time.Second):
		t.Fatal("devm status did not finish: it is rendering the working copy")
	}
}

// With no daemon, status in a project shows what it can: the daemon
// view it shows outside a project, which says the daemon is down.
func TestStatus_DaemonDownInAProjectShowsTheDaemonView(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sapi-status-down-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	project := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(project, "devm.yaml"), []byte("project:\n  name: p\n"), 0o644))
	stubResolveProjectFn(t, "p", project)

	res, err := projectStatus(context.Background(), identity.Prod)
	require.NoError(t, err)
	assert.False(t, res.HasProject)
	assert.Equal(t, orchestrator.ProbeDaemon(context.Background(), identity.Prod, Fingerprint), res.Daemon)
}

// statusHostOnly are what `devm status` reads on the host: the CLI asks
// the daemon for them. Each is a package's name, or a function's name
// called through any package.
var statusHostOnly = struct{ packages, funcs []string }{
	packages: []string{"tart", "snapshot", "guestexec"},
	funcs:    []string{"RuntimeDir", "StateDir", "ReadStateSnapshot", "GuestFacingConfig"},
}

// `devm status` reaches the host only through the daemon: neither the
// command, its status collection nor its rendering lists VMs, runs a
// command in the guest or reads the host's state directory.
func TestStatusFiles_LeaveTheHostToTheDaemon(t *testing.T) {
	orchestrator := filepath.Join("..", "..", "internal", "orchestrator")
	for _, file := range []string{"status.go", filepath.Join(orchestrator, "status.go"), filepath.Join(orchestrator, "format.go")} {
		for _, use := range hostOnlyUses(t, file, statusHostOnly.packages, statusHostOnly.funcs) {
			t.Errorf("%s uses %s", file, use)
		}
	}
}

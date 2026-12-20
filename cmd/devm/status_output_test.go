package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/orchestrator"
)

// goldenStatuses are the host's answers for project p; testdata/status/
// pins what `devm status` prints for each.
func goldenStatuses() map[string]*hostv1.ProjectStatusResponse {
	return map[string]*hostv1.ProjectStatusResponse{
		"running": {
			SandboxState: hostv1.SandboxState_SANDBOX_STATE_RUNNING,
			Sessions: []*hostv1.GuestSession{
				{Pid: 42, Comm: "bash", Tty: "pts/0", User: "devm"},
				{Pid: 77, Comm: "evil\x1b[2J", Tty: "pts/1", User: "devm"},
			},
			Snapshots: []*hostv1.SnapshotEntryStatus{
				{Name: "pg", LatestTs: proto.String("2026-11-16T0300-00"), Meta: &hostv1.SnapshotMeta{DurationMs: 2400, SizeBytes: 12 << 20}, RecentFailures: proto.Int32(2)},
				{Name: "redis", LatestTs: proto.String("2026-11-15T0300-00"), Meta: &hostv1.SnapshotMeta{ExitCode: 3, DurationMs: 500}, RecentFailures: proto.Int32(0)},
				{Name: "cache"},
				{Name: "logs", LatestTs: proto.String("2026-11-14T0300-00"), MetaError: proto.String("unmarshal meta: invalid character 'n' looking for beginning of object key string")},
				{Name: "queue", LatestTs: proto.String("2026-11-13T0300-00"), Meta: &hostv1.SnapshotMeta{DurationMs: 150, SizeBytes: 900}, RecentFailuresError: proto.String("parse failures log line: invalid character 'g' looking for beginning of value")},
				{Name: "Bad Name", Error: proto.String(`snapshot: invalid snapshot name "Bad Name": a snapshot name starts with a letter or digit and contains only letters, digits, '.', '_' and '-'`)},
			},
			SnapshotWarnings: []string{`snapshot "old" orphaned (no yaml entry); run 'devm snapshot clear old' or re-add to yaml`},
		},
		"stopped": {SandboxState: hostv1.SandboxState_SANDBOX_STATE_STOPPED},
		"absent":  {SandboxState: hostv1.SandboxState_SANDBOX_STATE_ABSENT},
	}
}

// statusHostDaemon serves a daemon that finds project p and answers
// /project/status with res; every other route is missing, as on a
// daemon whose other status checks fail.
func statusHostDaemon(t *testing.T, res *hostv1.ProjectStatusResponse) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sapi-status-out-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)
	mux := http.NewServeMux()
	handleResolveEcho(t, mux)
	handleProjectStatusAnswer(t, mux, res)
	ln, err := net.Listen("unix", identity.Prod.SocketPath())
	require.NoError(t, err)
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	project := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(project, "devm.yaml"), []byte("project:\n  name: p\n"), 0o644))
	stubResolveProjectFn(t, "p", project)
}

// handleProjectStatusAnswer answers POST /project/status for project p
// on mux, for a fake daemon, with res.
func handleProjectStatusAnswer(t *testing.T, mux *http.ServeMux, res *hostv1.ProjectStatusResponse) {
	mux.HandleFunc("/project/status", func(w http.ResponseWriter, r *http.Request) {
		req := &hostv1.ProjectStatusRequest{}
		body, err := io.ReadAll(r.Body)
		if err == nil {
			err = protojson.Unmarshal(body, req)
		}
		if err != nil || req.GetProject() != "p" {
			t.Errorf("fake daemon: project/status: %v, project %q", err, req.GetProject())
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		out, err := protojson.Marshal(res)
		if err != nil {
			t.Errorf("fake daemon: project/status: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
	})
}

// goldenStatus is `devm status` of p with the host answering res, and
// the Mac-side checks, which depend on the machine, fixed.
func goldenStatus(t *testing.T, res *hostv1.ProjectStatusResponse) orchestrator.StatusResult {
	t.Helper()
	statusHostDaemon(t, res)
	got, err := projectStatus(context.Background(), identity.Prod)
	require.NoError(t, err)
	got.Daemon = orchestrator.DaemonStatus{Running: true, Installed: true, BinaryPath: "/usr/local/bin/devm", Fingerprint: "fp", FingerprintMatchesCLI: true}
	got.DNSHealthy, got.DNSError = true, ""
	got.CATrusted = true
	got.ProxyHealthy, got.ProxyError = true, ""
	// The fake daemon serves no approve review or egress status; the
	// approve and egress lines have their own tests (status_test.go,
	// and internal/orchestrator's).
	got.ApproveError = ""
	got.EgressError = nil
	return got
}

// `devm status` and `devm status --json` print, byte for byte, what
// they printed when the CLI read the host's state itself. The goldens
// were rendered by that code from the same state on disk.
func TestStatusCLI_TextAndJSONUnchanged(t *testing.T) {
	t.Cleanup(func() { orchestrator.UseColor = false })
	for name, res := range goldenStatuses() {
		t.Run(name, func(t *testing.T) {
			got := goldenStatus(t, res)

			orchestrator.UseColor = false
			assertGolden(t, orchestrator.FormatStatusText(got), "status", name+".txt")
			assertGolden(t, orchestrator.FormatStatusJSON(got)+"\n", "status", name+".json")
		})
	}
	// On a terminal the snapshot outcomes are coloured.
	t.Run("running on a terminal", func(t *testing.T) {
		got := goldenStatus(t, goldenStatuses()["running"])
		orchestrator.UseColor = true
		assertGolden(t, orchestrator.FormatStatusText(got), "status", "running-color.txt")
	})
}

// A VM or session listing the host could not make reaches `devm status`
// as unknown with its error, in text and JSON, never as a state.
func TestStatusCLI_HostFailuresShowAsUnknown(t *testing.T) {
	t.Cleanup(func() { orchestrator.UseColor = false })
	orchestrator.UseColor = false
	got := goldenStatus(t, &hostv1.ProjectStatusResponse{SandboxStateError: proto.String("tart: not found")})
	assert.Equal(t, "unknown", got.State)
	text := orchestrator.FormatStatusText(got)
	assert.Contains(t, text, "State:   unknown: tart: not found\n")
	assert.NotContains(t, text, "absent")
	assert.Contains(t, orchestrator.FormatStatusJSON(got), `"state_error": "tart: not found"`)

	got = goldenStatus(t, &hostv1.ProjectStatusResponse{
		SandboxState:  hostv1.SandboxState_SANDBOX_STATE_RUNNING,
		SessionsError: proto.String("guest agent gone"),
	})
	text = orchestrator.FormatStatusText(got)
	assert.Contains(t, text, "Active sessions: unknown: guest agent gone\n")
	assert.NotContains(t, text, "Active sessions (0)")
	assert.Contains(t, orchestrator.FormatStatusJSON(got), `"sessions_error": "guest agent gone"`)
}

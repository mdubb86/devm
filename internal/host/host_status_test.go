package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/snapshot"
)

// fakeVMs is the VM listing: p's VM present and running as set, or
// the listing failing with err.
type fakeVMs struct {
	present, running bool
	err              error
}

func (f fakeVMs) vmListState(context.Context, string) (bool, bool, error) {
	return f.present, f.running, f.err
}

// statusHost serves a host whose status reads from sr, and returns its
// client.
func statusHost(t *testing.T, sr *statusReader) hostv1.HostServiceClient {
	t.Helper()
	hc, closeHost, err := Dial(&hostService{reg: &StartStopRegistry{}, status: sr})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHost()) })
	return hc
}

// seedStatusSnapshots records an applied config for p declaring
// entries pg (a run that passed, with two failures since), redis (one
// that failed), cache (never run), logs (a meta that does not parse),
// queue (a failures log that does not parse) and "Bad Name" (not a
// valid name), and a directory "old" no entry names.
func seedStatusSnapshots(t *testing.T) {
	t.Helper()
	ident := identity.Prod
	cfg := schema.Config{Project: schema.Project{Name: "p"}}
	cfg.Snapshots.Order = []string{"pg", "redis", "cache", "logs", "queue", "Bad Name"}
	cfg.Snapshots.Entries = map[string]schema.Snapshot{}
	for _, n := range cfg.Snapshots.Order {
		cfg.Snapshots.Entries[n] = schema.Snapshot{}
	}
	require.NoError(t, WriteStateSnapshot(ident, "p", StateSnapshot{Cfg: cfg}))

	run := func(entry, ts string, meta *snapshot.Meta, rawMeta string) string {
		require.NoError(t, snapshot.EnsureEntryDir(ident, "p", entry))
		dir, err := snapshot.EntryDir(ident, "p", entry)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, ts+".zst"), nil, 0o644))
		if meta != nil {
			require.NoError(t, snapshot.WriteMeta(dir, ts, *meta))
		} else {
			require.NoError(t, os.WriteFile(filepath.Join(dir, ts+".meta.json"), []byte(rawMeta), 0o644))
		}
		require.NoError(t, snapshot.UpdateLatest(dir, ts))
		return dir
	}
	pg := run("pg", "2026-11-16T0300-00", &snapshot.Meta{TS: "2026-11-16T0300-00", DurationMs: 2400, SizeBytes: 12 << 20}, "")
	now := time.Now().UTC()
	for i := 0; i < 2; i++ {
		ts := snapshot.NewTimestamp(now.Add(-time.Duration(i) * time.Hour))
		require.NoError(t, snapshot.AppendFailure(pg, `{"ts":"`+ts+`","source":"cron","exit_code":1,"reason":"boom"}`))
	}
	run("redis", "2026-11-15T0300-00", &snapshot.Meta{TS: "2026-11-15T0300-00", ExitCode: 3, DurationMs: 500}, "")
	run("logs", "2026-11-14T0300-00", nil, "{not json")
	queue := run("queue", "2026-11-13T0300-00", &snapshot.Meta{TS: "2026-11-13T0300-00", DurationMs: 150, SizeBytes: 900}, "")
	require.NoError(t, os.WriteFile(filepath.Join(queue, "failures.log"), []byte("garbage\n"), 0o644))
	require.NoError(t, snapshot.EnsureEntryDir(ident, "p", "old"))
}

// The host reports a running VM's state, its terminal sessions, each
// applied snapshot entry's latest run and the orphaned snapshot
// directories: everything `devm status` used to read on the Mac.
func TestProjectStatus_HostFacts(t *testing.T) {
	hostReconcileHome(t)
	seedStatusSnapshots(t)
	guest := &fakeSessionsGuest{stdout: "42 bash pts/0 devm\n77 claude pts/1 devm\n"}
	hc := statusHost(t, &statusReader{ident: identity.Prod, vms: fakeVMs{present: true, running: true}, guest: guest})

	got, err := hc.ProjectStatus(t.Context(), &hostv1.ProjectStatusRequest{Project: "p"})
	require.NoError(t, err)
	want := &hostv1.ProjectStatusResponse{
		SandboxState: hostv1.SandboxState_SANDBOX_STATE_RUNNING,
		Sessions: []*hostv1.GuestSession{
			{Pid: 42, Comm: "bash", Tty: "pts/0", User: "devm"},
			{Pid: 77, Comm: "claude", Tty: "pts/1", User: "devm"},
		},
		Snapshots: []*hostv1.SnapshotEntryStatus{
			{Name: "pg", LatestTs: proto.String("2026-11-16T0300-00"), Meta: &hostv1.SnapshotMeta{DurationMs: 2400, SizeBytes: 12 << 20, Ts: "2026-11-16T0300-00", Status: proto.String("ok")}, RecentFailures: proto.Int32(2)},
			{Name: "redis", LatestTs: proto.String("2026-11-15T0300-00"), Meta: &hostv1.SnapshotMeta{ExitCode: 3, DurationMs: 500, Ts: "2026-11-15T0300-00", Status: proto.String("ok")}, RecentFailures: proto.Int32(0)},
			{Name: "cache"},
			{Name: "logs", LatestTs: proto.String("2026-11-14T0300-00"), MetaError: proto.String("unmarshal meta: invalid character 'n' looking for beginning of object key string")},
			{Name: "queue", LatestTs: proto.String("2026-11-13T0300-00"), Meta: &hostv1.SnapshotMeta{DurationMs: 150, SizeBytes: 900, Ts: "2026-11-13T0300-00", Status: proto.String("ok")}, RecentFailuresError: proto.String("parse failures log line: invalid character 'g' looking for beginning of value")},
			{Name: "Bad Name", Error: proto.String(`snapshot: invalid snapshot name "Bad Name": a snapshot name starts with a letter or digit and contains only letters, digits, '.', '_' and '-'`)},
		},
		SnapshotWarnings: []string{`snapshot "old" orphaned (no yaml entry); run 'devm snapshot clear old' or re-add to yaml`},
	}
	assert.True(t, proto.Equal(want, got), "got %v", got)
	assert.Equal(t, 1, guest.runs)
}

// A stopped or absent VM has no sessions to list: the guest is not
// asked.
func TestProjectStatus_NotRunningAsksNoGuest(t *testing.T) {
	for name, tc := range map[string]struct {
		vms  fakeVMs
		want hostv1.SandboxState
	}{
		"stopped": {fakeVMs{present: true}, hostv1.SandboxState_SANDBOX_STATE_STOPPED},
		"absent":  {fakeVMs{}, hostv1.SandboxState_SANDBOX_STATE_ABSENT},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			guest := &fakeSessionsGuest{stdout: "42 bash pts/0 devm\n"}
			sr := &statusReader{ident: identity.Prod, vms: tc.vms, guest: guest}
			got, err := sr.read(context.Background(), "p")
			require.NoError(t, err)
			assert.True(t, proto.Equal(&hostv1.ProjectStatusResponse{SandboxState: tc.want}, got), "got %v", got)
			assert.Zero(t, guest.runs)
		})
	}
}

// A VM listing that fails (tart not installed yet) is reported as the
// VM state's error, never as a state, and the guest is not asked; a
// session listing that fails is reported as the sessions' error. The
// daemon logs both.
func TestProjectStatus_HostFailuresAreReported(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	errs := captureDaemonErrors(t)
	guest := &fakeSessionsGuest{}
	sr := &statusReader{ident: identity.Prod, vms: fakeVMs{err: errors.New("tart: not found")}, guest: guest}
	got, err := sr.read(context.Background(), "p")
	require.NoError(t, err)
	assert.True(t, proto.Equal(&hostv1.ProjectStatusResponse{SandboxStateError: proto.String("tart: not found")}, got), "got %v", got)
	assert.Zero(t, guest.runs)
	assert.Contains(t, errs.String(), "tart: not found")

	sr = &statusReader{ident: identity.Prod, vms: fakeVMs{present: true, running: true}, guest: &fakeSessionsGuest{err: errors.New("guest agent gone")}}
	got, err = sr.read(context.Background(), "p")
	require.NoError(t, err)
	assert.True(t, proto.Equal(&hostv1.ProjectStatusResponse{
		SandboxState:  hostv1.SandboxState_SANDBOX_STATE_RUNNING,
		SessionsError: proto.String("guest agent gone"),
	}, got), "got %v", got)
	assert.Contains(t, errs.String(), "guest agent gone")
}

// A baseline that does not parse fails status, naming the file, rather
// than showing a project with nothing applied.
func TestProjectStatus_UnparseableBaselineFails(t *testing.T) {
	hostReconcileHome(t)
	require.NoError(t, os.MkdirAll(StateDir(identity.Prod), 0o700))
	path := filepath.Join(StateDir(identity.Prod), "p.json")
	require.NoError(t, os.WriteFile(path, []byte("{oh no"), 0o600))
	hc := statusHost(t, &statusReader{ident: identity.Prod, vms: fakeVMs{present: true, running: true}, guest: &fakeSessionsGuest{}})

	_, err := hc.ProjectStatus(t.Context(), &hostv1.ProjectStatusRequest{Project: "p"})
	require.Equal(t, codes.Internal, status.Code(err), "%v", err)
	assert.Contains(t, status.Convert(err).Message(), path)
}

func TestProjectStatus_RejectsABadProject(t *testing.T) {
	hostReconcileHome(t)
	hc := statusHost(t, &statusReader{ident: identity.Prod, vms: fakeVMs{}, guest: &fakeSessionsGuest{}})
	_, err := hc.ProjectStatus(t.Context(), &hostv1.ProjectStatusRequest{Project: "../p"})
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
}

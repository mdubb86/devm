package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/snapshot"
	"github.com/mdubb86/devm/internal/wire"
)

// snapshotHostTest is a host answering snapshot calls for the
// fixture's project.
type snapshotHostTest struct {
	*snapshotFixture
	host hostv1.HostServiceClient
}

func newSnapshotHostTest(t *testing.T, entries ...string) *snapshotHostTest {
	t.Helper()
	f := newSnapshotFixture(t, entries...)
	hc, closeHost, err := Dial(&hostService{
		reg:       f.starts,
		snapshots: &snapshotCalls{ident: f.cfg},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHost()) })
	return &snapshotHostTest{snapshotFixture: f, host: hc}
}

func TestSnapshotCreate_RejectsUnknownSource(t *testing.T) {
	st := newSnapshotHostTest(t)
	_, err := st.host.SnapshotCreate(t.Context(), &hostv1.SnapshotCreateRequest{Project: st.project, Entry: "pg", Source: "bogus"})
	requireStatus(t, err, codes.InvalidArgument, `invalid source "bogus"`)
	_, statErr := os.Stat(st.entryDirA)
	assert.ErrorIs(t, statErr, os.ErrNotExist, "a refused capture writes nothing")
}

// The Mac labels the captures its stop and teardown take, and its
// capture waits for the entry rather than refusing while it is busy.
func TestSnapshotCreate_FromTheMacTakesLifecycleSourcesAndWaits(t *testing.T) {
	st := newSnapshotHostTest(t)
	var seen snapshot.CaptureConfig
	prev := captureFn
	captureFn = func(_ context.Context, cc snapshot.CaptureConfig) (snapshot.Meta, error) {
		seen = cc
		return snapshot.Meta{TS: "2026-11-16T0300-00", Source: cc.Source}, nil
	}
	t.Cleanup(func() { captureFn = prev })

	resp, err := st.host.SnapshotCreate(t.Context(), &hostv1.SnapshotCreateRequest{Project: st.project, Entry: "pg", Source: "on_stop"})
	require.NoError(t, err)
	assert.Equal(t, "on_stop", resp.GetMeta().GetSource())
	assert.Equal(t, wire.SnapshotSourceOnStop, seen.Source)
	assert.False(t, seen.NoWait, "the Mac's own capture waits for the entry")
}

func TestSnapshotList_RoundTripsMeta(t *testing.T) {
	st := newSnapshotHostTest(t)
	require.NoError(t, os.MkdirAll(st.entryDirA, 0o755))
	metas := []snapshot.Meta{
		{TS: "2026-11-17T1000-00", HookName: "backup_pg", ArchiveName: "pg", Source: wire.SnapshotSourceCron, ExitCode: 0, DurationMs: 2400, SizeBytes: 12, Mode: wire.SnapshotModePath, CapturedPath: "/var/lib/pg", IsDir: true, Status: wire.SnapshotStatusPostFailed},
		{TS: "2026-11-16T1000-00", ArchiveName: "pg", Source: wire.SnapshotSourceCLI, Mode: wire.SnapshotModePath, CapturedPath: "/etc/pg.conf", Status: wire.SnapshotStatusOk},
		{TS: "2026-11-15T1000-00", HookName: "backup_pg", ArchiveName: "pg", Source: wire.SnapshotSourceOnStop, ExitCode: 3, DurationMs: 5, SizeBytes: 7},
	}
	for _, m := range metas {
		require.NoError(t, os.WriteFile(filepath.Join(st.entryDirA, m.TS+".zst"), []byte{0}, 0o644))
		require.NoError(t, snapshot.WriteMeta(st.entryDirA, m.TS, m))
	}

	resp, err := st.host.SnapshotList(t.Context(), &hostv1.SnapshotListRequest{Project: st.project, Entry: proto.String("pg")})
	require.NoError(t, err)
	want := []*hostv1.SnapshotMeta{
		{Ts: "2026-11-17T1000-00", HookName: "backup_pg", ArchiveName: "pg", Source: "cron", DurationMs: 2400, SizeBytes: 12, Mode: proto.String("path"), CapturedPath: proto.String("/var/lib/pg"), IsDir: proto.Bool(true), Status: proto.String("post_failed")},
		{Ts: "2026-11-16T1000-00", ArchiveName: "pg", Source: "cli", Mode: proto.String("path"), CapturedPath: proto.String("/etc/pg.conf"), IsDir: proto.Bool(false), Status: proto.String("ok")},
		{Ts: "2026-11-15T1000-00", HookName: "backup_pg", ArchiveName: "pg", Source: "on_stop", ExitCode: 3, DurationMs: 5, SizeBytes: 7, Status: proto.String("ok")},
	}
	require.Len(t, resp.GetMetas(), len(want))
	for i := range want {
		assert.True(t, proto.Equal(want[i], resp.GetMetas()[i]), "meta %d: got %v", i, resp.GetMetas()[i])
	}
	assert.Nil(t, resp.GetMetas()[2].Mode, "a meta recorded without a mode has none on the wire")
}

// The list of every entry carries the orphans: directories no declared
// entry names, and one devm cannot build a path from.
func TestSnapshotList_CarriesOrphans(t *testing.T) {
	st := newSnapshotHostTest(t, "pg")
	seedArchive(t, mustEntryDir(t, st.cfg, st.project, "ghost"), "2026-11-15T1000-00", "backup_ghost")
	require.NoError(t, os.MkdirAll(filepath.Join(st.cfg.RuntimeDir(), st.project, "snapshots", "_planted"), 0o755))

	resp, err := st.host.SnapshotList(t.Context(), &hostv1.SnapshotListRequest{Project: st.project})
	require.NoError(t, err)
	want := []*hostv1.SnapshotMeta{
		{Ts: "2026-11-15T1000-00", HookName: "backup_ghost", ArchiveName: "ghost", Source: "cli", SizeBytes: 1, Status: proto.String("ok"), Orphan: true},
		{ArchiveName: "_planted", Orphan: true, InvalidName: true},
	}
	require.Len(t, resp.GetMetas(), len(want))
	for i := range want {
		assert.True(t, proto.Equal(want[i], resp.GetMetas()[i]), "meta %d: got %v", i, resp.GetMetas()[i])
	}
}

func TestSnapshotRestore_RefusesWhileStartRuns(t *testing.T) {
	st := newSnapshotHostTest(t)
	_, err := st.host.SnapshotCreate(t.Context(), &hostv1.SnapshotCreateRequest{Project: st.project, Entry: "pg", Source: "cli"})
	require.NoError(t, err)
	require.NoError(t, st.starts.beginStart(st.project, func() {}, noRecord))

	_, err = st.host.SnapshotRestore(t.Context(), &hostv1.SnapshotRestoreRequest{Project: st.project, Entry: "pg"})
	requireStatus(t, err, codes.FailedPrecondition, "a start is running for "+st.project)
	assert.Empty(t, st.runner.restoreSink.String(), "a refused restore must not reach the restore hook")
}

func TestSnapshotRestore_NothingToRestore(t *testing.T) {
	st := newSnapshotHostTest(t)
	resp, err := st.host.SnapshotRestore(t.Context(), &hostv1.SnapshotRestoreRequest{Project: st.project, Entry: "pg"})
	require.NoError(t, err)
	assert.False(t, resp.GetRestored())
	assert.Empty(t, st.runner.restoreSink.String(), "the restore hook must not have been called")
}

// The Mac's restore replays the archive the ts names, the latest when
// none does, with its force, and waits for the entry.
func TestSnapshotRestore_ReplaysTheArchive(t *testing.T) {
	st := newSnapshotHostTest(t)
	created, err := st.host.SnapshotCreate(t.Context(), &hostv1.SnapshotCreateRequest{Project: st.project, Entry: "pg", Source: "cli"})
	require.NoError(t, err)

	resp, err := st.host.SnapshotRestore(t.Context(), &hostv1.SnapshotRestoreRequest{Project: st.project, Entry: "pg"})
	require.NoError(t, err)
	assert.True(t, resp.GetRestored())
	assert.Equal(t, "hello", st.runner.restoreSink.String())

	var seen snapshot.RestoreConfig
	prev := restoreFn
	restoreFn = func(_ context.Context, rc snapshot.RestoreConfig) (bool, error) {
		seen = rc
		return true, nil
	}
	t.Cleanup(func() { restoreFn = prev })
	_, err = st.host.SnapshotRestore(t.Context(), &hostv1.SnapshotRestoreRequest{Project: st.project, Entry: "pg", Ts: proto.String(created.GetMeta().GetTs()), Force: true})
	require.NoError(t, err)
	assert.Equal(t, created.GetMeta().GetTs(), seen.TS)
	assert.True(t, seen.Force)
	assert.False(t, seen.NoWait, "the Mac's own restore waits for the entry")
}

func TestSnapshotShowPruneClear(t *testing.T) {
	st := newSnapshotHostTest(t)
	for _, ts := range []string{"2026-11-15T1000-00", "2026-11-16T1000-00", "2026-11-17T1000-00"} {
		seedArchive(t, st.entryDirA, ts, "backup_pg")
	}

	shown, err := st.host.SnapshotShow(t.Context(), &hostv1.SnapshotShowRequest{Project: st.project, Entry: "pg"})
	require.NoError(t, err)
	assert.Equal(t, "2026-11-17T1000-00", shown.GetMeta().GetTs(), "no ts shows the latest")
	shown, err = st.host.SnapshotShow(t.Context(), &hostv1.SnapshotShowRequest{Project: st.project, Entry: "pg", Ts: proto.String("2026-11-15T1000-00")})
	require.NoError(t, err)
	assert.Equal(t, "2026-11-15T1000-00", shown.GetMeta().GetTs())

	pruned, err := st.host.SnapshotPrune(t.Context(), &hostv1.SnapshotPruneRequest{Project: st.project, Entry: "pg", Keep: 1})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"2026-11-15T1000-00", "2026-11-16T1000-00"}, pruned.GetRemoved())

	cleared, err := st.host.SnapshotClear(t.Context(), &hostv1.SnapshotClearRequest{Project: st.project, Entry: "pg"})
	require.NoError(t, err)
	assert.Equal(t, int32(1), cleared.GetRemoved())
	_, err = os.Stat(st.entryDirA)
	assert.ErrorIs(t, err, os.ErrNotExist)

	_, err = st.host.SnapshotShow(t.Context(), &hostv1.SnapshotShowRequest{Project: st.project, Entry: "pg"})
	requireStatus(t, err, codes.NotFound, `no archive for entry "pg"`)
}

// Clear reaches an entry the applied config no longer declares.
func TestSnapshotClear_ClearsAnOrphan(t *testing.T) {
	st := newSnapshotHostTest(t)
	seedArchive(t, mustEntryDir(t, st.cfg, st.project, "orphan"), "2026-11-17T1000-00", "backup_orphan")
	resp, err := st.host.SnapshotClear(t.Context(), &hostv1.SnapshotClearRequest{Project: st.project, Entry: "orphan"})
	require.NoError(t, err)
	assert.Equal(t, int32(1), resp.GetRemoved())
}

// What the user must act on is a refusal or an invalid argument, with
// the text the CLI shows as it is.
func TestSnapshotCalls_RefusalsCarryTheirText(t *testing.T) {
	st := newSnapshotHostTest(t)
	_, err := st.host.SnapshotCreate(t.Context(), &hostv1.SnapshotCreateRequest{Project: st.project, Entry: "nope", Source: "cli"})
	requireStatus(t, err, codes.FailedPrecondition, `entry "nope" is not declared in devm.yaml snapshots:`)

	_, err = st.host.SnapshotPrune(t.Context(), &hostv1.SnapshotPruneRequest{Project: st.project, Entry: "pg", Keep: 0})
	requireStatus(t, err, codes.InvalidArgument, "keep must be positive, got 0")
}

// Every call refuses a project with no applied config, and changes
// nothing.
func TestSnapshotCalls_RefuseWithoutAppliedConfig(t *testing.T) {
	st := newSnapshotHostTest(t, "pg")
	seedArchive(t, st.entryDirA, "2026-11-17T1000-00", "backup_pg")
	require.NoError(t, os.Remove(filepath.Join(StateDir(st.cfg), st.project+".json")))
	text := `project "demo" has no applied config recorded; run ` + "`devm start`" + ` on the Mac`
	ctx := t.Context()
	p := st.project

	_, err := st.host.SnapshotCreate(ctx, &hostv1.SnapshotCreateRequest{Project: p, Entry: "pg", Source: "cli"})
	requireStatus(t, err, codes.FailedPrecondition, text)
	_, err = st.host.SnapshotRestore(ctx, &hostv1.SnapshotRestoreRequest{Project: p, Entry: "pg"})
	requireStatus(t, err, codes.FailedPrecondition, text)
	_, err = st.host.SnapshotList(ctx, &hostv1.SnapshotListRequest{Project: p})
	requireStatus(t, err, codes.FailedPrecondition, text)
	_, err = st.host.SnapshotPrune(ctx, &hostv1.SnapshotPruneRequest{Project: p, Entry: "pg", Keep: 1})
	requireStatus(t, err, codes.FailedPrecondition, text)
	_, err = st.host.SnapshotShow(ctx, &hostv1.SnapshotShowRequest{Project: p, Entry: "pg"})
	requireStatus(t, err, codes.FailedPrecondition, text)
	_, err = st.host.SnapshotClear(ctx, &hostv1.SnapshotClearRequest{Project: p, Entry: "pg"})
	requireStatus(t, err, codes.FailedPrecondition, text)

	stamps, err := snapshot.ListTimestamps(st.entryDirA)
	require.NoError(t, err)
	assert.Len(t, stamps, 1, "a refused clear or prune deletes nothing")
}

// An entry or ts that would build a path outside the entry's own
// directory, or a project name that is not one, is refused before any
// path is built.
func TestSnapshotCalls_RefuseUnsafeNames(t *testing.T) {
	st := newSnapshotHostTest(t)
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	docs := filepath.Join(home, "Documents", "keep.txt")
	approved := filepath.Join(st.cfg.RuntimeDir(), st.project, "approved-snapshot", "devm.yaml")
	for _, p := range []string{docs, approved} {
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700))
		require.NoError(t, os.WriteFile(p, []byte("x"), 0o600))
	}
	ctx := t.Context()
	p := st.project

	for _, entry := range badEntryNames {
		_, err := st.host.SnapshotClear(ctx, &hostv1.SnapshotClearRequest{Project: p, Entry: entry})
		assert.Equal(t, codes.InvalidArgument, status.Code(err), "clear %q: %v", entry, err)
		if entry == "" {
			continue
		}
		_, err = st.host.SnapshotCreate(ctx, &hostv1.SnapshotCreateRequest{Project: p, Entry: entry, Source: "cli"})
		assert.Equal(t, codes.InvalidArgument, status.Code(err), "create %q: %v", entry, err)
		_, err = st.host.SnapshotRestore(ctx, &hostv1.SnapshotRestoreRequest{Project: p, Entry: entry})
		assert.Equal(t, codes.InvalidArgument, status.Code(err), "restore %q: %v", entry, err)
		_, err = st.host.SnapshotList(ctx, &hostv1.SnapshotListRequest{Project: p, Entry: proto.String(entry)})
		assert.Equal(t, codes.InvalidArgument, status.Code(err), "list %q: %v", entry, err)
		_, err = st.host.SnapshotPrune(ctx, &hostv1.SnapshotPruneRequest{Project: p, Entry: entry, Keep: 1})
		assert.Equal(t, codes.InvalidArgument, status.Code(err), "prune %q: %v", entry, err)
		_, err = st.host.SnapshotShow(ctx, &hostv1.SnapshotShowRequest{Project: p, Entry: entry})
		assert.Equal(t, codes.InvalidArgument, status.Code(err), "show %q: %v", entry, err)
	}
	assert.FileExists(t, docs)
	assert.FileExists(t, approved)

	for _, ts := range []string{"../../../../../../secret", "a/b", "nope"} {
		_, err := st.host.SnapshotRestore(ctx, &hostv1.SnapshotRestoreRequest{Project: p, Entry: "pg", Ts: proto.String(ts)})
		assert.Equal(t, codes.InvalidArgument, status.Code(err), "restore ts %q: %v", ts, err)
		_, err = st.host.SnapshotShow(ctx, &hostv1.SnapshotShowRequest{Project: p, Entry: "pg", Ts: proto.String(ts)})
		assert.Equal(t, codes.InvalidArgument, status.Code(err), "show ts %q: %v", ts, err)
	}

	for _, project := range []string{"", "..", "a/b"} {
		_, err := st.host.SnapshotClear(ctx, &hostv1.SnapshotClearRequest{Project: project, Entry: "pg"})
		assert.Equal(t, codes.InvalidArgument, status.Code(err), "clear project %q: %v", project, err)
	}
}

// A capture that fails is the daemon's failure, with its text. The host
// logs nothing: the relay logs it, once
// (TestRelayHandlers_OtherHostFailureIs500AndLoggedOnce).
func TestSnapshotCreate_FailureIsInternal(t *testing.T) {
	st := newSnapshotHostTest(t)
	prev := captureFn
	captureFn = func(context.Context, snapshot.CaptureConfig) (snapshot.Meta, error) {
		return snapshot.Meta{}, errors.New("snapshot: capture: hook exit 3")
	}
	t.Cleanup(func() { captureFn = prev })
	logged := captureDaemonErrors(t)

	_, err := st.host.SnapshotCreate(t.Context(), &hostv1.SnapshotCreateRequest{Project: st.project, Entry: "pg", Source: "cli"})
	requireStatus(t, err, codes.Internal, "create project=demo entry=pg: snapshot: capture: hook exit 3")
	assert.Empty(t, logged.String())
}

// A restore that fails is the daemon's failure, naming the entry and ts
// it was restoring. The host logs nothing: the relay logs it, once
// (TestRelayHandlers_OtherHostFailureIs500AndLoggedOnce).
func TestSnapshotRestore_FailureNamesItsEntry(t *testing.T) {
	st := newSnapshotHostTest(t)
	prev := restoreFn
	restoreFn = func(context.Context, snapshot.RestoreConfig) (bool, error) {
		return false, errors.New("snapshot: restore: hook exit 3")
	}
	t.Cleanup(func() { restoreFn = prev })
	logged := captureDaemonErrors(t)

	_, err := st.host.SnapshotRestore(t.Context(), &hostv1.SnapshotRestoreRequest{Project: st.project, Entry: "pg", Ts: proto.String("2026-11-17T1000-00")})
	requireStatus(t, err, codes.Internal, `restore project=demo entry=pg ts="2026-11-17T1000-00": snapshot: restore: hook exit 3`)
	assert.Empty(t, logged.String())
}

// A restore of an archive captured in another mode than the entry now
// declares is a refusal the user acts on, shown as it is; nothing is
// restored and the daemon logs no failure.
func TestSnapshotRestore_DriftIsARefusal(t *testing.T) {
	st := newSnapshotHostTest(t)
	require.NoError(t, os.MkdirAll(st.entryDirA, 0o755))
	ts := "2026-11-17T1000-00"
	require.NoError(t, os.WriteFile(filepath.Join(st.entryDirA, ts+".zst"), []byte{0}, 0o644))
	require.NoError(t, snapshot.WriteMeta(st.entryDirA, ts, snapshot.Meta{TS: ts, Mode: wire.SnapshotModePath, CapturedPath: "/var/lib/pg", IsDir: true}))
	require.NoError(t, snapshot.UpdateLatest(st.entryDirA, ts))
	logged := captureDaemonErrors(t)

	_, err := st.host.SnapshotRestore(t.Context(), &hostv1.SnapshotRestoreRequest{Project: st.project, Entry: "pg"})
	requireStatus(t, err, codes.FailedPrecondition, "snapshot restore pg: archive is path-mode; yaml now declares stream. Run 'devm snapshot clear pg' to start fresh, or use --force.")
	assert.Empty(t, st.runner.restoreSink.String(), "a refused restore must not reach the restore hook")
	assert.Empty(t, logged.String(), "a drift refusal is not a daemon failure")
	stamps, err := snapshot.ListTimestamps(st.entryDirA)
	require.NoError(t, err)
	assert.Equal(t, []string{ts}, stamps)
}

// An entry the list request sets must name one; unset lists every
// entry.
func TestSnapshotList_RefusesASetEmptyEntry(t *testing.T) {
	st := newSnapshotHostTest(t)
	_, err := st.host.SnapshotList(t.Context(), &hostv1.SnapshotListRequest{Project: st.project, Entry: proto.String("")})
	requireStatus(t, err, codes.InvalidArgument, "entry, when set, must name an entry")
	_, err = st.host.SnapshotList(t.Context(), &hostv1.SnapshotListRequest{Project: st.project})
	require.NoError(t, err)
}

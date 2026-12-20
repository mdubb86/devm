package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/snapshot"
)

// snapshotDaemon serves a fake daemon whose route answers with answer,
// and returns its client.
func snapshotDaemon(t *testing.T, route string, answer http.HandlerFunc) *client.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc(route, answer)
	srv := unixTestServer(mux)
	t.Cleanup(srv.Close)
	return client.NewWithSocket(srv.Listener.Addr().String())
}

// readRequest decodes the host request r carries into req.
func readRequest(t *testing.T, r *http.Request, req proto.Message) {
	t.Helper()
	assert.Equal(t, http.MethodPost, r.Method)
	body, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	require.NoError(t, protojson.Unmarshal(body, req))
}

func TestSnapshotCreate_Dispatches(t *testing.T) {
	got := &hostv1.SnapshotCreateRequest{}
	c := snapshotDaemon(t, "/project/snapshot/create", func(w http.ResponseWriter, r *http.Request) {
		readRequest(t, r, got)
		writeProto(t, w, &hostv1.SnapshotCreateResponse{Meta: &hostv1.SnapshotMeta{
			Ts:          "2026-11-16T0300-00",
			HookName:    "backup_pg",
			ArchiveName: "2026-11-16T0300-00.zst",
			Source:      "cli",
			DurationMs:  2400,
			SizeBytes:   1258291, // ~1.2 MiB
		}})
	})

	var out bytes.Buffer
	require.NoError(t, runSnapshotCreate(context.Background(), c, "p", "pg", &out))
	assert.Equal(t, "p", got.GetProject())
	assert.Equal(t, "pg", got.GetEntry())
	assert.Equal(t, "cli", got.GetSource())
	assert.Equal(t, "snapshot pg saved at 2026-11-16T0300-00 (2.4s, 1.2 MiB)\n", out.String())
}

func TestSnapshotCreate_SurfacesTheRefusal(t *testing.T) {
	c := snapshotDaemon(t, "/project/snapshot/create", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `entry "pg" is not declared in devm.yaml snapshots:`)
	})

	err := runSnapshotCreate(context.Background(), c, "p", "pg", io.Discard)
	require.Error(t, err)
	assert.Equal(t, `devm snapshot create: entry "pg" is not declared in devm.yaml snapshots:`, err.Error())
}

func TestSnapshotList_NoArg_TabulatesColumns(t *testing.T) {
	got := &hostv1.SnapshotListRequest{}
	c := snapshotDaemon(t, "/project/snapshot/list", func(w http.ResponseWriter, r *http.Request) {
		readRequest(t, r, got)
		writeProto(t, w, &hostv1.SnapshotListResponse{Metas: []*hostv1.SnapshotMeta{
			{Ts: "2026-11-16T0300-00", HookName: "backup_pg", ArchiveName: "pg", Source: "cron", DurationMs: 2400, SizeBytes: 1258291, Status: proto.String("ok")},
			{Ts: "2026-11-15T0300-00", HookName: "backup_mysql", ArchiveName: "mysql", Source: "cli", DurationMs: 1800, SizeBytes: 524288, Status: proto.String("ok")},
		}})
	})

	var out bytes.Buffer
	require.NoError(t, runSnapshotList(context.Background(), c, "p", "", &out))
	assert.Equal(t, "p", got.GetProject())
	assert.Nil(t, got.Entry, "no entry is sent as none")

	lines := nonEmptyLines(out.String())
	require.Len(t, lines, 3, "one header + one line per declared entry")
	assert.Regexp(t, `^NAME\s+MODE\s+STATUS\s+LATEST\s+SIZE\s+SOURCE\s*$`, lines[0])
	assert.NotContains(t, lines[0], "ORPHAN", "no orphan rows → no ORPHAN column")
	assert.Regexp(t, `pg\s+stream\s+ok\s+2026-11-16 03:00`, lines[1])
	assert.Regexp(t, `mysql\s+stream\s+ok\s+2026-11-15 03:00`, lines[2])
}

func TestDevmSnapshotList_ShowsModeStatusOrphan(t *testing.T) {
	c := snapshotDaemon(t, "/project/snapshot/list", func(w http.ResponseWriter, r *http.Request) {
		writeProto(t, w, &hostv1.SnapshotListResponse{Metas: []*hostv1.SnapshotMeta{
			{Ts: "2026-11-17T1000-00", ArchiveName: "claude", Mode: proto.String("path"), Status: proto.String("ok"), SizeBytes: 1024, Source: "cli"},
			{Ts: "2026-11-17T0900-00", ArchiveName: "pg", Mode: proto.String("stream"), Status: proto.String("post_failed"), SizeBytes: 2048, Source: "cron"},
			{Ts: "2026-11-15T0000-00", ArchiveName: "stale", Orphan: true},
			{ArchiveName: "_planted", Orphan: true, InvalidName: true},
		}})
	})

	var out bytes.Buffer
	require.NoError(t, runSnapshotList(context.Background(), c, "p", "", &out))
	s := out.String()
	assert.Regexp(t, `claude\s+path\s+ok\s+2026-11-17 10:00`, s)
	assert.Regexp(t, `pg\s+stream\s+post_failed\s+2026-11-17 09:00`, s)
	assert.Regexp(t, `stale\s+stream\s+ok\s+2026-11-15 00:00\s+0 B\s+unknown\s+orphan`, s)
	assert.Regexp(t, `_planted\s+.*orphan \(invalid name; remove by hand\)`, s)
	assert.Regexp(t, `^NAME\s+MODE\s+STATUS\s+LATEST\s+SIZE\s+SOURCE\s+ORPHAN\s*$`, nonEmptyLines(s)[0])
}

func TestSnapshotList_WithArg_ListsArchives(t *testing.T) {
	got := &hostv1.SnapshotListRequest{}
	c := snapshotDaemon(t, "/project/snapshot/list", func(w http.ResponseWriter, r *http.Request) {
		readRequest(t, r, got)
		writeProto(t, w, &hostv1.SnapshotListResponse{Metas: []*hostv1.SnapshotMeta{
			{Ts: "2026-11-16T0300-00", ArchiveName: "a.zst", Source: "cron", SizeBytes: 3000},
			{Ts: "2026-11-15T0300-00", ArchiveName: "b.zst", Source: "cli", SizeBytes: 2000},
			{Ts: "2026-11-14T0300-00", ArchiveName: "c.zst", Source: "cli", SizeBytes: 1000},
		}})
	})

	var out bytes.Buffer
	require.NoError(t, runSnapshotList(context.Background(), c, "p", "pg", &out))
	assert.Equal(t, "p", got.GetProject())
	assert.Equal(t, "pg", got.GetEntry())

	lines := nonEmptyLines(out.String())
	require.Len(t, lines, 3, "one line per archive, newest first")
	// Newest first — the fake server returned them pre-sorted.
	assert.Contains(t, lines[0], "2026-11-16T0300-00")
	assert.Contains(t, lines[1], "2026-11-15T0300-00")
	assert.Contains(t, lines[2], "2026-11-14T0300-00")
	assert.Contains(t, lines[0], "cron")
	assert.Contains(t, lines[1], "cli")
}

func TestSnapshotRestore_DefaultsLatest(t *testing.T) {
	got := &hostv1.SnapshotRestoreRequest{}
	c := snapshotDaemon(t, "/project/snapshot/restore", func(w http.ResponseWriter, r *http.Request) {
		readRequest(t, r, got)
		writeProto(t, w, &hostv1.SnapshotRestoreResponse{Restored: true})
	})

	var out bytes.Buffer
	require.NoError(t, runSnapshotRestore(context.Background(), c, "p", "pg", "", false, &out))
	assert.Equal(t, "p", got.GetProject())
	assert.Equal(t, "pg", got.GetEntry())
	assert.Nil(t, got.Ts, "unspecified ts means latest — server-side resolution")
	assert.False(t, got.GetForce())
	assert.Equal(t, "restored snapshot pg from latest\n", out.String())
}

// A drift refusal is shown as the host words it.
func TestSnapshotRestore_ShowsTheDriftRefusal(t *testing.T) {
	const text = "snapshot restore pg: archive is path-mode; yaml now declares stream. Run 'devm snapshot clear pg' to start fresh, or use --force."
	c := snapshotDaemon(t, "/project/snapshot/restore", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, text)
	})

	err := runSnapshotRestore(context.Background(), c, "p", "pg", "", false, io.Discard)
	require.Error(t, err)
	assert.Equal(t, "devm snapshot restore: "+text, err.Error())
}

// TestSnapshotRestore_NothingToRestore pins the install-hook case: the
// daemon reports the archive did not exist. The CLI must print nothing
// to stdout and return without error.
func TestSnapshotRestore_NothingToRestore(t *testing.T) {
	c := snapshotDaemon(t, "/project/snapshot/restore", func(w http.ResponseWriter, r *http.Request) {
		writeProto(t, w, &hostv1.SnapshotRestoreResponse{Restored: false})
	})

	var out bytes.Buffer
	require.NoError(t, runSnapshotRestore(context.Background(), c, "p", "pg", "", false, &out))
	assert.Empty(t, out.String(), "stdout stays empty — the diagnostic goes to stderr")
}

func TestSnapshotRestore_ExplicitTSAndForceReachTheWire(t *testing.T) {
	got := &hostv1.SnapshotRestoreRequest{}
	c := snapshotDaemon(t, "/project/snapshot/restore", func(w http.ResponseWriter, r *http.Request) {
		readRequest(t, r, got)
		writeProto(t, w, &hostv1.SnapshotRestoreResponse{Restored: true})
	})

	require.NoError(t, runSnapshotRestore(context.Background(), c, "p", "pg", "2026-01-02T0100-00", true, io.Discard))
	assert.Equal(t, "2026-01-02T0100-00", got.GetTs())
	assert.True(t, got.GetForce(), "--force must reach the daemon as force=true")
}

func TestSnapshotPrune_WithKeep(t *testing.T) {
	got := &hostv1.SnapshotPruneRequest{}
	c := snapshotDaemon(t, "/project/snapshot/prune", func(w http.ResponseWriter, r *http.Request) {
		readRequest(t, r, got)
		writeProto(t, w, &hostv1.SnapshotPruneResponse{Removed: []string{"2026-10-01T0300-00"}})
	})

	var out bytes.Buffer
	require.NoError(t, runSnapshotPrune(context.Background(), c, "p", "pg", 3, &out))
	assert.Equal(t, "p", got.GetProject())
	assert.Equal(t, "pg", got.GetEntry())
	assert.Equal(t, int32(3), got.GetKeep())
	assert.Equal(t, "pruned 1 snapshot(s) for pg\n  2026-10-01T0300-00\n", out.String())
}

// TestSnapshotPrune_RequiresName pins the cobra arg validation: a bare
// `devm snapshot prune` (no name) must refuse before any dispatch so the
// user sees the shape error and no "name is empty" leak reaches the
// daemon. We assert the shape of cobra's message ("accepts … arg(s)")
// rather than the literal — the value is the behavior, not the text.
func TestSnapshotPrune_RequiresName(t *testing.T) {
	var outBuf, errBuf bytes.Buffer
	rootCmd.SetOut(&outBuf)
	rootCmd.SetErr(&errBuf)
	rootCmd.SetArgs([]string{"snapshot", "prune", "--keep", "3"})
	t.Cleanup(func() {
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
		rootCmd.SetArgs(nil)
	})
	err := rootCmd.Execute()
	require.Error(t, err)
	msg := err.Error()
	// cobra.ExactArgs(1) produces "accepts N arg(s), received M".
	assert.Contains(t, msg, "accepts")
	assert.Contains(t, msg, "arg")
}

func TestSnapshotShow_PrintsMeta(t *testing.T) {
	got := &hostv1.SnapshotShowRequest{}
	c := snapshotDaemon(t, "/project/snapshot/show", func(w http.ResponseWriter, r *http.Request) {
		readRequest(t, r, got)
		writeProto(t, w, &hostv1.SnapshotShowResponse{Meta: &hostv1.SnapshotMeta{
			Ts:           "2026-11-16T0300-00",
			HookName:     "backup_pg",
			ArchiveName:  "pg",
			Source:       "cli",
			Mode:         proto.String("path"),
			Status:       proto.String("ok"),
			CapturedPath: proto.String("/var/lib/pg"),
			IsDir:        proto.Bool(true),
			DurationMs:   2400,
			SizeBytes:    1258291,
		}})
	})

	var out bytes.Buffer
	require.NoError(t, runSnapshotShow(context.Background(), c, "p", "pg", "", &out))
	assert.Equal(t, "p", got.GetProject())
	assert.Equal(t, "pg", got.GetEntry())
	assert.Nil(t, got.Ts, "empty ts means latest — server-side resolution")
	assert.Equal(t, `ts:            2026-11-16T0300-00
hook_name:     backup_pg
archive_name:  pg
source:        cli
mode:          path
status:        ok
captured_path: /var/lib/pg
is_dir:        true
exit_code:     0
duration:      2.4s
size:          1.2 MiB (1258291 bytes)
`, out.String())
}

// A meta whose run's record is lost shows its archive as a stream one
// of unknown source, ok.
func TestSnapshotShow_LostRecord(t *testing.T) {
	c := snapshotDaemon(t, "/project/snapshot/show", func(w http.ResponseWriter, r *http.Request) {
		writeProto(t, w, &hostv1.SnapshotShowResponse{Meta: &hostv1.SnapshotMeta{Ts: "2026-11-16T0300-00"}})
	})

	var out bytes.Buffer
	require.NoError(t, runSnapshotShow(context.Background(), c, "p", "pg", "", &out))
	assert.Contains(t, out.String(), "source:        unknown\nmode:          stream\nstatus:        ok\n")
	assert.NotContains(t, out.String(), "captured_path")
}

func TestDevmSnapshotClearCmd_PrintsCount(t *testing.T) {
	got := &hostv1.SnapshotClearRequest{}
	c := snapshotDaemon(t, "/project/snapshot/clear", func(w http.ResponseWriter, r *http.Request) {
		readRequest(t, r, got)
		writeProto(t, w, &hostv1.SnapshotClearResponse{Removed: 1})
	})

	var out bytes.Buffer
	require.NoError(t, runSnapshotClear(context.Background(), c, "p", "pg", &out))
	assert.Equal(t, "p", got.GetProject())
	assert.Equal(t, "pg", got.GetEntry())
	assert.Equal(t, "cleared 1 archive(s) for pg\n", out.String())
}

func TestSnapshotClear_SurfacesDaemonError(t *testing.T) {
	c := snapshotDaemon(t, "/project/snapshot/clear", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})

	err := runSnapshotClear(context.Background(), c, "p", "pg", io.Discard)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom")
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

// Snapshot metadata names paths and archives the guest wrote; their
// escape sequences are shown, not acted on.
func TestSnapshotShow_MetaIsShownNotActedOn(t *testing.T) {
	c := snapshotDaemon(t, "/project/snapshot/show", func(w http.ResponseWriter, r *http.Request) {
		writeProto(t, w, &hostv1.SnapshotShowResponse{Meta: &hostv1.SnapshotMeta{
			Ts:           "2026-11-16T0300-00",
			HookName:     "backup\x1b[2K️",
			ArchiveName:  "a.zst",
			CapturedPath: proto.String("/home/devm/x\r/etc"),
			IsDir:        proto.Bool(true),
		}})
	})

	var out bytes.Buffer
	require.NoError(t, runSnapshotShow(context.Background(), c, "p", "pg", "", &out))
	assert.Contains(t, out.String(), `backup<U+001B>[2K<U+FE0F>`)
	assert.Contains(t, out.String(), `/home/devm/x<U+000D>/etc`)
	assert.NotContains(t, out.String(), "\x1b")
	assert.NotContains(t, out.String(), "\r")
}

// A meta with no mode on the wire shows the mode the host resolves a
// sidecar with no mode to.
func TestListMode_AbsentModeIsTheHostsEffectiveMode(t *testing.T) {
	assert.Equal(t, string(snapshot.Meta{}.EffectiveMode()), listMode(&hostv1.SnapshotMeta{}))
	assert.Equal(t, "path", listMode(&hostv1.SnapshotMeta{Mode: proto.String("path")}))
}

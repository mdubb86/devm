package host

import (
	"context"
	"io"
	"log"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/logstore"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// SpawnMutagen runs `mutagen daemon run` behind the setsid shim, in a
// session of its own, writing to the mutagen log store.
func TestSpawnMutagen_StartsTheDaemonBehindTheShim(t *testing.T) {
	cfg := testMutagenCfg(t)
	_, _ = stubMutagenSpawnSeams(t)
	origDetached := startDetachedFn
	t.Cleanup(func() { startDetachedFn = origDetached })
	var started *exec.Cmd
	startDetachedFn = func(cmd *exec.Cmd, stderr io.WriteCloser) error {
		started = cmd
		return stderr.Close()
	}
	mutagenDaemonStartFn = func(cli *mutagen.CLI, start mutagen.StartFn) (int, error) {
		require.NoError(t, start(cli.Binary, []string{"daemon", "run"}, []string{"A=1"}))
		return os.Getpid(), nil
	}

	require.NoError(t, SpawnMutagen(context.Background(), cfg, supervisor.New(), nil))

	require.NotNil(t, started)
	shim := filepath.Join(cfg.RuntimeDir(), "bin", "devm-setsid-shim")
	assert.Equal(t, shim, started.Path)
	assert.Equal(t, []string{
		shim, "--log-store", filepath.Join(cfg.LogStoreRoot(), "mutagen"), "--source", "mutagen",
		"--", "/fake/bin/mutagen", "daemon", "run",
	}, started.Args)
	assert.Equal(t, []string{"A=1"}, started.Env)
}

// startDetached puts the process in a session of its own and leaves
// its stdin and stdout on /dev/null.
func TestStartDetached_NewSessionAndNullStdio(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	require.NoError(t, startDetached(cmd, discardOut()))
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	sid, err := unix.Getsid(cmd.Process.Pid)
	require.NoError(t, err)
	assert.Equal(t, cmd.Process.Pid, sid, "not a session leader")
	assert.Nil(t, cmd.Stdin)
	assert.Nil(t, cmd.Stdout)
}

// The real shim, started as SpawnMutagen starts it, writes the
// daemon's lines to the mutagen store under source mutagen.
func TestMutagenShimStart_TheDaemonsOutputReachesTheStore(t *testing.T) {
	shim := buildSetsidShim(t)
	store := filepath.Join(t.TempDir(), "mutagen")

	require.NoError(t, mutagenShimStart(shim, store)("sh", []string{"-c", "echo hello"}, os.Environ()))

	var records []logstore.Record
	require.Eventually(t, func() bool {
		var err error
		records, _, err = logstore.Since(store, time.Time{}, nil)
		return err == nil && len(records) > 0
	}, 15*time.Second, 20*time.Millisecond, "nothing reached the store")
	require.Len(t, records, 1)
	assert.Equal(t, "hello", records[0].Msg)
	assert.Equal(t, "mutagen", records[0].Source)
	assert.Empty(t, records[0].Project)
}

// The shim's own report of a store it cannot open reaches the daemon's
// log as an ERROR record under source mutagen.
func TestMutagenShimStart_TheShimsFailuresReachTheDaemonLog(t *testing.T) {
	prev, out, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(out)
		log.SetFlags(flags)
	})
	var buf lockedBuffer
	daemonlog.Install(&buf, "daemon")

	shim := buildSetsidShim(t)
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o644))
	store := filepath.Join(file, "mutagen")

	require.NoError(t, mutagenShimStart(shim, store)("sh", []string{"-c", "echo hello"}, os.Environ()))

	var found *logstore.Record
	require.Eventually(t, func() bool {
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			r, err := logstore.ParseRecord([]byte(line))
			if err == nil && strings.Contains(r.Msg, "open log store") {
				found = &r
				return true
			}
		}
		return false
	}, 15*time.Second, 20*time.Millisecond, "no store failure in the daemon log:\n%s", buf.String())
	assert.Equal(t, "ERROR", found.Level)
	assert.Equal(t, "mutagen", found.Source)
	assert.Empty(t, found.Project)
	assert.Contains(t, found.Msg, store)
}

// buildSetsidShim builds the shim from this tree, which the embedded
// copy may predate.
func buildSetsidShim(t *testing.T) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "shim")
	build := exec.Command("go", "build", "-o", out, "github.com/mdubb86/devm/cmd/devm-setsid-shim")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build shim: %v\n%s", err, output)
	}
	return out
}

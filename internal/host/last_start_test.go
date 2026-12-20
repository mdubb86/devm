package host

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectdir"
	"github.com/mdubb86/devm/internal/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLastStartRoundTrip(t *testing.T) {
	cfg := identity.Prod
	t.Setenv("HOME", t.TempDir())

	stage := "boot"
	msg := "tart run exited"
	started := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	finished := started.Add(42 * time.Second)
	want := wire.LastStart{State: "failed", Stage: &stage, Error: &msg, StartedAt: started, FinishedAt: &finished}
	require.NoError(t, WriteLastStart(cfg, "proj", want))

	got, err := ReadLastStart(cfg, "proj")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, want, *got)

	running := wire.LastStart{State: "running", StartedAt: started}
	require.NoError(t, WriteLastStart(cfg, "proj", running))
	got, err = ReadLastStart(cfg, "proj")
	require.NoError(t, err)
	assert.Equal(t, running, *got, "a later write replaces the record; unset fields read back nil")
}

func TestLastStartAbsentIsNil(t *testing.T) {
	cfg := identity.Prod
	t.Setenv("HOME", t.TempDir())

	got, err := ReadLastStart(cfg, "proj")
	assert.NoError(t, err)
	assert.Nil(t, got)
}

func TestLastStartRejectsUnknownState(t *testing.T) {
	cfg := identity.Prod
	t.Setenv("HOME", t.TempDir())

	err := WriteLastStart(cfg, "proj", wire.LastStart{State: "paused", StartedAt: time.Now()})
	assert.ErrorContains(t, err, `"paused"`)

	path := filepath.Join(cfg.RuntimeDir(), "proj", projectdir.LastStart)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(`{"state":"paused","started_at":"2026-12-03T10:00:00Z"}`), 0o644))
	_, err = ReadLastStart(cfg, "proj")
	assert.ErrorContains(t, err, `"paused"`)

	require.NoError(t, os.WriteFile(path, []byte(`{not json`), 0o644))
	_, err = ReadLastStart(cfg, "proj")
	assert.Error(t, err)
}

func TestLastStartRejectsBadProjectName(t *testing.T) {
	cfg := identity.Prod
	t.Setenv("HOME", t.TempDir())

	assert.Error(t, WriteLastStart(cfg, "../evil", wire.LastStart{State: "running", StartedAt: time.Now()}))
	_, err := ReadLastStart(cfg, "../evil")
	assert.Error(t, err)
}

func TestLastStartConcurrentWrites(t *testing.T) {
	cfg := identity.Prod
	t.Setenv("HOME", t.TempDir())

	states := []string{"running", "succeeded", "failed", "cancelled"}
	barrier := make(chan struct{})
	errs := make(chan error, 40)
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-barrier
			errs <- WriteLastStart(cfg, "proj", wire.LastStart{State: states[i%len(states)], StartedAt: time.Now()})
		}()
	}
	close(barrier)
	wg.Wait()
	close(errs)
	for err := range errs {
		assert.NoError(t, err)
	}

	got, err := ReadLastStart(cfg, "proj")
	require.NoError(t, err)
	require.NotNil(t, got)
	entries, err := os.ReadDir(filepath.Join(cfg.RuntimeDir(), "proj"))
	require.NoError(t, err)
	require.Len(t, entries, 1, "no temp files left behind")
	assert.Equal(t, projectdir.LastStart, entries[0].Name())
	info, err := entries[0].Info()
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
}

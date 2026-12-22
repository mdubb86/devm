package supervisor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/procid"
)

// discardOut is a spawn's output for a test that does not read it.
func discardOut() io.WriteCloser { return nopWriteCloser{io.Discard} }

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// recordingOut is a spawn's output that keeps what it is given and
// counts its closes. A write after a close fails, as the daemon's line
// writer's does, and is counted.
type recordingOut struct {
	mu               sync.Mutex
	buf              bytes.Buffer
	closes           int
	writesAfterClose int
}

func (r *recordingOut) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closes > 0 {
		r.writesAfterClose++
		return 0, errors.New("recordingOut: write after close")
	}
	return r.buf.Write(p)
}

func (r *recordingOut) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closes++
	return nil
}

func (r *recordingOut) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

func (r *recordingOut) closeCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closes
}

// closedOnce waits for out to be closed, then checks it stays closed
// exactly once and was never written to after.
func closedOnce(t *testing.T, out *recordingOut) {
	t.Helper()
	require.Eventually(t, func() bool { return out.closeCount() > 0 }, eventTimeout, 10*time.Millisecond,
		"the spawn's output was never closed")
	time.Sleep(200 * time.Millisecond) // room for a second close to show
	out.mu.Lock()
	defer out.mu.Unlock()
	assert.Equal(t, 1, out.closes, "the spawn's output was closed more than once")
	assert.Zero(t, out.writesAfterClose, "the spawn's output was written to after it was closed")
}

// A spawn's output stays open while it runs and is closed once it is
// stopped, after the child's lines have reached it.
func TestOutput_ClosedOnceTheSpawnIsStopped(t *testing.T) {
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleVM}
	out := &recordingOut{}
	require.NoError(t, s.Spawn(context.Background(), k, exec.Command("sh", "-c", "echo hello; echo oops >&2; exec sleep 30"), nil, out))
	require.Eventually(t, func() bool {
		return strings.Contains(out.String(), "hello") && strings.Contains(out.String(), "oops")
	}, eventTimeout, 10*time.Millisecond, "the child's stdout and stderr reach the spawn's output")
	assert.Zero(t, out.closeCount(), "the output is closed while the spawn runs")
	require.NoError(t, s.Stop(context.Background(), k))
	closedOnce(t, out)
}

// The runs of one spawn share its output: it is closed only once the
// last run is over, and every run's lines reach it.
func TestOutput_ARestartKeepsTheSpawnsOutput(t *testing.T) {
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleVM}
	tmp := t.TempDir()
	counter, crash := filepath.Join(tmp, "starts"), filepath.Join(tmp, "crash")
	out := &recordingOut{}
	require.NoError(t, s.Spawn(context.Background(), k,
		exec.Command("sh", "-c", "echo start >> "+counter+"; echo ran; "+untilExists(crash)+"; exit 1"), nil, out))
	create(t, crash)
	require.Eventually(t, func() bool {
		b, _ := os.ReadFile(counter)
		return strings.Count(string(b), "start") >= 2
	}, eventTimeout, 10*time.Millisecond)
	assert.Zero(t, out.closeCount(), "a restart closed the spawn's output")
	require.NoError(t, s.Stop(context.Background(), k))
	closedOnce(t, out)
	assert.GreaterOrEqual(t, strings.Count(out.String(), "ran"), 2, "every run's output reaches the spawn's output")
}

// A spawn whose exit handler declines the restart is over: its output
// is closed without a Stop, after the run's last lines have reached it.
func TestOutput_ClosedWhenTheExitHandlerDeclinesTheRestart(t *testing.T) {
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleVM}
	out := &recordingOut{}
	exit := filepath.Join(t.TempDir(), "exit")
	require.NoError(t, s.Spawn(context.Background(), k,
		exec.Command("sh", "-c", untilExists(exit)+"; echo last words; exit 1"), func() bool { return false }, out))
	create(t, exit)
	closedOnce(t, out)
	assert.Contains(t, out.String(), "last words")
}

// A first run Spawn reports as never spawned closes the output it was
// given.
func TestOutput_ClosedWhenTheFirstRunFails(t *testing.T) {
	fakeLookup(t, 1, fmt.Errorf("pid 1: %w", procid.ErrGone))
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleVM}
	out := &recordingOut{}
	require.ErrorIs(t, s.Spawn(context.Background(), k, exec.Command("sh", "-c", "exit 1"), nil, out), ErrExitedAtOnce)
	closedOnce(t, out)
}

// A spawn refused because the key is held closes the output it was
// given, and leaves the held spawn's output open.
func TestOutput_ClosedWhenTheSpawnIsRefused(t *testing.T) {
	s := New()
	defer func() { _ = s.pm.Stop() }()
	k := Key{ProjectID: "p", Role: RoleVM}
	held := &recordingOut{}
	require.NoError(t, s.Spawn(context.Background(), k, exec.Command("sleep", "30"), nil, held))
	refused := &recordingOut{}
	require.ErrorIs(t, s.Spawn(context.Background(), k, exec.Command("sleep", "30"), nil, refused), ErrPresent)
	closedOnce(t, refused)
	assert.Zero(t, held.closeCount(), "a refused spawn closed the held spawn's output")
	require.NoError(t, s.Stop(context.Background(), k))
	closedOnce(t, held)
}

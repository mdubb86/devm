package mutagen

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// progressSession is one `sync list --template '{{json .}}' <id>` row in
// mutagen v0.18.1's shape (pkg/api/models/synchronization: Session with
// its embedded SessionState, and Endpoint with its embedded
// EndpointState), as far as SyncProgress reads it.
func progressSession(id, status string, cycles, received uint64) string {
	return fmt.Sprintf(`[{"identifier":%q,"name":"devm-p-repo","paused":false,"status":%q,`+
		`"successfulCycles":%d,`+
		`"alpha":{"protocol":"local","path":"/m","connected":true,"scanned":true},`+
		`"beta":{"protocol":"ssh","host":"devm-p","path":"/home/devm/repo","connected":true,"scanned":true,`+
		`"stagingProgress":{"path":"a/b","receivedSize":%d,"expectedSize":9000,"receivedFiles":3,"expectedFiles":9,"totalReceivedSize":%d}}}]`,
		id, status, cycles, received, received)
}

// flushFake answers `sync flush` by blocking until its context ends or
// release is closed, and `sync list <id>` from progress, which it calls
// with the number of lists so far.
type flushFake struct {
	mu       sync.Mutex
	lists    int
	progress func(n int) string
	release  chan struct{}
}

func (f *flushFake) exec(ctx context.Context, _ string, args []string, _ []string) (string, string, int, error) {
	switch args[1] {
	case "flush":
		select {
		case <-ctx.Done():
			return "", "", -1, fmt.Errorf("mutagen killed: %w", ctx.Err())
		case <-f.release:
			return "", "", 0, nil
		}
	case "list":
		f.mu.Lock()
		f.lists++
		n := f.lists
		f.mu.Unlock()
		return f.progress(n), "", 0, nil
	}
	return "", "", 1, fmt.Errorf("unexpected %v", args)
}

func TestSyncProgress_ReadsMutagensSessionJSON(t *testing.T) {
	f := &flushFake{progress: func(int) string { return progressSession("s1", "staging-beta", 4, 1234) }}
	cli := &CLI{Binary: "/bin/mutagen", Exec: f.exec}
	got, err := cli.SyncProgress(context.Background(), "s1")
	require.NoError(t, err)
	assert.Equal(t, SyncProgress{
		Status:           "staging-beta",
		SuccessfulCycles: 4,
		Beta:             StagingProgress{ReceivedFiles: 3, ReceivedSize: 1234, TotalReceivedSize: 1234},
	}, got)
}

// A session that reports nothing new for the stall window fails the
// flush, and the mutagen process is ended, whatever the total cap.
func TestSyncFlush_FailsWhenTheSessionMakesNoProgress(t *testing.T) {
	f := &flushFake{progress: func(int) string { return progressSession("s1", "staging-beta", 1, 100) }, release: make(chan struct{})}
	cli := &CLI{Binary: "/bin/mutagen", Exec: f.exec, FlushLimits: FlushLimits{Stall: 100 * time.Millisecond, Total: time.Minute, Poll: 10 * time.Millisecond}}
	start := time.Now()
	err := cli.syncFlush(context.Background(), "s1")
	var stalled *FlushStalledError
	require.ErrorAs(t, err, &stalled)
	assert.Equal(t, "s1", stalled.ID)
	assert.Contains(t, err.Error(), "made no progress for 100ms")
	assert.Less(t, time.Since(start), 5*time.Second)
}

// A flush that keeps making progress runs past the stall window.
func TestSyncFlush_WaitsWhileTheSessionProgresses(t *testing.T) {
	f := &flushFake{release: make(chan struct{})}
	f.progress = func(n int) string {
		if n == 30 {
			close(f.release)
		}
		return progressSession("s1", "staging-beta", 1, uint64(100*n))
	}
	cli := &CLI{Binary: "/bin/mutagen", Exec: f.exec, FlushLimits: FlushLimits{Stall: 50 * time.Millisecond, Total: time.Minute, Poll: 10 * time.Millisecond}}
	require.NoError(t, cli.syncFlush(context.Background(), "s1"))
}

// The guest's agent reports staging progress, so it can fake it: the
// total cap ends a flush that never finishes however much it reports.
func TestSyncFlush_FailsAtTheTotalCapEvenWhileProgressing(t *testing.T) {
	f := &flushFake{release: make(chan struct{})}
	f.progress = func(n int) string { return progressSession("s1", "staging-beta", 1, uint64(100*n)) }
	cli := &CLI{Binary: "/bin/mutagen", Exec: f.exec, FlushLimits: FlushLimits{Stall: 50 * time.Millisecond, Total: 300 * time.Millisecond, Poll: 10 * time.Millisecond}}
	err := cli.syncFlush(context.Background(), "s1")
	var timedOut *FlushTimeoutError
	require.ErrorAs(t, err, &timedOut)
	assert.Contains(t, err.Error(), "did not finish within 300ms")
}

// The caller's context still ends the flush, and its error says so
// rather than naming a limit.
func TestSyncFlush_EndsWithItsCaller(t *testing.T) {
	f := &flushFake{progress: func(n int) string { return progressSession("s1", "staging-beta", 1, uint64(n)) }, release: make(chan struct{})}
	cli := &CLI{Binary: "/bin/mutagen", Exec: f.exec, FlushLimits: FlushLimits{Stall: time.Minute, Total: time.Minute, Poll: 10 * time.Millisecond}}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err := cli.syncFlush(ctx, "s1")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	var stalled *FlushStalledError
	var timedOut *FlushTimeoutError
	assert.False(t, errors.As(err, &stalled) || errors.As(err, &timedOut))
}

// The production limits are the documented ones.
func TestFlushLimits_Defaults(t *testing.T) {
	assert.Equal(t, FlushLimits{Stall: FlushStallTimeout, Total: FlushTotalTimeout, Poll: flushPollInterval}, (&CLI{}).flushLimits())
}

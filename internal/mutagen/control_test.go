package mutagen

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hangingExec answers every mutagen command by waiting until its
// context ends, as a create or resume does whose guest agent never
// answers the handshake.
func hangingExec(ctx context.Context, _ string, _ []string, _ []string) (string, string, int, error) {
	<-ctx.Done()
	return "", "", -1, fmt.Errorf("mutagen killed: %w", ctx.Err())
}

// create, resume, pause and terminate connect to or disconnect from the
// guest's agent, which is not trusted to answer: each ends at the
// host's deadline, and with its caller's context.
func TestSessionControl_EndsAtTheHostsDeadline(t *testing.T) {
	cli := &CLI{Binary: "/bin/mutagen", Exec: hangingExec, ControlTimeout: 100 * time.Millisecond}
	for name, run := range map[string]func(context.Context) error{
		"create": func(ctx context.Context) error {
			_, err := cli.SyncCreate(ctx, "p", "n", "/a", "devm@x:/b", "/c", nil)
			return err
		},
		"resume":    func(ctx context.Context) error { return cli.SyncResume(ctx, "s1") },
		"pause":     func(ctx context.Context) error { return cli.SyncPause(ctx, "s1") },
		"terminate": func(ctx context.Context) error { return cli.SyncTerminate(ctx, "s1") },
	} {
		t.Run(name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() { done <- run(context.Background()) }()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.DeadlineExceeded)
			case <-time.After(5 * time.Second):
				t.Fatal("still waiting after 5s")
			}

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			require.ErrorIs(t, run(ctx), context.Canceled)
		})
	}
}

// The production deadline is the documented one.
func TestSessionControl_DefaultTimeout(t *testing.T) {
	assert.Equal(t, SessionControlTimeout, (&CLI{}).controlTimeout())
}

// A list is an RPC to the host's mutagen daemon; one that never answers
// ends at the list deadline, and with its caller's context, so a caller
// holding a project lock does not hold it for good.
func TestSyncList_EndsAtTheHostsDeadline(t *testing.T) {
	cli := &CLI{Binary: "/bin/mutagen", Exec: hangingExec, ListTimeout: 100 * time.Millisecond}
	start := time.Now()
	_, err := cli.SyncList(context.Background(), "")
	require.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second)

	cli.ListTimeout = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err = cli.FindSession(ctx, "p", "e")
	require.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second)
}

// A progress read is a list: it ends at the list deadline too.
func TestSyncProgress_EndsAtTheHostsDeadline(t *testing.T) {
	cli := &CLI{Binary: "/bin/mutagen", Exec: hangingExec, ListTimeout: 100 * time.Millisecond}
	done := make(chan error, 1)
	go func() { _, err := cli.SyncProgress(context.Background(), "s1"); done <- err }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting after 5s")
	}
}

// Finding the started daemon's pid is bounded as well.
func TestDaemonStart_EndsAtTheHostsDeadline(t *testing.T) {
	shortLockWait(t)
	cli := &CLI{Binary: "/bin/mutagen", DataDir: "/data", Exec: hangingExec, ListTimeout: 100 * time.Millisecond}
	started := func(string, []string, []string) error { return nil }
	done := make(chan error, 1)
	go func() { _, err := cli.DaemonStart(started); done <- err }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(15 * time.Second):
		t.Fatal("still waiting after 15s")
	}
}

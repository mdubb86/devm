package snapshot

import (
	"context"
	"runtime/debug"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/wire"
)

// A guest's capture or restore of an entry that is busy fails at once
// with ErrEntryBusy. A waiter blocked in flock pins an OS thread, so if
// guest requests queued, enough of them would exhaust the daemon's
// threads (the r7mflock repro: 300 waiters under a 200-thread limit is
// a fatal runtime error). Here 300 concurrent guest requests run under
// that limit and all return busy.
func TestNoWait_BusyEntryFailsAtOnceWithoutParkingAThread(t *testing.T) {
	ident := newTestIdentity(t)
	runner := &captureAndRestoreRunner{backupPayload: []byte("x")}
	_, err := Capture(context.Background(), CaptureConfig{
		Ident: ident, ProjectID: "proj", EntryName: "pg-data", Source: wire.SnapshotSourceCLI, HookRunner: runner, Now: stepClock(),
	})
	require.NoError(t, err)
	dir := mustEntryDir(t, ident, "proj", "pg-data")
	unlock, err := Lock(dir)
	require.NoError(t, err)
	defer unlock()

	prev := debug.SetMaxThreads(200)
	defer debug.SetMaxThreads(prev)

	errs := make([]error, 300)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				_, errs[i] = Capture(context.Background(), CaptureConfig{
					Ident: ident, ProjectID: "proj", EntryName: "pg-data", Source: wire.SnapshotSourceCLI,
					HookRunner: runner, NoWait: true,
				})
			} else {
				_, errs[i] = Restore(context.Background(), RestoreConfig{
					Ident: ident, ProjectID: "proj", EntryName: "pg-data",
					HookRunner: runner, Entries: entriesWith("pg-data"), NoWait: true,
				})
			}
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		assert.ErrorIs(t, err, ErrEntryBusy, "request %d", i)
	}
}

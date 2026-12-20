package host

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegistryRefusesSecond(t *testing.T) {
	var r StartStopRegistry
	err := r.beginStart("p1", func() {}, noRecord)
	require.NoError(t, err)

	err = r.beginStart("p1", func() {}, noRecord)
	var running *StartRunningError
	require.True(t, errors.As(err, &running), "second begin must return *StartRunningError, got %v", err)
	assert.Equal(t, "p1", running.Project)
	assert.Equal(t, "a start is already running for p1; `devm status` shows its progress, `devm stop` cancels it", err.Error())

	err = r.beginStart("p2", func() {}, noRecord)
	assert.NoError(t, err, "another project starts independently")
	assert.True(t, r.startActive("p1"))
	assert.True(t, r.startActive("p2"))

	r.endStart("p1")
	assert.False(t, r.startActive("p1"))
	err = r.beginStart("p1", func() {}, noRecord)
	assert.NoError(t, err, "a start may begin again once the previous one ended")
}

func TestRegistryConcurrentBegin(t *testing.T) {
	var r StartStopRegistry
	var wins atomic.Int32
	barrier := make(chan struct{})
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-barrier
			if err := r.beginStart("p1", func() {}, noRecord); err == nil {
				wins.Add(1)
			}
		}()
	}
	close(barrier)
	wg.Wait()
	assert.Equal(t, int32(1), wins.Load())
}

func TestRegistryCancelCancelsAndKeepsTheStart(t *testing.T) {
	var r StartStopRegistry
	ctx, cancel := context.WithCancel(context.Background())
	err := r.beginStart("p1", cancel, noRecord)
	require.NoError(t, err)

	assert.False(t, r.cancelStart("p2"), "cancelling a project with no running start reports false")

	require.True(t, r.cancelStart("p1"))
	select {
	case <-ctx.Done():
	default:
		t.Fatal("cancel did not cancel the start's context")
	}
	assert.True(t, r.startActive("p1"), "a cancelled start stays registered until it ends")

	r.endStart("p1")
	assert.False(t, r.startActive("p1"))
}

func TestRegistryEndWithoutBeginLogs(t *testing.T) {
	logs := captureDaemonErrors(t)
	var r StartStopRegistry
	err := r.beginStart("p2", func() {}, noRecord)
	require.NoError(t, err)

	assert.NotPanics(t, func() { r.endStart("p1") })
	assert.Contains(t, logs.String(), "start: end called for p1 with no running start")

	assert.True(t, r.startActive("p2"), "an unmatched end leaves other starts registered")
	err = r.beginStart("p1", func() {}, noRecord)
	assert.NoError(t, err, "p1 can still begin after an unmatched end")
}

func TestRegistryBeginRejectsNilCancel(t *testing.T) {
	var r StartStopRegistry
	err := r.beginStart("p1", nil, noRecord)
	assert.EqualError(t, err, "start: begin for p1 without a cancel func")
	assert.False(t, r.startActive("p1"))
}

func TestRegistryCancelRacesEnd(t *testing.T) {
	for range 100 {
		var r StartStopRegistry
		ctx, cancelCtx := context.WithCancel(context.Background())
		err := r.beginStart("p1", cancelCtx, noRecord)
		require.NoError(t, err)

		barrier := make(chan struct{})
		var cancelled bool
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-barrier
			cancelled = r.cancelStart("p1")
		}()
		go func() {
			defer wg.Done()
			<-barrier
			r.endStart("p1")
		}()
		close(barrier)
		wg.Wait()

		assert.False(t, r.startActive("p1"))
		assert.Equal(t, cancelled, ctx.Err() != nil, "the context is cancelled exactly when cancel found the start")
		cancelCtx()
	}
}

// noRecord is a begin record step that records nothing.
func noRecord() error { return nil }

// TestRegistryRecordsBeforeRegistering proves begin's record step runs
// before the start is visible in the registry, so anything that sees
// the start running also sees its record.
func TestRegistryRecordsBeforeRegistering(t *testing.T) {
	var r StartStopRegistry
	recorded := false
	err := r.beginStart("p1", func() {}, func() error {
		_, registered := r.running["p1"]
		assert.False(t, registered, "the record comes first")
		recorded = true
		return nil
	})
	require.NoError(t, err)
	assert.True(t, recorded)
	assert.True(t, r.startActive("p1"))
}

// TestRegistryRecordFailureRegistersNothing proves a start whose
// record cannot be written never begins.
func TestRegistryRecordFailureRegistersNothing(t *testing.T) {
	var r StartStopRegistry
	err := r.beginStart("p1", func() {}, func() error { return errors.New("disk full") })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disk full")
	assert.False(t, r.startActive("p1"))
}

// TestRegistryRefusedBeginRecordsNothing proves a second start never
// overwrites the running start's record.
func TestRegistryRefusedBeginRecordsNothing(t *testing.T) {
	var r StartStopRegistry
	err := r.beginStart("p1", func() {}, noRecord)
	require.NoError(t, err)
	err = r.beginStart("p1", func() {}, func() error {
		t.Error("a refused start must not record")
		return nil
	})
	var running *StartRunningError
	require.ErrorAs(t, err, &running)
}

// A purge and a start of one project exclude each other: while a purge
// deletes the directory no start begins and writes its record there,
// and a running start or stop refuses the purge, which then registers
// nothing.
func TestRegistryPurgeAndStartExclude(t *testing.T) {
	var r StartStopRegistry
	require.Nil(t, r.beginPurge([]string{"a", "b"}))
	err := r.beginStart("b", func() {}, func() error {
		t.Error("a start refused during a purge must not record")
		return nil
	})
	var purging *PurgeRunningError
	require.ErrorAs(t, err, &purging)
	assert.Equal(t, "devm purge is deleting the directory of b; retry once it is done", err.Error())

	r.endPurge([]string{"a", "b"})
	require.NoError(t, r.beginStart("b", func() {}, noRecord))
	_, err = r.beginStop("c", func() {})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"b": "a start is running", "c": "a stop is running"}, r.beginPurge([]string{"a", "b", "c"}))
	require.NoError(t, r.beginStart("a", func() {}, noRecord), "a refused purge registers nothing")
}

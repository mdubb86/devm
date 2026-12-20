package host

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectLocks_SameProject_Serializes(t *testing.T) {
	locks := NewProjectLocks()
	var counter int64
	var maxConcurrent int64
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := locks.Lock("proj")
			defer unlock()
			cur := atomic.AddInt64(&counter, 1)
			// Track peak concurrency.
			for {
				m := atomic.LoadInt64(&maxConcurrent)
				if cur <= m || atomic.CompareAndSwapInt64(&maxConcurrent, m, cur) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			atomic.AddInt64(&counter, -1)
		}()
	}
	wg.Wait()
	assert.Equal(t, int64(1), maxConcurrent, "same-project locks must serialize")
}

func TestProjectLocks_DifferentProjects_DontBlock(t *testing.T) {
	locks := NewProjectLocks()
	unlockA := locks.Lock("A")
	defer unlockA()
	done := make(chan struct{})
	go func() {
		unlockB := locks.Lock("B")
		defer unlockB()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		require.Fail(t, "B should not block on A")
	}
}

// A guest request takes the lock only when no one waits for it: after a
// holder releases it, a waiting user goes next, even if the guest
// polls in the moment before the woken waiter runs.
func TestProjectLocks_TryLockForGuestYieldsToAWaiter(t *testing.T) {
	locks := NewProjectLocks()
	e := locks.entry("p")
	e.waiting.Add(1) // a Lock caller between announcing itself and taking the mutex
	_, ok := locks.TryLockForGuest("p")
	assert.False(t, ok, "a waiter goes first")
	e.waiting.Add(-1)

	unlock, ok := locks.TryLockForGuest("p")
	require.True(t, ok, "with no waiter the lock is taken")
	_, ok = locks.TryLockForGuest("p")
	assert.False(t, ok, "a held lock is not taken")
	unlock()
}

// A daemon stopping is not held up behind a long holder: LockBackground
// gives up once its context ends, and the lock it was waiting for is
// free again as soon as the holder lets go.
func TestProjectLocks_LockBackgroundGivesUpWhenItsContextEnds(t *testing.T) {
	locks := NewProjectLocks()
	release := locks.Lock("p")
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		unlock, err := locks.LockBackground(ctx, "p", "background work")
		if unlock != nil {
			unlock()
		}
		errc <- err
	}()
	require.Eventually(t, func() bool { return locks.entry("p").waiting.Load() > 0 },
		5*time.Second, time.Millisecond, "LockBackground never started waiting")

	cancel()
	select {
	case err := <-errc:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("LockBackground kept waiting after its context ended")
	}

	release()
	require.Eventually(t, func() bool {
		unlock, ok := locks.TryLock("p")
		if ok {
			unlock()
		}
		return ok
	}, 5*time.Second, time.Millisecond, "the abandoned wait kept the lock")
}

// A user waiting on a project is told what holds it: the daemon's own
// work by its description, a guest refresh as such, and anything else
// as another command.
func TestProjectLocks_BusyTextNamesTheHolder(t *testing.T) {
	locks := NewProjectLocks()
	assert.Equal(t, "p is busy: another devm command on p is running", locks.BusyText("p"))

	unlock, err := locks.LockBackground(context.Background(), "p", "the daemon is doing something")
	require.NoError(t, err)
	assert.Equal(t, "p is busy: the daemon is doing something", locks.BusyText("p"))
	unlock()

	unlock, ok := locks.TryLockForGuest("p")
	require.True(t, ok)
	assert.Equal(t, "p is busy: "+guestRefreshHolder, locks.BusyText("p"))
	unlock()

	unlock = locks.Lock("p")
	assert.Equal(t, "p is busy: another devm command on p is running", locks.BusyText("p"))
	unlock()
}

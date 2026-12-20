package host

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEgressPassthroughStore_PutGetRoundTrip(t *testing.T) {
	s := newEgressPassthroughStore()
	deadline := time.Now().Add(30 * time.Second)
	s.put("p1", deadline)

	entry, ok := s.get("p1")
	require.True(t, ok, "get after put must return the entry")
	assert.Equal(t, deadline, entry.expiresAt)
	assert.Nil(t, entry.restore, "put alone must not install a timer")
}

func TestEgressPassthroughStore_GetMissing_ReturnsFalse(t *testing.T) {
	s := newEgressPassthroughStore()
	_, ok := s.get("nope")
	assert.False(t, ok)
}

func TestEgressPassthroughStore_SetTimer_ReplacesPrevious(t *testing.T) {
	s := newEgressPassthroughStore()
	s.put("p1", time.Now().Add(time.Hour))

	var firedFirst atomic.Int32
	t1 := time.AfterFunc(10*time.Millisecond, func() { firedFirst.Add(1) })
	s.setTimer("p1", t1)

	// Replace before it can fire; the first timer must not fire after
	// the second is installed.
	var firedSecond atomic.Int32
	t2 := time.AfterFunc(50*time.Millisecond, func() { firedSecond.Add(1) })
	s.setTimer("p1", t2)

	time.Sleep(100 * time.Millisecond)
	assert.EqualValues(t, 0, firedFirst.Load(), "replaced timer must be stopped, not fire")
	assert.EqualValues(t, 1, firedSecond.Load(), "replacement timer must fire")
}

func TestEgressPassthroughStore_StopTimer_Cancels(t *testing.T) {
	s := newEgressPassthroughStore()
	s.put("p1", time.Now().Add(time.Hour))

	var fired atomic.Int32
	t1 := time.AfterFunc(50*time.Millisecond, func() { fired.Add(1) })
	s.setTimer("p1", t1)

	s.stopTimer("p1")
	time.Sleep(100 * time.Millisecond)
	assert.EqualValues(t, 0, fired.Load(), "stopTimer must cancel the pending fire")

	entry, ok := s.get("p1")
	require.True(t, ok, "stopTimer must not delete the entry")
	assert.Nil(t, entry.restore, "stopTimer must clear the timer field")
}

func TestEgressPassthroughStore_Del_StopsTimerAndRemovesEntry(t *testing.T) {
	s := newEgressPassthroughStore()
	s.put("p1", time.Now().Add(time.Hour))

	var fired atomic.Int32
	t1 := time.AfterFunc(50*time.Millisecond, func() { fired.Add(1) })
	s.setTimer("p1", t1)

	s.del("p1")

	_, ok := s.get("p1")
	assert.False(t, ok, "del must remove the entry")

	time.Sleep(100 * time.Millisecond)
	assert.EqualValues(t, 0, fired.Load(), "del must also cancel the pending timer")
}

// newFakeSoftnet stands up a temporary unix socket that captures the
// last setPolicy JSON message sent to it. Returned sockPath is
// registered with SetSoftnetControlSockForTest so stopVM finds it.
// cleanup closes the listener and clears state.
func newFakeSoftnet(t *testing.T, projectID string) (sockPath string, last func() string, cleanup func()) {
	t.Helper()
	// os.MkdirTemp("/tmp", ...) rather than t.TempDir(): t.TempDir()
	// embeds the (long) test name in the path, which overflows unix
	// sun_path's ~104-byte limit on macOS and fails the Listen below.
	dir, err := os.MkdirTemp("/tmp", "softnet-fake-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	sockPath = filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", sockPath)
	require.NoError(t, err)

	var mu sync.Mutex
	var lastMsg string
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			buf, _ := io.ReadAll(conn)
			mu.Lock()
			lastMsg = string(buf)
			mu.Unlock()
			conn.Close()
		}
	}()
	SetSoftnetControlSockForTest(projectID, sockPath)
	last = func() string {
		mu.Lock()
		defer mu.Unlock()
		return lastMsg
	}
	cleanup = func() {
		_ = ln.Close()
		softnetState.del(projectID)
	}
	return
}

func TestVMStop_ClearsPassthroughState(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sup := supervisor.New()
	tr := tart.New()
	tr.Path = useFakeExec(t, fakeExecSpec{Stdout: map[string]string{"list": "[]\n"}})

	ops := newVMTestOps(t, sup, tr)

	const name = "stop-clears-passthrough"
	ironProxyState.put(name, projectInfo{HTTPPort: 1, HTTPSPort: 2, DNSPort: 3})
	t.Cleanup(func() {
		ironProxyState.del(name)
		egressPassthroughState.del(name)
	})
	_, _, cleanupSock := newFakeSoftnet(t, name)
	defer cleanupSock()

	ctx := t.Context()

	// Open a long window so the timer would otherwise still be armed.
	openPassthroughWindow(name, 3600)
	require.NotNil(t, mustEntry(t, egressPassthroughState, name).restore, "test setup: timer armed")

	// The stop must clear the passthrough state (state + timer), even
	// though iron-proxy for this test project isn't actually running —
	// stopVMLocked's defer runs regardless of stop errors.
	require.NoError(t, ops.stopVM(ctx, name, false))

	_, ok := egressPassthroughState.get(name)
	assert.False(t, ok, "the stop must clear egressPassthroughState so no timer fires against a dead softnet")
}

// mustEntry returns egressPassthroughState's entry for name or fails
// the test — small helper that keeps the assertion above compact.
func mustEntry(t *testing.T, s *egressPassthroughStore, name string) egressPassthroughEntry {
	t.Helper()
	e, ok := s.get(name)
	require.True(t, ok, "expected an egressPassthroughState entry for %s", name)
	return e
}

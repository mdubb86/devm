package host

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// One project holds at most hairpinPeerMaxConns connections into its
// peers at once, so a hostile guest that declares a peer can use only
// that share of the peer's guest-origin cap; other projects, and the
// peer's own guest, keep the rest.
func TestDialPeer_CapsAProjectsConnectionsIntoItsPeers(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() })
		}
	}()

	var held []net.Conn
	for i := 0; i < hairpinPeerMaxConns; i++ {
		c, err := dialPeer("hostile", ln.Addr().String(), time.Second)
		require.NoError(t, err, "connection %d", i)
		held = append(held, c)
	}
	_, err = dialPeer("hostile", ln.Addr().String(), time.Second)
	assert.True(t, errors.Is(err, errPeerConnsFull), "past the cap: %v", err)

	other, err := dialPeer("other", ln.Addr().String(), time.Second)
	require.NoError(t, err, "another project is not limited by this one")
	_ = other.Close()

	require.NoError(t, held[0].Close())
	again, err := dialPeer("hostile", ln.Addr().String(), time.Second)
	require.NoError(t, err, "closing a connection frees its place")
	_ = again.Close()
	for _, c := range held[1:] {
		_ = c.Close()
	}
}

// fakeIdleTimer is a splice idle timer the test fires by hand.
type fakeIdleTimer struct {
	resets chan time.Duration
	fire   func()
}

func (f *fakeIdleTimer) Reset(d time.Duration) bool { f.resets <- d; return true }
func (f *fakeIdleTimer) Stop() bool                 { return true }

// A splice resets its idle timer on every read that moves bytes, in
// either direction, and when the timer fires it closes both sides and
// reports the idle close.
func TestSpliceConns_ClosesAfterIdle(t *testing.T) {
	timer := &fakeIdleTimer{resets: make(chan time.Duration, 16)}
	armed := make(chan time.Duration, 1)
	prev := spliceAfterFunc
	spliceAfterFunc = func(d time.Duration, f func()) idleTimer {
		timer.fire = f
		armed <- d
		return timer
	}
	t.Cleanup(func() { spliceAfterFunc = prev })

	a1, a2 := net.Pipe()
	b1, b2 := net.Pipe()
	idled := make(chan struct{})
	done := make(chan struct{})
	go func() { spliceConns(a2, b1, time.Minute, func() { close(idled) }); close(done) }()
	assert.Equal(t, time.Minute, recvWithin(t, armed))

	// A byte each way resets the timer, each read once.
	go func() { _, _ = b2.Read(make([]byte, 4)) }()
	_, err := a1.Write([]byte("ping"))
	require.NoError(t, err)
	assert.Equal(t, time.Minute, recvWithin(t, timer.resets))
	go func() { _, _ = a1.Read(make([]byte, 4)) }()
	_, err = b2.Write([]byte("pong"))
	require.NoError(t, err)
	assert.Equal(t, time.Minute, recvWithin(t, timer.resets))

	timer.fire()
	for _, ch := range []chan struct{}{idled, done} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("the idle splice did not close")
		}
	}
	_, err = a1.Write([]byte("x"))
	assert.Error(t, err, "the client side is closed")
	_, err = b2.Write([]byte("x"))
	assert.Error(t, err, "the peer side is closed")
}

// recvWithin receives from ch, failing t if nothing comes within 5 s.
func recvWithin[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("nothing received")
		var zero T
		return zero
	}
}

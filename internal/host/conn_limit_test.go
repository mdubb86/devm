package host

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// accepted serves ln, sending each accepted connection to the returned
// channel.
func accepted(t *testing.T, ln net.Listener) <-chan net.Conn {
	t.Helper()
	ch := make(chan net.Conn, 16)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			ch <- c
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return ch
}

func dial(t *testing.T, ln net.Listener) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// Listeners sharing a limit accept at most that many connections
// between them; the next waits until one closes.
func TestLimitListeners_CapConnectionsAcrossListeners(t *testing.T) {
	sem := make(chan struct{}, 2)
	a, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	b, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	la, lb := limitListener(a, sem), limitListener(b, sem)
	acceptedA, acceptedB := accepted(t, la), accepted(t, lb)

	dial(t, la)
	first := <-acceptedA
	dial(t, lb)
	<-acceptedB
	dial(t, la)
	select {
	case <-acceptedA:
		t.Fatal("a third connection was accepted past the limit")
	case <-time.After(300 * time.Millisecond):
	}
	require.NoError(t, first.Close())
	select {
	case <-acceptedA:
	case <-time.After(5 * time.Second):
		t.Fatal("closing a connection did not free a place")
	}
}

// signalListener reports each connection its Accept returns.
type signalListener struct {
	net.Listener
	accepted chan struct{}
}

func (l signalListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.accepted <- struct{}{}
	}
	return c, err
}

// Closing a listener whose Accept holds a connection while it waits for
// a place ends that Accept.
func TestLimitListeners_CloseEndsAWaitingAccept(t *testing.T) {
	sem := make(chan struct{}, 1)
	sem <- struct{}{}
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	inner := signalListener{Listener: raw, accepted: make(chan struct{}, 1)}
	ln := limitListener(inner, sem)
	done := make(chan error, 1)
	go func() { _, err := ln.Accept(); done <- err }()
	dial(t, ln)
	// The connection is taken from the backlog: Accept now waits for a
	// place, past the point where closing the listener could reach it.
	recvWithin(t, inner.accepted)
	require.NoError(t, ln.Close())
	select {
	case err := <-done:
		assert.ErrorIs(t, err, net.ErrClosed)
	case <-time.After(5 * time.Second):
		t.Fatal("Accept still waits after Close")
	}
}

// The limited connection still half-closes: the hairpin's splice
// relies on CloseWrite to pass EOF on.
func TestLimitListeners_ConnHalfCloses(t *testing.T) {
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ln := limitListener(raw, make(chan struct{}, 1))
	ch := accepted(t, ln)
	client := dial(t, ln)
	server := <-ch
	hc, ok := server.(interface{ CloseWrite() error })
	require.True(t, ok, "the limited conn offers CloseWrite")
	require.NoError(t, hc.CloseWrite())
	require.NoError(t, client.SetReadDeadline(time.Now().Add(5*time.Second)))
	n, err := client.Read(make([]byte, 1))
	assert.Equal(t, 0, n)
	assert.ErrorIs(t, err, io.EOF, "the client sees the half-close")
}

// acceptedConns opens try connections to ln and reports how many the
// server accepts, holding each open; a connection past a cap waits
// unaccepted.
func acceptedConns(t *testing.T, ln net.Listener, try int) int {
	t.Helper()
	ch := accepted(t, ln)
	for i := 0; i < try; i++ {
		dial(t, ln)
	}
	n := 0
	for {
		select {
		case c := <-ch:
			t.Cleanup(func() { _ = c.Close() })
			n++
		case <-time.After(500 * time.Millisecond):
			return n
		}
	}
}

// The guest API's listener holds at most guestAPIMaxConns connections.
func TestListenGuestAPI_IsCapped(t *testing.T) {
	ln, _, err := listenGuestAPI()
	require.NoError(t, err)
	assert.Equal(t, guestAPIMaxConns, acceptedConns(t, ln, guestAPIMaxConns+5))
}

// A project's guest-origin listeners, HTTP and HTTPS, hold at most
// guestOriginMaxConns connections between them.
func TestListenGuestOrigin_IsCapped(t *testing.T) {
	httpLn, httpsLn, err := listenGuestOrigin()
	require.NoError(t, err)
	ch := accepted(t, httpLn)
	for i := 0; i < guestOriginMaxConns-1; i++ {
		dial(t, httpLn)
		c := <-ch
		t.Cleanup(func() { _ = c.Close() })
	}
	assert.Equal(t, 1, acceptedConns(t, httpsLn, 3), "the HTTPS listener has the one place left")
}

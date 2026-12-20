package host

import (
	"errors"
	"net"
	"sync"
)

// guestAPIMaxConns caps a project's open guest-API connections. Every
// guest-API request is small and short, and the two that do guest-
// controlled work (a bundle refresh, a snapshot) answer 409 rather than
// wait, so devm never needs more than a few at once; past the cap a
// connection waits in the backlog instead of costing the daemon a file
// descriptor and goroutines.
const guestAPIMaxConns = 32

// guestOriginMaxConns caps a project's open guest-origin connections,
// HTTP and HTTPS together. The listener proxies the guest's `.test`
// traffic to its own services, including long-lived streams (websocket,
// server-sent events, a dev server's reload channel), so the cap is
// generous; it exists so one guest cannot use up the daemon's file
// descriptors, which every project's listeners and the CLI's socket
// share.
const guestOriginMaxConns = 512

// limitListener returns l handing out a connection only while sem has
// room, sharing sem with every listener given the same one: past the
// cap, Accept holds the one connection it took until another closes,
// and the rest wait in the kernel's backlog. A listener takes its place
// in sem only once it has a connection, so an idle listener never holds
// a place another listener sharing sem needs. Closing the returned
// listener ends a waiting Accept.
func limitListener(l net.Listener, sem chan struct{}) net.Listener {
	return &limitedListener{Listener: l, sem: sem, done: make(chan struct{})}
}

type limitedListener struct {
	net.Listener
	sem       chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

func (l *limitedListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	select {
	case <-l.done:
		_ = c.Close()
		return nil, net.ErrClosed
	case l.sem <- struct{}{}:
	}
	return &limitedConn{Conn: c, sem: l.sem}, nil
}

func (l *limitedListener) Close() error {
	err := l.Listener.Close()
	l.closeOnce.Do(func() { close(l.done) })
	return err
}

// limitedConn frees its place when closed. It passes CloseWrite and
// CloseRead on, which the hairpin's splice uses to forward an EOF.
type limitedConn struct {
	net.Conn
	sem       chan struct{}
	closeOnce sync.Once
}

func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.closeOnce.Do(func() { <-c.sem })
	return err
}

// errNoHalfClose is a half-close asked of a connection that has none.
var errNoHalfClose = errors.New("connection does not support half-close")

func (c *limitedConn) CloseWrite() error {
	if hc, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return hc.CloseWrite()
	}
	return errNoHalfClose
}

func (c *limitedConn) CloseRead() error {
	if hc, ok := c.Conn.(interface{ CloseRead() error }); ok {
		return hc.CloseRead()
	}
	return errNoHalfClose
}

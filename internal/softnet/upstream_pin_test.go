package softnet

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/containers/gvisor-tap-vsock/pkg/tap"
	"github.com/containers/gvisor-tap-vsock/pkg/types"
)

// readSignalConn reports a Read call on entered before it blocks, so the
// test knows Accept has passed its ctx check and is parked inside Read.
// The send never blocks: a Read the test is not waiting for must still
// reach the conn.
type readSignalConn struct {
	net.Conn
	entered chan struct{}
}

func (c *readSignalConn) Read(b []byte) (int, error) {
	select {
	case c.entered <- struct{}{}:
	default:
	}
	return c.Conn.Read(b)
}

// TestUpstreamSwitchAcceptBlocksPastCancel pins the gvisor-tap-vsock
// behaviour acceptUntilShutdown works around: pkg/tap/switch.go's
// rxNonStream checks ctx.Done() only between reads, so once Accept is
// blocked in conn.Read on a quiet conn, cancelling ctx does not return it;
// only closing the conn does. No upstream issue tracks this. If this test
// fails because Accept now returns on cancel, upstream fixed it and
// acceptUntilShutdown's conn close can be reconsidered.
func TestUpstreamSwitchAcceptBlocksPastCancel(t *testing.T) {
	guest, host := net.Pipe()
	defer guest.Close()
	conn := &readSignalConn{Conn: host, entered: make(chan struct{}, 1)}

	sw := tap.NewSwitch(false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sw.Accept(ctx, conn, types.VfkitProtocol) }()

	select {
	case <-conn.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Accept never called conn.Read")
	}
	cancel()

	select {
	case err := <-done:
		t.Fatalf("Accept returned within 300ms of ctx cancel (err=%v): upstream now honours ctx while blocked in Read", err)
	case <-time.After(300 * time.Millisecond):
	}

	if err := host.Close(); err != nil {
		t.Fatalf("close conn: %v", err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("Accept after conn close: got %v, want an error wrapping io.ErrClosedPipe", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Accept did not return after its conn was closed")
	}
}

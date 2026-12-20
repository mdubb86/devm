package host

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The guest-origin listener proxies the guest's own long-lived streams,
// so only a request header the guest never finishes and an idle
// keep-alive connection are cut off.
func TestGuestOriginServer_BoundsHeadersAndIdleNotStreams(t *testing.T) {
	prev := guestOriginTimeouts
	guestOriginTimeouts = guestOriginLimits{readHeader: 300 * time.Millisecond, idle: 300 * time.Millisecond}
	t.Cleanup(func() { guestOriginTimeouts = prev })
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A stream that outlives both limits.
		for i := 0; i < 4; i++ {
			_, _ = io.WriteString(w, "tick\n")
			w.(http.Flusher).Flush()
			time.Sleep(300 * time.Millisecond)
		}
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := newGuestOriginServer(context.Background(), h, nil)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	addr := ln.Addr().String()

	t.Run("slow header", func(t *testing.T) {
		conn, err := net.Dial("tcp", addr)
		require.NoError(t, err)
		defer conn.Close()
		_, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: web.p.test\r\n"))
		require.NoError(t, err)
		assert.True(t, closedWithin(t, conn, 5*time.Second))
	})
	t.Run("stream then idle", func(t *testing.T) {
		conn, err := net.Dial("tcp", addr)
		require.NoError(t, err)
		defer conn.Close()
		_, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: web.p.test\r\n\r\n"))
		require.NoError(t, err)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, strings.Repeat("tick\n", 4), string(body), "a stream longer than every limit is whole")
		assert.True(t, closedWithin(t, conn, 5*time.Second), "the idle connection is closed")
	})
}

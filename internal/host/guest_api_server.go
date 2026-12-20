package host

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
)

// guestAPITimeouts bound how long a guest client can hold a guest-API
// connection by itself: read is for the whole request, headers and
// body; write is for the response, from its first byte; idle is for a
// kept-alive connection between requests. None bounds a handler's own
// work (a snapshot the guest asked for runs as long as its timeouts
// allow); each handler bounds its waits on the guest itself.
type guestAPITimeouts struct{ read, write, idle time.Duration }

// guestAPIDefaultTimeouts fit every guest-API request: each body is a
// small JSON document, and the largest response, a recipe asset, is
// local bytes over the VM's virtual network.
var guestAPIDefaultTimeouts = guestAPITimeouts{read: 30 * time.Second, write: time.Minute, idle: 2 * time.Minute}

// newGuestAPIServer is the guest API's http.Server, serving h under t.
// Each request's context is derived from base, which carries the
// project the listener serves.
func newGuestAPIServer(base context.Context, h http.Handler, t guestAPITimeouts) *http.Server {
	return &http.Server{
		BaseContext: func(net.Listener) context.Context { return base },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			dw := &deadlineWriter{ResponseWriter: w, ctx: r.Context(), timeout: t.write}
			h.ServeHTTP(dw, r)
			// The server sends what the handler left buffered after it
			// returns, so that is bounded too.
			dw.start()
		}),
		ReadHeaderTimeout: t.read,
		ReadTimeout:       t.read,
		IdleTimeout:       t.idle,
	}
}

// deadlineWriter sets the connection's write deadline when the response
// starts. http.Server's WriteTimeout would instead start when the
// request is read, and cut off a handler that works for longer.
type deadlineWriter struct {
	http.ResponseWriter
	// ctx is the request's, for the log.
	ctx     context.Context
	timeout time.Duration
	started bool
}

func (d *deadlineWriter) start() {
	if d.started {
		return
	}
	d.started = true
	if err := http.NewResponseController(d.ResponseWriter).SetWriteDeadline(time.Now().Add(d.timeout)); err != nil {
		daemonlog.Errorf(d.ctx, "host: guest-api: set write deadline (continuing without one): %v", err)
	}
}

func (d *deadlineWriter) WriteHeader(code int) {
	d.start()
	d.ResponseWriter.WriteHeader(code)
}

func (d *deadlineWriter) Write(p []byte) (int, error) {
	d.start()
	return d.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the server's writer.
func (d *deadlineWriter) Unwrap() http.ResponseWriter { return d.ResponseWriter }

// guestOriginLimits bound what a guest client can hold open on the
// guest-origin listener (its `.test` traffic to its own services) by
// itself: a request header it never finishes, and an idle kept-alive
// connection. Nothing bounds a request once its header is read, because
// the listener proxies the guest's own long-lived streams.
type guestOriginLimits struct{ readHeader, idle time.Duration }

// guestOriginTimeouts are the guest-origin listener's limits; a var so
// a test can shorten them.
var guestOriginTimeouts = guestOriginLimits{readHeader: 30 * time.Second, idle: 2 * time.Minute}

// newGuestOriginServer is the guest-origin listener's http.Server,
// serving h, with tlsCfg for its HTTPS side (nil for HTTP). Each
// request's context is derived from base, which carries the project
// the listener serves.
func newGuestOriginServer(base context.Context, h http.Handler, tlsCfg *tls.Config) *http.Server {
	return &http.Server{
		BaseContext:       func(net.Listener) context.Context { return base },
		Handler:           h,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: guestOriginTimeouts.readHeader,
		IdleTimeout:       guestOriginTimeouts.idle,
	}
}

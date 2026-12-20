// Package daemontest serves a test daemon: the operator's server on the
// host a test serves from its own state, joined as the daemon joins
// them.
package daemontest

import (
	"github.com/mdubb86/devm/internal/daemon"
	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/operator"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/wire"
)

// New returns an operator server on ident's socket, reporting build,
// that reaches a host answering from ident's state, cache and routes
// (host.ServeTestHost), and that host's StopOpsForTest. The
// server's view holds the host's full state once New returns. The test
// serves it with Listen and ServeForTest. A host that cannot be served
// fails t, and the server reaches no host.
func New(t operator.TestingT, ident identity.Config, build wire.Build, cache *host.StateCache, routes *route.Routes) (*operator.Server, *host.StopOpsForTest) {
	t.Helper()
	srv := operator.NewServer(ident.SocketPath(), build, nil)
	hc, ops := host.ServeTestHost(t, ident, cache, routes)
	if hc == nil {
		return srv, ops
	}
	srv.UseHostForTest(t, ident, hc, daemon.StateWatchdogInterval)
	return srv, ops
}

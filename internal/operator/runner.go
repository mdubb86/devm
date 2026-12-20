// Package operator is the devm daemon's operator half: the HTTP API
// the CLI and the menu app call, the browser proxy, DNS, the address
// book and the view of the host. It reaches the host only through the
// host API client it is built on.
package operator

import (
	"context"
	"fmt"
	"time"

	"github.com/mdubb86/devm/internal/devmca"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/wire"
)

// helperReadinessTimeout is the max time waitForHelperReady blocks
// before proceeding. The browser listeners' rebind retries cover slow
// helpers past this window.
const helperReadinessTimeout = 2 * time.Second

// Actor is one of the operator's long-running goroutines: Run runs
// until it is done or Interrupt is called, and Interrupt makes Run
// return.
type Actor struct {
	Run       func() error
	Interrupt func(error)
}

// Operator is the daemon's operator half: the HTTP API, the browser
// proxy, DNS, the address book and the view of the host. It reaches the
// host only through the host API client it is built on. The daemon
// adopts (Adopt), syncs (Sync) and then runs its actors (Actors).
type Operator struct {
	cfg           identity.Config
	host          hostv1.HostServiceClient
	checkInterval time.Duration
	book          *addressBook
	view          *operatorView
	browser       *operatorProxy
	server        *Server
	listenerCheck *operatorListenerCheck
}

// New builds the operator half of the daemon for identity cfg
// and build build, on host, the host API. Its listener check runs every
// checkInterval.
func New(cfg identity.Config, build wire.Build, host hostv1.HostServiceClient, checkInterval time.Duration) (*Operator, error) {
	// The browser CA generates its root on first launch, persists,
	// reloads later.
	browserCA, err := devmca.LoadOrGenerateBrowser(cfg)
	if err != nil {
		return nil, fmt.Errorf("browser ca: %w", err)
	}

	// The operator's address book: which pool address each project
	// holds. A book that cannot be read stops the daemon: guessing at
	// it could hand one address to two projects.
	book, err := loadAddressBook(cfg)
	if err != nil {
		return nil, fmt.Errorf("address book: %w", err)
	}

	// The operator's view of the host, filled once the host has adopted
	// (Adopt), and the operator's browser proxy, which serves the
	// view's routes on each running project's :80 and :443. The proxy
	// binds through its own client of this identity's helper.
	view := newOperatorView(cfg.TLD)
	browser := newBrowserProxy(cfg, browserCA, view.routes)

	// HTTP API server (Ship 1): every CLI route, /routes among them.
	server := NewServer(cfg.SocketPath(), build, browser)
	server.hostClient = host
	return &Operator{
		cfg: cfg, host: host, checkInterval: checkInterval,
		book: book, view: view, browser: browser, server: server,
	}, nil
}

// Adopt has the host take in what the previous daemon left running,
// with the operator's addresses. It runs before serve on purpose,
// address moves included (a bounded listener rebind and ssh verify
// each): a request served earlier would see a project without its
// address.
//
// A book holding addresses means projects the previous daemon ran,
// whose browser listeners the adopt and the view's first sync bind
// through the helper: wait briefly for its socket, as the daemon can
// win the race with the helper both install scripts bootstrap.
func (o *Operator) Adopt(ctx context.Context) error {
	if len(o.book.all()) > 0 {
		waitForHelperReady(ctx, o.cfg.HelperSocketPath, helperReadinessTimeout)
	}
	return operatorAdopt(ctx, o.host, o.book, o.browser)
}

// Sync runs the operator's view of the host on ctx, the daemon's
// lifetime, and returns once the view holds the host's full state.
// Nothing is served until then. Its first sync binds every running
// project's browser listeners. stop ends the view.
func (o *Operator) Sync(ctx context.Context) (stop func(), err error) {
	o.server.view = o.view
	o.server.addresses = newAddressKeeper(o.book, o.view, listenerHooks{
		bind:  func(project, ip string) <-chan struct{} { return o.browser.keepBound(ctx, project, ip) },
		close: o.browser.close,
	})
	o.server.sshConfig = newOperatorSSHConfig(o.cfg, o.view)
	openPops(ctx, o.host, o.view)
	stopView, err := runOperatorView(ctx, o.host, o.server.addresses)
	if err != nil {
		return nil, fmt.Errorf("operator view: %w", err)
	}

	// The operator's check of its browser listeners. Its first pass runs
	// before serve and judges the listeners the first sync has bound by
	// then; a project whose first bind is still under way has no verdict
	// until a later pass, and status reads the host's alone for it.
	o.listenerCheck = newOperatorListenerCheck(o.view, o.browser, o.server.addresses, o.cfg.TLD, o.checkInterval)
	o.server.listeners = o.listenerCheck
	o.listenerCheck.runOnce(ctx)
	return stopView, nil
}

// Actors are the operator's goroutines: the HTTP API server, the DNS
// server and the browser-listener check. Each stops when ctx, the
// daemon's lifetime, ends or it is interrupted. Sync must have run.
func (o *Operator) Actors(ctx context.Context) []Actor {
	// HTTP API server actor (Ship 1).
	serverCtx, cancelServer := context.WithCancel(ctx)
	// DNS server actor (Ship 2).
	dnsCtx, cancelDNS := context.WithCancel(ctx)
	resolver := newDaemonDNSServer(o.cfg, o.book, o.view)
	// The operator's browser-listener check, every check interval.
	checkCtx, cancelCheck := context.WithCancel(ctx)
	return []Actor{
		{
			Run:       func() error { return o.server.listenAndServe(serverCtx) },
			Interrupt: func(error) { cancelServer() },
		},
		{
			Run:       func() error { return resolver.serve(dnsCtx) },
			Interrupt: func(error) { cancelDNS() },
		},
		{
			Run: func() error {
				o.listenerCheck.run(checkCtx)
				return nil
			},
			Interrupt: func(error) { cancelCheck() },
		},
	}
}

// StopAll closes every project's browser listeners, so a graceful
// daemon exit doesn't leak bound ports.
func (o *Operator) StopAll() {
	o.browser.stopAll()
}

// newDaemonDNSServer is the daemon's DNS server: a project's address
// from the operator's address book, a hostname's owner from the
// operator's view.
func newDaemonDNSServer(cfg identity.Config, book *addressBook, view *operatorView) *dnsServer {
	return newDNSServer(cfg, book.lookup, view.routes().FindOwningProject)
}

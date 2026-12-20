package operator

import (
	"context"
	"time"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
)

// UseHostForTest has s reach host, and s's view holds host's full state
// by the time it returns. When NewServer was given no browser proxy, s
// gets one with no binder (a test host runs no start, so nothing
// binds), and s's listener check, on checkInterval, has run no pass.
func (s *Server) UseHostForTest(t TestingT, ident identity.Config, host hostv1.HostServiceClient, checkInterval time.Duration) {
	t.Helper()
	s.hostClient = host
	view := newOperatorView(ident.TLD)
	s.sshConfig = newOperatorSSHConfig(ident, view)
	ctx, cancel := context.WithCancel(context.Background())
	viewDone := make(chan struct{})
	go func() {
		defer close(viewDone)
		view.run(ctx, host)
	}()
	t.Cleanup(func() {
		cancel()
		<-viewDone
	})
	syncCtx, syncCancel := context.WithTimeout(ctx, testViewSyncWait)
	defer syncCancel()
	if err := view.waitSynced(syncCtx); err != nil {
		t.Errorf("operator test host: the operator view did not sync: %v", err)
	}
	s.view = view
	if s.proxy == nil {
		s.proxy = newOperatorProxy(nil, nil, view.routes)
	}
	s.listeners = newOperatorListenerCheck(view, s.proxy, s.addresses, ident.TLD, checkInterval)
}

// testViewSyncWait bounds how long UseHostForTest waits for its
// operator view to sync with its in-process host.
const testViewSyncWait = 10 * time.Second

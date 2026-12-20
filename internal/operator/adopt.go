package operator

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// operatorAdopt has the host take in what the previous daemon left
// running, with the addresses book holds, then gives each adopted,
// running project the host found no address for a new one, with its
// browser listeners bound there. Nothing is closed first: such a
// project frees no address, and the operator has bound nothing yet. A
// project that cannot get one is logged and stays unaddressed. An
// address the book holds for a project the host does not report bound
// is released once the view first syncs (runOperatorView), and that
// sync binds the browser listeners of every running project.
func operatorAdopt(ctx context.Context, host hostv1.HostServiceClient, book *addressBook, proxy *operatorProxy) error {
	resp, err := host.AdoptProjects(ctx, &hostv1.AdoptProjectsRequest{Addresses: book.all()})
	if err != nil {
		return fmt.Errorf("adopt projects: %w", err)
	}
	for _, project := range resp.GetUnaddressed() {
		pctx := daemonlog.WithProject(ctx, project)
		ip, err := book.allocate(project)
		if err != nil {
			daemonlog.Errorf(pctx, "adopt: %s: allocate an address: %v; it stays unaddressed", project, err)
			continue
		}
		if _, err := host.SetProjectAddress(pctx, &hostv1.SetProjectAddressRequest{Project: project, ProjectIp: ip}); err != nil {
			daemonlog.Errorf(pctx, "adopt: %s: move it to %s: %v; it stays unaddressed", project, ip, err)
			continue
		}
		daemonlog.Infof(pctx, "adopt: %s: given the address %s", project, ip)
		proxy.bindNow("adopt", project, ip)
	}
	return nil
}

// runOperatorView keeps keeper's view from host until stop is called.
// It returns once the view first holds the host's full state and the
// keeper has applied its rule to every project, so no request or DNS
// answer reads an empty view.
func runOperatorView(ctx context.Context, host hostv1.HostServiceClient, keeper *addressKeeper) (stop func(), err error) {
	viewCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		keeper.view.run(viewCtx, host)
	}()
	stop = func() {
		cancel()
		<-done
	}
	if err := keeper.view.waitSynced(ctx); err != nil {
		stop()
		return nil, err
	}
	return stop, nil
}

// waitForHelperReady blocks until a UDS dial to socketPath succeeds
// or timeout elapses. Best-effort; a timeout is not fatal — the
// browser listeners' rebind retries cover a late-arriving helper.
func waitForHelperReady(ctx context.Context, socketPath string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return
		}
		c, err := net.DialTimeout("unix", socketPath, 200*time.Millisecond)
		if err == nil {
			c.Close()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

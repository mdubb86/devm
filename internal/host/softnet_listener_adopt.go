package host

import (
	"context"
	"fmt"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/sandbox/tart"
)

// bindSoftnetListenersForAdopt re-binds a project's guest-API HTTP
// listener after a daemon restart and pushes softnet's forward-target
// map to point at the new local port. On daemon restart, the softnet
// child processes survive alongside their VMs but retain their last
// setPolicy from the OLD daemon — so their :81 forward still points
// at a TCP port the old daemon's listener was bound to, which is now
// dead. Without this rebind, devm propose / passthrough /
// upgrade / recipes all get connection-refused until the user runs
// `devm stop && devm start` on each project.
//
// The listener-binding logic mirrors startVM's
// guest-API listener setup exactly: same registration-before-goroutine ordering
// so a fast stopVM can't leak an fd; same handler wiring.
//
// Updates ironProxyState with the fresh GuestAPIPort, then pushes
// setPolicy("FORWARDING", endpointFrom(...)) so softnet routes
// 192.168.127.1:81 to this daemon's new port.
//
// Best-effort — a failure on one project logs and doesn't block the
// startup rehydrate loop for other projects. If binding fails the
// project's guest-initiated softnet paths stay broken until the user
// runs `devm stop && devm start` on it, but the daemon can still serve
// the Mac-side API for that project.
func bindSoftnetListenersForAdopt(
	ctx context.Context,
	cfg identity.Config,
	cache *StateCache,
	tr *tart.Tart,
	locks *ProjectLocks,
	starts *StartStopRegistry,
	rc *recipesCache,
	pops *popRequests,
	projectName string,
	ntpPort int,
) error {
	if err := bindGuestAPIListener(cfg, cache, tr, locks, starts, rc, pops, projectName); err != nil {
		return err
	}
	info, _ := ironProxyState.get(projectName)

	// Push softnet's forward-target map. On daemon restart softnet still
	// holds the OLD daemon's Propose port; without this push, the
	// guest-initiated paths remain dead even though our listeners are
	// bound and ready. Async — softnetClient.dial can retry for ~11s
	// against a slow/unresponsive softnet child, and adopt can't
	// block startup on any one project (see softnet_discover.go's
	// discoverSoftnet, which fires its expose push in a goroutine for
	// exactly this reason). Errors are logged inline.
	sock := SoftnetControlSock(cfg, projectName)
	ep := endpointFrom(projectName, info, ntpPort, cfg.TLD)
	go func() {
		if err := newSoftnetClient(projectName, sock).setPolicy("FORWARDING", ep); err != nil {
			daemonlog.Errorf(ctx, "host: adopt-rebind softnet setPolicy for %s: %v", projectName, err)
		}
	}()
	return nil
}

// bindGuestAPIListener binds projectName's guest-API listener, serves
// it, and records its port in ironProxyState, where endpointFrom reads
// it for the next FORWARDING push. It pushes nothing itself.
func bindGuestAPIListener(cfg identity.Config, cache *StateCache, tr *tart.Tart, locks *ProjectLocks, starts *StartStopRegistry, rc *recipesCache, pops *popRequests, projectName string) error {
	guestAPILn, guestAPIPort, err := listenGuestAPI()
	if err != nil {
		return fmt.Errorf("bind guest-api listener: %w", err)
	}
	guestAPIListeners.Store(projectName, guestAPILn)
	go serveGuestAPIListener(guestAPILn, cfg, cache, tr, locks, starts, rc, pops, projectName)
	info, _ := ironProxyState.get(projectName)
	info.GuestAPIPort = guestAPIPort
	ironProxyState.put(projectName, info)
	return nil
}

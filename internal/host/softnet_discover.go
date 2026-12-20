package host

import (
	"context"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/identity"
)

// discoverSoftnet rehydrates softnetState after a daemon restart.
// `tart run --net-softnet` setsid's the VM process (see
// internal/supervisor/setsid_darwin.go), and softnet runs as its child,
// so both survive daemon death exactly like iron-proxy does. But
// softnetState is in-memory only — after a restart it's empty even
// though the running VM's softnet still holds its last-applied policy.
//
// This must run after AdoptIronProxies has rehydrated ironProxyState
// (hostAdopter.adopt runs it right after, on the same startup path): for
// each recovered project it re-puts the deterministic control socket
// (SoftnetControlSock is a pure function of the project id, so no
// coordination is needed to reconstruct it).
//
// It pushes no FORWARDING policy. The policy carries the daemon's
// guest-origin listener ports, which exist only once they are bound
// again on the project's address, and the pass that binds them pushes
// FORWARDING once they are: rebindProjectListeners, later in adopt for
// a project with a ProjectIP, and SetProjectAddress for one without.
// Nothing would order a push from here against that one, so a push from
// here could land last and leave softnet with no guest-origin ports.
//
// softnetState.put is synchronous (an in-memory map write — fast), but
// the expose-map push dials a unix socket per project and can block for
// seconds against a dead/unresponsive softnet child. Adopt calls this
// on the daemon's startup path, so that push runs in a goroutine — a slow
// or dead socket for one project must not stall the whole daemon (and every
// other project's `devm shell`) from coming up.
//
// ctx is accepted for parity with AdoptIronProxies and future-proofing
// (a context-aware dial); the current softnetClient doesn't use it.
//
// It best-effort re-pushes the ingress expose map from each project's
// persisted config — belt and suspenders: softnet's child process
// retains its last-applied expose map across a daemon-only restart (it
// isn't reset like the egress policy can be), so this mainly rehydrates
// the daemon's in-memory view and the port-claims registry
// pushExposeMap reconciles as a side effect (see expose.go). The map
// binds the project's ProjectIP, so a project without one gets its map
// from SetProjectAddress instead.
func discoverSoftnet(ctx context.Context, cfg identity.Config) {
	for _, id := range ironProxyState.keys() {
		ctx := daemonlog.WithProject(ctx, id)
		sock := SoftnetControlSock(cfg, id)
		softnetState.put(id, sock)

		info, ok := ironProxyState.get(id)
		if !ok {
			continue
		}
		if info.ProjectIP == "" {
			daemonlog.Infof(ctx, "host: discoverSoftnet: %s has no address: its FORWARDING policy and expose map wait for SetProjectAddress", id)
		}
		go func(id, sock string, info projectInfo) {
			snap, snapErr := ReadStateSnapshot(cfg, id)
			if snapErr != nil {
				daemonlog.Errorf(ctx, "host: discoverSoftnet: %s: %v (not re-pushing its expose map)", id, snapErr)
			}
			projectDir := ""
			if snapErr == nil && snap != nil {
				projectDir = snap.MacCwd
			}
			if snapErr == nil && snap != nil {
				if info.ProjectIP != "" {
					if err := pushExposeMap(id, computeExposeMap(snap.Cfg, info.ProjectIP)); err != nil {
						daemonlog.Errorf(ctx, "host: discoverSoftnet: pushExposeMap for %s: %v", id, err)
					}
				}
				if err := pushTestHosts(id, computeDirectTestHosts(snap.Cfg)); err != nil {
					daemonlog.Errorf(ctx, "host: discoverSoftnet: pushTestHosts for %s: %v", id, err)
				}
			}
			// Last, so a hung softnet never delays the pushes above.
			logDriftIfAny(ctx, id, projectDir, sock)
		}(id, sock, info)
	}
}

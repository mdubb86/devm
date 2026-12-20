// Package devmbundle builds the tar archive of devm-owned artifacts
// that the daemon pipes into the guest during cold-start and reconcile.
// See docs/superpowers/specs/2026-07-10-devm-bundle-design.md.
package devmbundle

import (
	"time"

	"github.com/mdubb86/devm/internal/guestpath"
)

// GuestInstallScript is the shell command the daemon runs inside
// the guest with the tar bytes on stdin. Extracts the bundle to
// /opt/devm and runs the bundle's install.sh.
const GuestInstallScript = "sudo mkdir -p " + guestpath.Root + " && sudo tar -xC " + guestpath.Root + " -f - && sudo " + guestpath.InstallScript

// GuestInstallTimeout is the host's bound on piping a bundle into a
// running guest and running its install.sh, past which the tart exec is
// killed: the guest is not trusted to return, and the project's lock is
// held while the host waits. install.sh on a running VM restarts a
// handful of units; ten minutes leaves room for a slow one (systemd's
// own stop timeout is 90 s per unit).
const GuestInstallTimeout = 10 * time.Minute

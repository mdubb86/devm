// Package host is the devm daemon's host half: it drives the
// project VMs and their host-side processes (iron-proxy, softnet,
// mutagen, the SNTP responder, the state watchdog) and serves the host
// API the operator (internal/operator) reaches it through.
package host

import (
	"path/filepath"

	"github.com/mdubb86/devm/internal/identity"
)

// MutagenSSHDirName is the subdirectory under the daemon runtime dir
// that holds the tart-mutagen-ssh shim (as `ssh` and `scp`).
// MUTAGEN_SSH_PATH points here for the mutagen daemon.
const MutagenSSHDirName = "mutagen-ssh-dir"

// MutagenSSHDir returns <runtime-dir>/mutagen-ssh-dir. The shim installs
// under this path as `ssh` and `scp`; mutagen's env-based binary lookup
// finds them.
func MutagenSSHDir(cfg identity.Config) string {
	return filepath.Join(cfg.RuntimeDir(), MutagenSSHDirName)
}

// Package wire is the daemon's JSON contract and the constants the CLI,
// the operator and the host all share: the bodies of /status/all and
// /handshake, the CLI's requests, and the relay framing.
package wire

// Build describes the daemon binary's build identity, reported via
// /version. Version is the semver tag for release builds, "dev" for
// working-tree builds. Commit is the git rev at build time, with a
// "-dirty" suffix when the working tree had uncommitted changes.
// Date is the ISO8601 build timestamp.
//
// Fingerprint is a per-build random stamp injected via
// `-ldflags "-X main.Fingerprint=<random>"` (empty or "dev" for a
// local `go build`). Two processes that share a Fingerprint were
// compiled from the same binary; different Fingerprints mean the
// on-disk binary has been rebuilt since the daemon last started.
// Used both for daemon↔CLI drift detection (`devm version --json`
// vs `/version`) and as the guest bundle-refresh fingerprint that
// reconcile stamps into state to detect a stale in-guest bundle.
//
// Commit drives release-build drift detection: a CLI whose embedded
// Commit differs from the daemon's reported Commit knows the daemon
// needs a restart. For dev builds Commit is "none" for both, so
// Fingerprint carries the discrimination.
//
// BinaryPath is the filesystem path the daemon process was launched
// from (os.Executable() at startup, symlinks resolved). Reported so
// the CLI can decide, on a Fingerprint drift, whether the invoked
// binary is the same on-disk file as the daemon's — a "rebuild in
// place" that can be auto-healed by restarting the daemon — versus a
// different binary entirely (dev bin/devm vs prod ~/.local/bin/devm),
// where auto-restart would silently flip the installed daemon.
type Build struct {
	Version     string `json:"version"`
	Commit      string `json:"commit"`
	Date        string `json:"date"`
	Fingerprint string `json:"fingerprint,omitempty"`
	BinaryPath  string `json:"binary_path,omitempty"`
}

// HandshakeResponse is the body of GET /handshake. Build is always present
// (the daemon-sync fingerprint check the CLI does on every daemon-touching
// command). Proxy carries the project's iron-proxy health so the command
// can report drift to the user: the daemon heals a dead iron-proxy on its
// own (RespawnDeadIronProxy), and `devm reconcile` heals what it cannot.
// Proxy is nil when no project name is supplied, or when the host
// holds no status-cache row of the named project (it has never run).
type HandshakeResponse struct {
	Build Build        `json:"build"`
	Proxy *ProxyHealth `json:"proxy,omitempty"`
}

// Package identity holds the daemon's compile-time identity — the set
// of values that differ between the prod devm install and the
// parallel e2e install (devm-e2e). Selected at binary startup by a
// single ldflag: -X github.com/mdubb86/devm/internal/identity.Profile=<prod|e2e>.
//
// Every place in the codebase that today reads a hardcoded identity
// constant (launchd label, TLD, runtime dir, pool range, CA CN, base
// image name) reads from Config instead. There is exactly one call to
// Load() per process, in cmd/devm/main.go and cmd/devm-helper/main.go.
package identity

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
)

// Config is the daemon's compile-time identity. Values are held
// on the struct directly for fields that don't derive; methods
// return derived values (e.g. LaunchdLabelDaemon builds
// "com.<name-with-hyphens-as-dots>.service" from Name).
type Config struct {
	Name             string // "devm" | "devm-e2e"
	TLD              string // "test" | "e2e.test"
	ResolverFilePath string // /etc/resolver/<tld>
	DNSBindAddr      string // "127.0.0.1:51153" | "127.0.0.1:51154"
	PoolStart        int    // lo0 alias pool low bound
	PoolEnd          int    // lo0 alias pool high bound (inclusive)

	// HelperSocketPath is the root helper's UDS. Root-owned; mode
	// 0660, group c.GroupName(). Requesting clients must be in that
	// group. A stored field (not derived from Name like GroupName/
	// BaseImageName/Launchd*) so tests can point a Client at a
	// scratch UDS instead of the real root-owned prod/e2e path.
	HelperSocketPath string // "/var/run/devm-helper.sock" | "/var/run/devm-e2e-helper.sock"

	// GroupGID is the numeric PrimaryGroupID `dscl . -create /Groups/
	// <GroupName>` assigns at install time. Prod and E2E must differ:
	// two Directory Services records cannot share a GID, so a shared
	// value collides on the second install and dscl bails with
	// eDSRecordAlreadyExists on the GID attribute (leaving a partial
	// group record). Both values are in the macOS system-reserved
	// range (1..999); pick your own if either collides with an
	// existing group (org MDM tools sometimes claim GIDs in this
	// range).
	GroupGID int // 802 | 803

	// DeleteBaseImageOnUninstall selects whether `devm uninstall`
	// also deletes cfg.BaseImageName() via `tart delete`. False for
	// prod (a user's base image is expensive to rebuild and shouldn't
	// vanish on uninstall); true for e2e (whose base-lifecycle tests
	// want a clean slate — spec §8.3).
	DeleteBaseImageOnUninstall bool
}

// Profile selects between Prod and E2E at load time. Default value
// "prod" is overridden at build time via:
//
//	-ldflags "-X github.com/mdubb86/devm/internal/identity.Profile=e2e"
var Profile = "prod"

// Prod is the identity the shipped devm binary uses.
var Prod = Config{
	Name:                       "devm",
	TLD:                        "test",
	ResolverFilePath:           "/etc/resolver/test",
	DNSBindAddr:                "127.0.0.1:51153",
	PoolStart:                  1,
	PoolEnd:                    20,
	HelperSocketPath:           "/var/run/devm-helper.sock",
	GroupGID:                   802,
	DeleteBaseImageOnUninstall: false,
}

// E2E is the identity the devm-e2e binary uses. Coexists with Prod on
// the same Mac without collision — different plists, different runtime
// dir, different pool range, different TLD, different CA CN, different
// group GID.
var E2E = Config{
	Name:                       "devm-e2e",
	TLD:                        "e2e.test",
	ResolverFilePath:           "/etc/resolver/e2e.test",
	DNSBindAddr:                "127.0.0.1:51154",
	PoolStart:                  21,
	PoolEnd:                    40,
	HelperSocketPath:           "/var/run/devm-e2e-helper.sock",
	GroupGID:                   803,
	DeleteBaseImageOnUninstall: true,
}

// Load returns the Config selected by Profile. Panics on unknown
// profile — that's a build-configuration bug (bad ldflag), not a
// runtime condition.
func Load() Config {
	switch Profile {
	case "prod":
		return Prod
	case "e2e":
		return E2E
	}
	panic("identity.Load: unknown profile: " + Profile)
}

// PoolIPs are cfg's per-project loopback addresses, 127.42.0.<n> for n
// in PoolStart..PoolEnd: the lo0 aliases the helper provisions and the
// daemon hands out. The 127.42.0.0/24 range is devm-wide; the bounds are
// per identity.
func (c Config) PoolIPs() []string {
	ips := make([]string, 0, c.PoolEnd-c.PoolStart+1)
	for n := c.PoolStart; n <= c.PoolEnd; n++ {
		ips = append(ips, fmt.Sprintf("127.42.0.%d", n))
	}
	return ips
}

// IsE2E reports whether this Config is the e2e identity. Gates test-only
// behavior (e.g. file-based delay hooks under RuntimeDir()) so a prod
// daemon never reads or reacts to them.
func (c Config) IsE2E() bool {
	return c.Name == E2E.Name
}

// RuntimeDir is where the daemon persists per-user state (socket,
// iron-proxy configs, CA material, project state snapshots).
// ~/Library/Application Support/<Name>/.
func (c Config) RuntimeDir() string {
	return filepath.Join(homeDir(), "Library", "Application Support", c.Name)
}

// EnsureRuntimeDir creates RuntimeDir, mode 0700, when it does not
// exist.
func (c Config) EnsureRuntimeDir() error {
	dir := c.RuntimeDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create runtime dir %s: %w", dir, err)
	}
	return nil
}

// homeDir is the user's home directory. Without one there is no place
// for devm's state: a path built from an empty home would be relative,
// resolve against the process's working directory, and let state land
// outside either identity's slot. launchd and every shell set HOME, so
// its absence is a broken environment and panics.
func homeDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		panic(fmt.Sprintf("identity: no home directory: %v", err))
	}
	return home
}

// SocketPath is the daemon's Unix domain socket path.
func (c Config) SocketPath() string {
	return filepath.Join(c.RuntimeDir(), "devm.sock")
}

// SecretsDir is where the file-backed secret store lives — one
// mode-0600 file per (project, key) pair under a mode-0700 root. Prod
// and e2e get disjoint directories via the identity split; a
// migration script converts existing macOS keychain items into this
// layout once, and every subsequent read is a plain file read (no
// per-secret keychain prompt on daemon start or upgrade).
func (c Config) SecretsDir() string {
	return filepath.Join(c.RuntimeDir(), "secrets")
}

// RecipesCacheDir is where the daemon keeps its recipes cache: the
// synced recipes.db and when it was last checked. Under RuntimeDir, so
// prod and e2e never share it and uninstall removes it.
func (c Config) RecipesCacheDir() string {
	return filepath.Join(c.RuntimeDir(), "recipes")
}

// LogDir is where the daemon and its supervised child processes
// (Tart VMs, iron-proxy) write log files, and where install/uninstall
// redirect subprocess output. ~/Library/Logs/<Name>/. Kept separate
// from RuntimeDir (~/Library/Application Support/<Name>/) so prod and
// e2e logs never land in the same directory.
func (c Config) LogDir() string {
	return filepath.Join(UserLogsDir(homeDir()), c.Name)
}

// LogStoreRoot is the directory holding every log store, one directory
// each. Under LogDir, so prod and e2e never share a store.
func (c Config) LogStoreRoot() string { return filepath.Join(c.LogDir(), "store") }

// HelperLogRoot is where everything written as root for the root helper
// goes: its log store and launchd's files for its output. Root writes
// nothing in the user's home, where the user could plant a symlink and
// redirect the write; /Library/Logs and everything under it is root's.
func (c Config) HelperLogRoot() string {
	return filepath.Join("/Library/Logs", c.Name)
}

// HelperLogStoreDir is the root helper's log store. It is outside
// LogStoreRoot, so a reader of every store reads HelperLogRoot as a
// second root of stores.
func (c Config) HelperLogStoreDir() string {
	return filepath.Join(c.HelperLogRoot(), "helper")
}

// HelperLaunchdLogs are the files launchd writes the root helper's
// stdout and stderr to.
func (c Config) HelperLaunchdLogs() (stdout, stderr string) {
	return LaunchdLogs(c.HelperLogRoot(), c.LaunchdLabelHelper())
}

// LogStoreDir is the daemon's log store: the segment files its own log
// records go to.
func (c Config) LogStoreDir() string {
	return filepath.Join(c.LogStoreRoot(), "daemon")
}

// UserLogsDir is home's ~/Library/Logs, where LogDir lives and launchd
// writes its jobs' output.
func UserLogsDir(home string) string {
	return filepath.Join(home, "Library", "Logs")
}

// LaunchdLogs are the files in logsDir that launchd writes label's
// stdout and stderr to.
func LaunchdLogs(logsDir, label string) (stdout, stderr string) {
	return filepath.Join(logsDir, label+".out.log"), filepath.Join(logsDir, label+".err.log")
}

// DaemonLaunchdLogs are the main daemon's launchd stdout and stderr
// logs under home. Pass "~" for the paths as shown to a user.
func (c Config) DaemonLaunchdLogs(home string) (stdout, stderr string) {
	return LaunchdLogs(UserLogsDir(home), c.LaunchdLabelDaemon())
}

// GroupName is the Unix group that gates access to the helper UDS.
// Created at install time via dscl.
func (c Config) GroupName() string {
	return "_" + c.Name
}

// BrowserCACommonName is the x509 Subject CN of the browser CA root —
// the one the Mac's System keychain trusts. The `security` command
// tells prod and e2e trust chains apart by this CN in the shared
// keychain.
func (c Config) BrowserCACommonName() string {
	return c.Name + " Browser CA"
}

// GuestCACommonName is the x509 Subject CN of the guest CA root, which
// only project VMs trust.
func (c Config) GuestCACommonName() string {
	return c.Name + " Guest CA"
}

// BaseImageName is the tart VM image name the daemon clones project
// VMs from. Prod and e2e have separate base images so e2e's base-
// lifecycle tests can rebuild/wipe freely.
func (c Config) BaseImageName() string {
	return c.Name + "-base"
}

// LaunchdLabelDaemon is the reverse-DNS label for the main daemon's
// launchd job. "com." + name-with-hyphens-as-dots + ".service".
// Prod: com.devm.service; e2e: com.devm.e2e.service.
func (c Config) LaunchdLabelDaemon() string {
	return "com." + strings.ReplaceAll(c.Name, "-", ".") + ".service"
}

// LaunchdLabelHelper is the label for the root helper's launchd job.
func (c Config) LaunchdLabelHelper() string {
	return "com." + strings.ReplaceAll(c.Name, "-", ".") + ".helper"
}

// LaunchdPlistDaemon is the on-disk plist path for the main daemon.
func (c Config) LaunchdPlistDaemon() string {
	return "/Library/LaunchDaemons/" + c.LaunchdLabelDaemon() + ".plist"
}

// LaunchdPlistHelper is the on-disk plist path for the helper.
func (c Config) LaunchdPlistHelper() string {
	return "/Library/LaunchDaemons/" + c.LaunchdLabelHelper() + ".plist"
}

// LaunchdTargetDaemon is the argument for launchctl bootstrap/bootout
// operating on the main daemon.
func (c Config) LaunchdTargetDaemon() string {
	return "system/" + c.LaunchdLabelDaemon()
}

// LaunchdTargetHelper is the argument for launchctl bootstrap/bootout
// operating on the helper.
func (c Config) LaunchdTargetHelper() string {
	return "system/" + c.LaunchdLabelHelper()
}

// CanonicalResolverContents returns the exact bytes written to the
// per-TLD resolver file. macOS reads /etc/resolver/<TLD> and forwards
// queries matching that suffix to (nameserver, port).
func (c Config) CanonicalResolverContents() string {
	host, port, _ := net.SplitHostPort(c.DNSBindAddr)
	return "nameserver " + host + "\nport " + port + "\n"
}

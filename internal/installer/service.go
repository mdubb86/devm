// Package installer installs, starts, upgrades and uninstalls devm's
// daemons, and runs the daemon and the softnet helper when launchd
// starts them. It may reach both halves and the root, and only cmd/devm
// imports it: the import-graph check stops its walk here.
package installer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"github.com/kardianos/service"
	"github.com/spf13/cobra"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/daemon"
	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/devmca"
	"github.com/mdubb86/devm/internal/helper"
	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/image"
	"github.com/mdubb86/devm/internal/logstore"
	"github.com/mdubb86/devm/internal/maccheck"
	"github.com/mdubb86/devm/internal/operator"
	"github.com/mdubb86/devm/internal/operator/sshconfig"
	"github.com/mdubb86/devm/internal/orchestrator"
	"github.com/mdubb86/devm/internal/shellquote"
	"github.com/mdubb86/devm/internal/status"
	"github.com/mdubb86/devm/internal/wire"
)

// resolveInstallUser returns the username + home directory of the
// person installing devm. Under sudo, $USER is "root" but $SUDO_USER
// holds the real invoker — we prefer that. Refuses to install when
// the resolved user is "root" (means devm install was launched from
// a root shell without sudo, which is the wrong way to do it).
//
// lookup is injectable for testing; pass user.Lookup in production.
func resolveInstallUser(lookup func(string) (*user.User, error)) (name, home string, err error) {
	name = os.Getenv("SUDO_USER")
	if name == "" {
		name = os.Getenv("USER")
	}
	if name == "" || name == "root" {
		return "", "", fmt.Errorf("cannot install as root; run `devm install` as your normal user account")
	}
	if lookup == nil {
		lookup = user.Lookup
	}
	u, err := lookup(name)
	if err != nil {
		return "", "", fmt.Errorf("look up user %q: %w", name, err)
	}
	return u.Username, u.HomeDir, nil
}

// kardianosProgram is the kardianos/service.Interface implementation.
// On Start, we kick off daemon.RunService in a goroutine and
// return — kardianos requires Start() to be non-blocking.
type kardianosProgram struct {
	cfg    identity.Config
	build  wire.Build
	cancel context.CancelFunc
	done   chan error
}

func (p *kardianosProgram) Start(_ service.Service) error {
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.done = make(chan error, 1)
	go func() {
		p.done <- daemon.RunService(ctx, p.cfg, p.build)
	}()
	return nil
}

func (p *kardianosProgram) Stop(_ service.Service) error {
	if p.cancel != nil {
		p.cancel()
	}
	// Wait for RunService to drain: past the API server's shutdown grace,
	// so a request it abandons there is logged before the process exits.
	// Well under launchd's 20s exit timeout.
	if p.done != nil {
		select {
		case <-p.done:
		case <-time.After(operator.ShutdownGrace + 2*time.Second):
		}
	}
	return nil
}

// newKardianosService builds the kardianos service descriptor.
// Same identity used by all install/uninstall/lifecycle commands; build
// is what the daemon it runs reports about itself.
func newKardianosService(cfg identity.Config, build wire.Build) (service.Service, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate executable: %w", err)
	}

	userName, home, err := resolveInstallUser(nil)
	if err != nil {
		return nil, err
	}
	logOut, logErr := cfg.DaemonLaunchdLogs(home)

	plistText := strings.NewReplacer(
		"__LOG_OUT__", logOut,
		"__LOG_ERR__", logErr,
		"__HOME__", home,
		"__USER__", userName,
	).Replace(host.LaunchdPlistTemplate)

	prog := &kardianosProgram{cfg: cfg, build: build}
	// Named svcCfg (not cfg) — kardianos's service.Config, distinct
	// from the identity.Config cfg this function reads from above.
	svcCfg := &service.Config{
		Name:        cfg.LaunchdLabelDaemon(),
		DisplayName: "devm",
		Description: "devm reverse proxy + DNS + sandbox lifecycle",
		Executable:  exe,
		Arguments:   []string{"serve"},
		Option: service.KeyValue{
			"LaunchdConfig": plistText,
			// LaunchDaemon (system domain) not LaunchAgent — the
			// daemon must be reachable from any euid, and the
			// install flow writes the plist to
			// /Library/LaunchDaemons/.
			"UserService": false,
		},
	}
	return service.New(prog, svcCfg)
}

func newServeCmd(cfg identity.Config, build wire.Build) *cobra.Command {
	return &cobra.Command{
		Use:    "serve",
		Short:  "Run the devm service (invoked by launchd)",
		Hidden: true, // not user-facing; launchd calls this
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			cmd.SilenceUsage = true
			// An error here reaches launchd's err file, the one place
			// the daemon can report before its log store exists.
			closeLog, err := openDaemonLog(cfg.LogStoreDir())
			if err != nil {
				return err
			}
			defer func() { err = errors.Join(err, closeLog()) }()
			svc, err := newKardianosService(cfg, build)
			if err != nil {
				return err
			}
			return svc.Run()
		},
	}
}

// openDaemonLog opens the log store at dir and makes it where the
// daemon logs. The returned function points logging at stderr before
// closing the store, so lines logged during the rest of shutdown reach
// launchd's err file instead of failing against a closed store.
func openDaemonLog(dir string) (func() error, error) {
	store, err := logstore.OpenWriter(dir, logstore.DefaultLimits)
	if err != nil {
		return nil, fmt.Errorf("open log store %s: %w", dir, err)
	}
	daemonlog.Install(store, daemonlog.SourceDaemon)
	return func() error {
		daemonlog.Install(os.Stderr, daemonlog.SourceDaemon)
		if err := store.Close(); err != nil {
			return fmt.Errorf("close log store %s: %w", dir, err)
		}
		return nil
	}, nil
}

func newInstallCmd(cfg identity.Config, build wire.Build) *cobra.Command {
	return &cobra.Command{
		Use:   "install",
		Short: "Register devm as a user-level launchd service",
		Long: `Registers devm as a launchd service. Refuses while a project's start
or stop is running: the install restarts the daemon, which would
interrupt it.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			if err := refuseIfBusy(cmd.Context(), cfg); err != nil {
				return err
			}
			return installFlowFn(cmd.Context(), cfg, build)
		},
	}
}

// installFlowFn is `devm install`'s install pipeline; a test replaces it.
var installFlowFn = runInstallFlow

// runInstallFlow is the shared install pipeline used by `devm install`
// directly and by `devm upgrade` after the binary swap. It runs the
// (conditionally-sudo) install script, rebuilds the base image if
// needed, and reports "ready" or "already up to date". Idempotent on
// every step — a second call in-sync is silent and does not fire a
// Touch ID prompt.
//
// Tart is a precondition only for the base-image build; the plist
// bootout+bootstrap must not depend on it. Homebrew cask postflights
// invoke this with a stripped PATH that excludes /opt/homebrew/bin,
// so a top-level `exec.LookPath("tart")` would skip the daemon
// bootstrap after a cask upgrade and leave the user running an
// unlinked inode. The tart check is scoped to the base-image step
// instead; without tart that step is skipped with a warning and the
// install still completes.
func runInstallFlow(ctx context.Context, cfg identity.Config, build wire.Build) error {
	reporter := status.New(os.Stderr)
	defer reporter.Stop()

	logPath, logFile, err := openInstallLog(cfg)
	if err != nil {
		return err
	}
	defer logFile.Close()

	// Privileged install: silent. The sudo prompt itself (if it
	// fires) is the user-visible activity. If everything is
	// already in place, no prompt — and no log noise.
	didWork, err := runPrivilegedInstall(ctx, cfg, build.Fingerprint, logFile)
	if err != nil {
		tailLog(logPath, 30)
		return fmt.Errorf("privileged install failed; see %s", logPath)
	}
	if !didWork {
		reporter.Info("already up to date")
		return nil
	}

	// Base image: long-running, no terminal output (captured to
	// log). Spinner has the terminal to itself. The provisioning
	// script is embedded in the binary via //go:embed, so no
	// on-disk image/ directory is needed.
	//
	// Scoped tart check: NeedsBuild shells to `tart list`, and
	// BuildBaseImage needs the tart CLI. If tart is missing we skip
	// this step with a warning rather than fail the whole install
	// — the daemon bootstrap above (plists, DNS, CA, lo0 aliases)
	// is the critical path and must land regardless. The user can
	// install tart and re-run `devm install` later; `devm start`
	// surfaces the missing base image on its own.
	if _, err := exec.LookPath("tart"); err != nil {
		fmt.Fprintln(os.Stderr, "[devm] tart not found on PATH — skipping base image build")
		fmt.Fprintln(os.Stderr, "       install tart (`brew install cirruslabs/cli/tart`) and re-run `devm install` to build it")
	} else {
		needs, _, _ := image.NeedsBuild(cfg)
		if needs {
			reporter.Step("building "+cfg.BaseImageName(), false)
			if err := image.BuildBaseImage(ctx, cfg, logFile); err != nil {
				reporter.Fail()
				tailLog(logPath, 30)
				return fmt.Errorf("base image build failed; see %s", logPath)
			}
		}
	}

	reporter.Info("ready")

	before, _ := os.ReadFile(userSSHConfigPathForLog())
	if err := sshconfig.EnsureInclude(cfg); err != nil {
		return fmt.Errorf("update ~/.ssh/config: %w", err)
	}
	after, _ := os.ReadFile(userSSHConfigPathForLog())
	if !bytes.Equal(before, after) {
		fmt.Fprintf(os.Stderr, "[devm] added ssh access include line to ~/.ssh/config\n")
	}

	// DEVM_INSTALL_APP_SRC is set by `devm upgrade` after it downloads
	// and extracts the release tarball's devm.app bundle to a temp
	// dir. The bundle copy itself happened inside the sudo block above
	// (root-owned, so the next upgrade can rm/replace cleanly); here
	// we only register the user's LaunchAgent, which points at the
	// installed bundle and runs as the user.
	if os.Getenv("DEVM_INSTALL_APP_SRC") != "" {
		if err := registerLaunchAgent(cfg); err != nil {
			return fmt.Errorf("register menu-bar LaunchAgent: %w", err)
		}
		return nil
	}

	repoRoot, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve working directory: %w", err)
	}
	// Non-fatal on the dev path (repo checkout via `devm install`):
	// `just mac-build[-e2e]` is a separate build step from the daemon
	// build. A caller who hasn't run it should still be able to install
	// the daemon.
	if err := installMenuApp(cfg, build.Version, repoRoot); err != nil {
		fmt.Fprintf(os.Stderr, "menu-bar app not installed: %v\n", err)
	}

	return nil
}

// userSSHConfigPathForLog returns ~/.ssh/config purely so runInstallFlow
// can diff before/after content and report whether EnsureInclude
// actually wrote anything. Best-effort: an empty string (home dir
// lookup failure) just makes the before/after comparison a no-op diff,
// which is fine — sshconfig.EnsureInclude itself already surfaced any
// real error.
func userSSHConfigPathForLog() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".ssh", "config")
}

// openInstallLog opens ~/Library/Logs/<cfg.Name>/install.log for
// append. The install/uninstall flows redirect verbose subprocess
// output here so the user only sees clean step lines on success; on
// error, tailLog surfaces the tail for diagnosis.
func openInstallLog(cfg identity.Config) (string, *os.File, error) {
	_, home, err := resolveInstallUser(nil)
	if err != nil {
		return "", nil, err
	}
	dir := filepath.Join(identity.UserLogsDir(home), cfg.Name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", nil, fmt.Errorf("create log dir %s: %w", dir, err)
	}
	path := filepath.Join(dir, "install.log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return "", nil, fmt.Errorf("open %s: %w", path, err)
	}
	fmt.Fprintf(f, "\n=== %s install log ===\n", time.Now().Format(time.RFC3339))
	return path, f, nil
}

// tailLog prints the last n lines of path to stderr, prefixed so the
// user can tell apart the captured noise from devm's own messages.
func tailLog(path string, n int) {
	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "(could not read log %s: %v)\n", path, err)
		return
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	fmt.Fprintf(os.Stderr, "--- last %d lines of %s ---\n", n, path)
	for _, l := range lines {
		fmt.Fprintln(os.Stderr, l)
	}
	fmt.Fprintln(os.Stderr, "---")
}

// installInputs holds every already-computed decision for the
// privileged install script: which steps are needed and the values
// they act on. buildInstallScript is a pure function over this
// struct — no filesystem or process access — so the assembled script
// can be golden-tested without root or a real install.
type installInputs struct {
	// DevmExe is the CLI binary path baked into the LaunchDaemon plist
	// by `_kardianos install`.
	DevmExe string
	// HelperExe is the path to the extracted-from-embed devm-helper
	// tempfile, staged unprivileged before the sudo block runs. The
	// script `install`s it onto HelperFinalPath (root-owned, 0755) and
	// removes the tempfile. Empty skips the entire helper block (group
	// creation, plist install, bootstrap).
	HelperExe string
	// HelperFinalPath is the on-disk location the sudo script installs
	// HelperExe onto (root-owned, 0755). Sibling of the devm binary.
	// The helper's LaunchDaemon plist ProgramArguments points here —
	// not at HelperExe, which is a tempfile gone by the time launchd
	// invokes it. Ignored when HelperExe is empty.
	HelperFinalPath string
	// InstallUser is added to the group's membership list.
	// Ignored when HelperExe is empty and NeedsGroup is false.
	InstallUser string

	NeedsDNS         bool
	ResolverContents string

	NeedsCA      bool
	RootCertPath string

	NeedsDaemon bool

	// NeedsAliases is true when at least one lo0 loopback alias in
	// cfg's pool (127.42.0.<PoolStart>..<PoolEnd>) is missing.
	NeedsAliases bool

	// NeedsGroup is true when cfg.GroupName() doesn't exist yet in
	// Directory Services.
	NeedsGroup bool

	// MenuAppSrcPath is the source .app bundle to copy into place. Set
	// only on the `devm upgrade` path (populated from
	// DEVM_INSTALL_APP_SRC) — the sudo block copies the bundle to
	// MenuAppDstPath root-owned. Empty skips the whole .app block.
	// Root-owning the .app means subsequent upgrades can `rm -rf` and
	// replace it without a user-space permission-denied — matches macOS
	// convention for /Applications entries.
	MenuAppSrcPath string
	// MenuAppDstPath is the destination path, e.g.
	// /Applications/devm.app. Ignored when MenuAppSrcPath is empty.
	MenuAppDstPath string
	// MenuAppVersion is the version string written to the marker file
	// inside the installed bundle. Empty skips the marker write.
	MenuAppVersion string
}

// buildInstallScript assembles the privileged install script from
// already-computed inputs. Order: DNS resolver file, CA trust,
// helper (group + binary + plist + bootstrap), then the main
// daemon reload — matching runPrivilegedInstall's prior inline
// ordering plus the new helper step inserted before the daemon
// reload.
func buildInstallScript(cfg identity.Config, inputs installInputs) string {
	var sb strings.Builder
	sb.WriteString("set -e\n")

	if inputs.NeedsDNS {
		sb.WriteString("mkdir -p /etc/resolver\n")
		fmt.Fprintf(&sb, "cat > %s <<'EOF'\n%sEOF\n",
			cfg.ResolverFilePath, inputs.ResolverContents)
	}
	if inputs.NeedsCA {
		fmt.Fprintf(&sb, "security add-trusted-cert -d -r trustRoot -k %s %s\n",
			shellquote.Quote(maccheck.SystemKeychain), shellquote.Quote(inputs.RootCertPath))
	}
	// Group block runs whenever the group itself might be missing, or
	// we're (re)installing the helper (which needs InstallUser in it).
	if inputs.NeedsGroup || inputs.HelperExe != "" {
		// Create the group idempotently (safe re-run at every install).
		// GID from cfg.GroupGID: prod and e2e use different GIDs so both
		// records can coexist — two Directory Services groups cannot
		// share a PrimaryGroupID, so a shared value collides on the
		// second install and dscl bails with eDSRecordAlreadyExists on
		// the GID attribute, leaving a partial group record. Override
		// cfg.GroupGID if either value collides with an existing group
		// on the host (org MDM tools sometimes claim GIDs in the
		// system-reserved 1..999 range).
		group := cfg.GroupName()
		fmt.Fprintf(&sb, "dscl . -read /Groups/%s >/dev/null 2>&1 || dscl . -create /Groups/%s PrimaryGroupID %d\n", group, group, cfg.GroupGID)
		if inputs.InstallUser != "" {
			// dscl -append adds a duplicate when the user is already a
			// member, so it is guarded. The guard matches whole names:
			// dscl prints "GroupMembership: a b ...", one token per
			// member, and a member whose name only contains the user's
			// (alice-x for alice) must not count. dsmemberutil is no
			// help here: it answers through the membership cache,
			// counts primary and nested groups, and exits 0 either way.
			groupPath := shellquote.Quote("/Groups/" + group)
			installUser := shellquote.Quote(inputs.InstallUser)
			fmt.Fprintf(&sb, "dscl . -read %s GroupMembership 2>/dev/null | tr ' ' '\\n' | grep -qxF -- %s || dscl . -append %s GroupMembership %s\n",
				groupPath, installUser, groupPath, installUser)
		}
	}
	if inputs.HelperExe != "" {
		// HelperExe is an unprivileged tempfile staged by
		// runPrivilegedInstall (extracted from the embedded blob).
		// Install it onto its final on-disk location — root-owned,
		// 0755, sibling of DevmExe — before the plist below references
		// it, then remove the tempfile + its sha256 sidecar.
		fmt.Fprintf(&sb, "install -m 0755 %s %s\n",
			shellquote.Quote(inputs.HelperExe), shellquote.Quote(inputs.HelperFinalPath))
		fmt.Fprintf(&sb, "install -m 0644 %s %s\n",
			shellquote.Quote(inputs.HelperExe+".sha256"), shellquote.Quote(inputs.HelperFinalPath+".sha256"))
		fmt.Fprintf(&sb, "rm -f %s %s\n",
			shellquote.Quote(inputs.HelperExe), shellquote.Quote(inputs.HelperExe+".sha256"))
		// The plist's ProgramArguments must point at HelperFinalPath,
		// not HelperExe: launchd invokes it later, long after the
		// tempfile above is gone.
		//
		// macOS 26's BSD install(1) rejects /dev/stdin when its stdin
		// is a pipe (as bash heredocs are) with "Inappropriate file
		// type or format" — silently breaks fresh installs. Route the
		// heredoc through an intermediate tempfile so install(1) sees
		// a regular file source. Works across all macOS versions.
		fmt.Fprintf(&sb, "__plist_tmp=$(mktemp) && cat > \"$__plist_tmp\" <<'EOF'\n%sEOF\n",
			helperPlistContent(cfg, inputs.HelperFinalPath))
		fmt.Fprintf(&sb, "install -m 0644 \"$__plist_tmp\" %s\n",
			shellquote.Quote(cfg.LaunchdPlistHelper()))
		sb.WriteString("rm -f \"$__plist_tmp\"\n")
		// The helper's log dir, before launchd opens its output files
		// there. /Library/Logs is root:wheel 0755, so no user can
		// replace anything on this path. Readable by cfg's group (the
		// installing user) only: other accounts on the Mac cannot read
		// it. What the helper creates inside takes the dir's group, as
		// every file on macOS takes its directory's.
		group := cfg.GroupName()
		fmt.Fprintf(&sb, "install -d -o root -g %s -m 0750 %s\n", group, shellquote.Quote(cfg.HelperLogRoot()))
		// launchd opens its output files with O_APPEND|O_CREAT, which
		// keeps an existing file's owner and mode; made here, they are
		// group-readable rather than launchd's default.
		logOut, logErr := cfg.HelperLaunchdLogs()
		for _, f := range []string{logOut, logErr} {
			q := shellquote.Quote(f)
			fmt.Fprintf(&sb, "touch %s && chown root:%s %s && chmod 0640 %s\n", q, group, q, q)
		}
		sb.WriteString("launchctl bootout " + cfg.LaunchdTargetHelper() + " 2>/dev/null || true\n")
		// Bootstrap via our own retry-capable helper (not a raw
		// `launchctl bootstrap` line) — see launchdBootstrapPlist:
		// launchd can transiently EIO here right after the bootout
		// above, and a bare shell invocation has no way to retry.
		fmt.Fprintf(&sb, "%s _kardianos bootstrap-helper\n", shellquote.Quote(inputs.DevmExe))
	}
	if inputs.NeedsAliases {
		for _, ip := range cfg.PoolIPs() {
			fmt.Fprintf(&sb, "/sbin/ifconfig lo0 alias %s 2>/dev/null || true\n", ip)
		}
	}
	if inputs.NeedsDaemon {
		// Full reload path: unload any running daemon, wipe the plist
		// so kardianos writes a fresh one pointing at THIS binary, then
		// let _kardianos install write + bootstrap. `bootout` and `rm`
		// use `|| true` so a first-time install (no plist, no daemon
		// loaded) still succeeds.
		sb.WriteString("launchctl bootout " + cfg.LaunchdTargetDaemon() + " 2>/dev/null || true\n")
		fmt.Fprintf(&sb, "rm -f %s\n", shellquote.Quote(cfg.LaunchdPlistDaemon()))
		fmt.Fprintf(&sb, "%s _kardianos install\n", shellquote.Quote(inputs.DevmExe))
	}
	if inputs.MenuAppSrcPath != "" {
		// Root-own the .app so the next `devm upgrade` (also running
		// under sudo here) can rm/replace it cleanly. A user-space
		// copy leaves it user-owned, and a later root install would
		// then hit permission-denied trying to remove _CodeSignature
		// entries. ditto preserves the bundle's symlinks (Contents/
		// MacOS, framework Versions/, etc.).
		fmt.Fprintf(&sb, "rm -rf %s\n", shellquote.Quote(inputs.MenuAppDstPath))
		fmt.Fprintf(&sb, "ditto %s %s\n",
			shellquote.Quote(inputs.MenuAppSrcPath), shellquote.Quote(inputs.MenuAppDstPath))
		fmt.Fprintf(&sb, "chown -R root:wheel %s\n", shellquote.Quote(inputs.MenuAppDstPath))
		if inputs.MenuAppVersion != "" {
			marker := filepath.Join(inputs.MenuAppDstPath, menuAppVersionMarker)
			fmt.Fprintf(&sb, "echo %s > %s\n", shellquote.Quote(inputs.MenuAppVersion), shellquote.Quote(marker))
			fmt.Fprintf(&sb, "chown root:wheel %s\n", shellquote.Quote(marker))
		}
	}

	return sb.String()
}

// helperNeedsInstall reports whether the helper's LaunchDaemon plist
// needs to be (re)written: missing entirely, pointing at a stale
// program path (the devm binary moved since the last install), or
// piggybacked on a daemon reinstall (the two binaries are built
// together by `just build`, so a CLI/daemon fingerprint mismatch means
// helper is likely stale too).
func helperNeedsInstall(cfg identity.Config, needsDaemon bool, programPath string) bool {
	if needsDaemon {
		return true
	}
	data, err := os.ReadFile(cfg.LaunchdPlistHelper())
	if err != nil {
		return true
	}
	return !strings.Contains(string(data), programPath)
}

// helperSourcePath returns the on-disk location of the devm-helper
// binary, sibling of devmExe — both the `just build` dev layout in
// bin/ and the installed layout (install extracts the embedded helper
// blob onto this same path; see buildInstallScript). The helper's
// LaunchDaemon plist ProgramArguments points at this path, so a CLI
// built as "devm-e2e" resolves its own "devm-e2e-helper" sibling
// rather than colliding with prod's.
func helperSourcePath(devmExe string) string {
	return filepath.Join(filepath.Dir(devmExe), filepath.Base(devmExe)+"-helper")
}

// aliasesNeedInstall reports whether at least one lo0 loopback alias
// in cfg's per-project pool (127.42.0.<PoolStart>..<PoolEnd>) is
// missing. ifconfig alias creation is idempotent (the install script
// guards each with `|| true`), so on true the script just (re)asserts
// every alias in range rather than diffing individually.
func aliasesNeedInstall(cfg identity.Config) bool {
	out, err := exec.Command("ifconfig", "lo0").Output()
	if err != nil {
		return true
	}
	text := string(out)
	for _, ip := range cfg.PoolIPs() {
		if !strings.Contains(text, ip+" ") {
			return true
		}
	}
	return false
}

// groupExists reports whether cfg.GroupName() already exists in
// Directory Services (`dscl . -read /Groups/<name>` exits 0).
func groupExists(name string) bool {
	return exec.Command("dscl", ".", "-read", "/Groups/"+name).Run() == nil
}

// runPrivilegedInstall composes and runs the install script that
// touches root-owned state (DNS resolver file, CA trust, LaunchDaemon
// plists, the group, the lo0 alias pool). Each step is gated on
// whether it's actually needed:
//
//   - DNS resolver file: skipped when already present with matching bytes
//   - CA trust: skipped when the cert is already in the System Keychain
//   - Daemon plist + bootstrap: skipped when the daemon is already
//     running with a Fingerprint that matches this CLI's
//   - Helper: skipped when its plist is already present and points at
//     the current helper binary, and the daemon doesn't need reinstalling
//   - Aliases: skipped when every lo0 alias in the pool already exists
//   - Group: skipped when cfg.GroupName() already exists
//
// When every step is a no-op, the function returns without escalating
// to sudo at all — no Touch ID prompt for `devm install` when nothing
// needs installing. Only drift or missing pieces trigger the prompt.
//
// Returns didWork = true when the script actually ran, so the caller
// can distinguish "installed something" from "already up to date" for
// the top-line message. fingerprint is this CLI's build fingerprint.
func runPrivilegedInstall(ctx context.Context, cfg identity.Config, fingerprint string, out io.Writer) (didWork bool, err error) {
	exe, err := os.Executable()
	if err != nil {
		return false, fmt.Errorf("locate executable: %w", err)
	}

	dnsState, err := maccheck.CheckResolverFile(cfg)
	if err != nil {
		return false, fmt.Errorf("check %s: %w", cfg.ResolverFilePath, err)
	}
	needsDNS := dnsState != maccheck.ResolverFileMatches

	trusted, err := maccheck.CheckCATrusted(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "note: could not check CA trust state: %v\n", err)
		trusted = true
	}
	needsCA := !trusted

	needsDaemon := !daemonInSyncWithCLI(ctx, cfg, fingerprint)
	helperProgramPath := helperSourcePath(exe)
	needsHelper := helperNeedsInstall(cfg, needsDaemon, helperProgramPath)
	needsAliases := aliasesNeedInstall(cfg)
	needsGroup := !groupExists(cfg.GroupName())

	// The upgrade path stages the release's devm.app bundle in a temp
	// dir and points DEVM_INSTALL_APP_SRC at it. When set, the sudo
	// block copies it into /Applications root-owned so later upgrades
	// can replace it cleanly (a user-space copy leaves it user-owned,
	// and subsequent root installs then hit permission-denied on
	// _CodeSignature). Blank on the dev path — dev keeps the
	// user-space installMenuApp fallback in runInstallFlow.
	menuAppSrc := os.Getenv("DEVM_INSTALL_APP_SRC")
	needsMenuApp := menuAppSrc != ""

	if !needsDNS && !needsCA && !needsDaemon && !needsHelper && !needsAliases && !needsGroup && !needsMenuApp {
		return false, nil
	}

	// resolveInstallUser is only needed by the group and helper steps
	// below; skip it (and tolerate its error) otherwise so that, e.g.,
	// a `devm install` run as literal root with nothing to install
	// stays a no-op rather than hard-failing on user lookup.
	var installUser string
	if needsGroup || needsHelper {
		installUser, _, err = resolveInstallUser(nil)
		if err != nil {
			return false, err
		}
	}

	// CA generation is unprivileged; do it before the sudo block so
	// the script has a cert file to point at.
	var rootCertPath string
	if needsCA {
		if _, err := devmca.LoadOrGenerateBrowser(cfg); err != nil {
			return false, fmt.Errorf("generate CA: %w", err)
		}
		rootCertPath = devmca.BrowserCertPath(cfg)
	}

	if needsDNS && dnsState == maccheck.ResolverFileDiverged {
		fmt.Printf("note: %s exists but doesn't match — overwriting.\n",
			cfg.ResolverFilePath)
	}

	inputs := installInputs{
		DevmExe:          exe,
		NeedsDNS:         needsDNS,
		ResolverContents: cfg.CanonicalResolverContents(),
		NeedsCA:          needsCA,
		RootCertPath:     rootCertPath,
		NeedsDaemon:      needsDaemon,
		NeedsAliases:     needsAliases,
		NeedsGroup:       needsGroup,
		InstallUser:      installUser,
	}
	if needsMenuApp {
		inputs.MenuAppSrcPath = menuAppSrc
		inputs.MenuAppVersion = os.Getenv("DEVM_INSTALL_VERSION")
		inputs.MenuAppDstPath = filepath.Join("/Applications", menuAppBundleName(cfg)+".app")
	}
	if needsHelper {
		// Extract the embedded helper to a tempfile in userland; the
		// sudo script below installs it (0755, root-owned) at
		// helperProgramPath. helperProgramPath is the final on-disk
		// location: sibling of the devm binary (see helperSourcePath).
		tmpHelper, err := os.CreateTemp("", "devm-helper.stage-*")
		if err != nil {
			return false, fmt.Errorf("stage devm-helper: create tempfile: %w", err)
		}
		tmpHelper.Close()
		if _, err := helper.Extract(tmpHelper.Name()); err != nil {
			os.Remove(tmpHelper.Name())
			os.Remove(tmpHelper.Name() + ".sha256")
			return false, fmt.Errorf("stage devm-helper: %w", err)
		}
		// Defer cleanup: buildInstallScript will `install -m 755 <src>
		// <dst>` + `rm <src>` inside the sudo block, so this defer is a
		// safety net if the sudo block fails before it deletes.
		defer os.Remove(tmpHelper.Name())
		defer os.Remove(tmpHelper.Name() + ".sha256")

		inputs.HelperExe = tmpHelper.Name()
		inputs.HelperFinalPath = helperProgramPath
	}

	c := exec.CommandContext(ctx, "sudo", "bash", "-c", buildInstallScript(cfg, inputs))
	c.Stdout = out
	c.Stderr = out
	c.Stdin = os.Stdin
	if err := c.Run(); err != nil {
		return true, fmt.Errorf("privileged install: %w", err)
	}
	return true, nil
}

// daemonInSyncWithCLI reports whether cfg's running daemon has this
// CLI's fingerprint — i.e. was built from the same binary. False when
// the daemon is unreachable, doesn't report a Fingerprint, or reports
// a different one. Used by `devm install` to skip the sudo escalation
// when there's genuinely nothing to install.
func daemonInSyncWithCLI(ctx context.Context, cfg identity.Config, fingerprint string) bool {
	c := client.New(cfg)
	if !c.Available(ctx) {
		return false
	}
	b, err := c.BuildInfo(ctx)
	if err != nil {
		return false
	}
	return b.Fingerprint != "" && fingerprint != "" && b.Fingerprint == fingerprint
}

func newUninstallCmd(cfg identity.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall",
		Short: "Deregister the devm launchd service",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			reporter := status.New(os.Stderr)
			defer reporter.Stop()

			logPath, logFile, err := openInstallLog(cfg)
			if err != nil {
				return err
			}
			defer logFile.Close()

			if err := runPrivilegedUninstall(cfg, logFile); err != nil {
				tailLog(logPath, 30)
				return fmt.Errorf("privileged uninstall failed; see %s", logPath)
			}

			before, _ := os.ReadFile(userSSHConfigPathForLog())
			if err := sshconfig.RemoveInclude(cfg); err != nil {
				return fmt.Errorf("update ~/.ssh/config: %w", err)
			}
			after, _ := os.ReadFile(userSSHConfigPathForLog())
			if !bytes.Equal(before, after) {
				fmt.Fprintf(os.Stderr, "[devm] removed ssh access include line from ~/.ssh/config\n")
			}

			_ = uninstallMenuApp(cfg)

			_ = os.Remove(cfg.SocketPath())
			// Runtime dir is user-owned (holds the CA key, iron-proxy configs,
			// and the socket parent). Wiping it makes uninstall a clean slate
			// so a subsequent `devm install` regenerates the CA fresh; leaving
			// stale keys around after uninstall would surprise users who ran
			// uninstall to reset a broken setup.
			if err := removeRuntimeDir(cfg); err != nil {
				return err
			}
			reporter.Info("uninstalled")
			return nil
		},
	}
}

// removeRuntimeDir deletes cfg's runtime dir once the mutagen daemon
// that runs out of it has stopped. The privileged script has already
// booted the devm daemon out, so nothing starts another one.
func removeRuntimeDir(cfg identity.Config) error {
	if err := host.StopMutagenDaemonByLock(cfg); err != nil {
		return fmt.Errorf("stop mutagen daemon before removing the runtime dir: %w", err)
	}
	runtimeDir := cfg.RuntimeDir()
	if err := os.RemoveAll(runtimeDir); err != nil {
		return fmt.Errorf("remove runtime dir %s: %w", runtimeDir, err)
	}
	return nil
}

func runPrivilegedUninstall(cfg identity.Config, out io.Writer) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate executable: %w", err)
	}
	script := buildUninstallScript(cfg, exe)
	c := exec.Command("sudo", "bash", "-c", script)
	c.Stdout = out
	c.Stderr = out
	c.Stdin = os.Stdin
	if err := c.Run(); err != nil {
		return fmt.Errorf("privileged uninstall: %w", err)
	}
	// tart images live in the invoking user's ~/.tart/, so `tart
	// delete` must run as the user, not as root inside the sudo
	// block above (which would look in /var/root/.tart/ and silently
	// find nothing). Best-effort — a stale base image doesn't block
	// uninstall itself.
	if cfg.DeleteBaseImageOnUninstall {
		td := exec.Command("tart", "delete", cfg.BaseImageName())
		td.Stdout = out
		td.Stderr = out
		_ = td.Run()
	}
	return nil
}

// buildUninstallScript assembles the privileged cleanup script.
//
// set +e: best-effort each step so partial state still cleans up.
//
// The main daemon is booted out before helper: the daemon holds
// FDs it received from helper over SCM_RIGHTS for each bound
// project port, and tearing the daemon down first releases those
// before helper itself goes away.
//
// bootout deregisters + SIGTERMs the daemon synchronously. Must run
// before kardianos's Stop, which uses `launchctl unload` — a legacy
// subcommand that leaves KeepAlive daemons alive
// (github.com/kardianos/service#144).
//
// After the daemon is gone, kill any iron-proxy children it had
// running. They setsid on spawn so they survive daemon death by design
// (see the host's AdoptIronProxies); nothing cleans them up on
// uninstall unless we do it here. Match the daemon's own argv pattern
// so the pkill can't hit unrelated processes.
//
// Loopback aliases (one per concurrent project in cfg's pool — see
// the per-project bind isolation design) are torn down best-effort;
// a reboot clears them regardless. cfg's group is removed too — it
// exists solely to grant devm-helper's GID access and is recreated
// idempotently on the next install.
//
// The pkill pattern is anchored on cfg.RuntimeDir() rather than a
// shared "iron-proxy/*.yaml" glob: prod's pattern matches
// .../devm/iron-proxy/, e2e's matches .../devm-e2e/iron-proxy/ —
// disjoint, so `devm-e2e uninstall` can't reap the user's real
// iron-proxy children (and vice versa).
//
// The base image deletion gated on cfg.DeleteBaseImageOnUninstall
// (spec §8.3) runs OUTSIDE this script — see runPrivilegedUninstall.
// tart images live in the invoking user's ~/.tart/, so `tart delete`
// must run as the user, not inside this root-scoped block.
func buildUninstallScript(cfg identity.Config, exe string) string {
	var sb strings.Builder
	sb.WriteString("set +e\n")
	sb.WriteString("launchctl bootout " + cfg.LaunchdTargetDaemon() + " 2>/dev/null\n")
	sb.WriteString("launchctl bootout " + cfg.LaunchdTargetHelper() + " 2>/dev/null || true\n")
	fmt.Fprintf(&sb, "pkill -TERM -f %s 2>/dev/null\n",
		shellquote.Quote(filepath.Join(cfg.RuntimeDir(), "iron-proxy")+"/"))
	fmt.Fprintf(&sb, "%s _kardianos uninstall\n", shellquote.Quote(exe))
	fmt.Fprintf(&sb, "rm -f %s\n", shellquote.Quote(cfg.ResolverFilePath))
	fmt.Fprintf(&sb, "security delete-certificate -c %s %s 2>/dev/null\n",
		shellquote.Quote(cfg.BrowserCACommonName()), shellquote.Quote(maccheck.SystemKeychain))

	for _, ip := range cfg.PoolIPs() {
		fmt.Fprintf(&sb, "/sbin/ifconfig lo0 -alias %s 2>/dev/null || true\n", ip)
	}
	sb.WriteString("rm -f " + cfg.LaunchdPlistHelper() + "\n")
	// Reap the helper binary + sha256 sidecar that install extracted
	// onto helperSourcePath(exe) (sibling of the devm binary) — install
	// re-extracts from the embed on next `devm install`, so nothing is
	// lost by removing it here.
	helperPath := helperSourcePath(exe)
	fmt.Fprintf(&sb, "rm -f %s %s\n", shellquote.Quote(helperPath), shellquote.Quote(helperPath+".sha256"))
	// Uninstall keeps the user's logs, but the helper's are root's and
	// the user could never delete them, so they go here.
	fmt.Fprintf(&sb, "rm -rf %s\n", shellquote.Quote(cfg.HelperLogRoot()))
	fmt.Fprintf(&sb, "dscl . -delete /Groups/%s 2>/dev/null || true\n", cfg.GroupName())
	return sb.String()
}

func newServiceCmd(cfg identity.Config, build wire.Build) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "service",
		Short: "Manage the devm background service",
	}
	cmd.AddCommand(
		newServiceStatusCmd(cfg, build.Fingerprint),
		newServiceStartCmd(),
		newServiceStopCmd(cfg),
		newServiceRestartCmd(cfg),
	)
	return cmd
}

// newServiceStatusCmd's fingerprint is this CLI's build fingerprint.
func newServiceStatusCmd(cfg identity.Config, fingerprint string) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show whether the devm service is running",
		// kardianos's Status() shells to `launchctl list <label>` with no
		// domain prefix, which queries the current user's domain. The
		// devm daemon lives in system/ (LaunchDaemon in
		// /Library/LaunchDaemons/), so that lookup always fails and
		// Status returns StatusStopped against a live daemon — the exact
		// bug the field report caught. orchestrator.ProbeDaemon does the
		// right thing: /health over the unix socket for Running, then
		// `launchctl print system/<label>` for Installed. Delegate.
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			d := orchestrator.ProbeDaemon(cmd.Context(), cfg, fingerprint)
			switch {
			case d.Running:
				fmt.Println("running")
			case d.Installed:
				fmt.Println("stopped")
			default:
				fmt.Println("not installed")
			}
			return nil
		},
	}
}

// runKardianosUnderSudo shells out to `sudo devm _kardianos <verb>`
// as a single child process — one Touch ID prompt per call.
func runKardianosUnderSudo(verb string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate executable: %w", err)
	}
	c := exec.Command("sudo", exe, "_kardianos", verb)
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	c.Stdin = os.Stdin
	return c.Run()
}

func newServiceStartCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "start",
		Short: "Start the devm service (sudo internal)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			return runKardianosUnderSudo("start")
		},
	}
}

func newServiceStopCmd(cfg identity.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop the devm service (sudo internal)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			if err := refuseIfBusy(cmd.Context(), cfg); err != nil {
				return err
			}
			return stopServiceFn()
		},
	}
}

// stopServiceFn is `devm service stop`'s launchctl bootout; a test
// replaces it.
var stopServiceFn = func() error { return runKardianosUnderSudo("stop") }

// startStatusError is a failure to ask the daemon which starts are
// running.
type startStatusError struct{ Err error }

func (e *startStatusError) Error() string {
	return fmt.Sprintf("ask the daemon which starts are running: %v", e.Err)
}

func (e *startStatusError) Unwrap() error { return e.Err }

// refuseIfBusy refuses a command that stops or replaces ident's daemon
// while it runs a start or a stop, which the daemon's restart would cut
// short. With no daemon listening nothing can be running.
func refuseIfBusy(ctx context.Context, ident identity.Config) error {
	busy, err := client.New(ident).ProjectsBusy(ctx)
	var down *client.DaemonDownError
	if errors.As(err, &down) {
		return nil
	}
	if err != nil {
		return &startStatusError{Err: err}
	}
	if starting := busy.GetStarting(); len(starting) > 0 {
		return fmt.Errorf("a start is running for %s; wait for it to finish or run `devm stop` in that project, then retry", starting[0])
	}
	if stopping := busy.GetStopping(); len(stopping) > 0 {
		return fmt.Errorf("a stop or teardown is running for %s; wait for it to finish, then retry", stopping[0])
	}
	return nil
}

func newServiceRestartCmd(cfg identity.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "restart",
		Short: "Restart the devm service (sudo internal) and wait until it serves",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			if err := refuseIfBusy(cmd.Context(), cfg); err != nil {
				return err
			}
			if err := restartServiceFn(); err != nil {
				return err
			}
			return waitDaemonServing(cmd.Context(), cfg, client.New(cfg), restartServeTimeout, 100*time.Millisecond)
		},
	}
}

// restartServiceFn is `devm service restart`'s launchctl bootout and
// bootstrap; a test replaces it.
var restartServiceFn = func() error { return runKardianosUnderSudo("restart") }

// restartServeTimeout bounds how long `devm service restart` waits for
// the new daemon to answer: it serves only after its startup adoption
// pass, which stops the previous mutagen daemon (up to its 10 s stop
// grace) among other steps.
var restartServeTimeout = 60 * time.Second

// healthChecker is the part of *client.Client waitDaemonServing uses.
type healthChecker interface {
	Health(ctx context.Context) error
}

// waitDaemonServing polls c, cfg's daemon, every interval until its
// /health answers, failing once timeout passes. The bootout before it
// waits for the old daemon to exit, so an answer comes from the new one.
func waitDaemonServing(ctx context.Context, cfg identity.Config, c healthChecker, timeout, interval time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := c.Health(pctx)
		cancel()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			_, errLog := cfg.DaemonLaunchdLogs("~")
			return fmt.Errorf("the devm service was restarted but did not answer /health within %s: %w; see %s", timeout, err, errLog)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// launchctlRunner abstracts a single `launchctl <args...>` invocation
// (combined stdout+stderr, plus the process error — the same contract
// as exec.Cmd.CombinedOutput). Injectable for testing retry behavior
// without spawning real launchctl; nil means "use the real binary".
//
// Same shape as resolveInstallUser's injectable lookup func, for the
// same reason: lets tests drive the retry loop deterministically.
type launchctlRunner func(args ...string) (output string, err error)

// runLaunchctl is the production launchctlRunner.
func runLaunchctl(args ...string) (string, error) {
	out, err := exec.Command("launchctl", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// launchdBootstrapBackoff is the wait before each retry attempt (the
// first attempt is immediate). Six attempts totalling ~15s: the
// transient EIO after a bootout can persist for that long when the
// previous daemon's children (helper, subprocesses) are still
// shutting down. The old three-attempt / ~2s schedule was observed
// exhausting on real installs where the previous daemon had been
// running for hours.
var launchdBootstrapBackoff = []time.Duration{
	0,
	500 * time.Millisecond,
	1500 * time.Millisecond,
	3 * time.Second,
	5 * time.Second,
	5 * time.Second,
}

// isTransientLaunchdError reports whether launchctl's combined output
// indicates the transient EIO race rather than a real failure.
// Observed reliably in the window right after `launchctl bootout` +
// `rm` of a label's plist: launchd's internal registration cleanup
// can lag the shell command's exit, so an immediate `bootstrap` on
// the same label returns "Bootstrap failed: 5: Input/output error"
// even though nothing is actually wrong. A retry a moment later
// invariably succeeds with no code change in between.
func isTransientLaunchdError(output string) bool {
	return strings.Contains(output, "5: Input/output error") ||
		strings.Contains(output, "Bootstrap failed: 5")
}

// launchdBootstrapPlist loads plist into the system domain via
// `launchctl bootstrap system`. Thin wrapper around
// launchdBootstrapPlistInto — the menu-bar app's gui-domain bootstrap
// uses the same helper with `gui/<uid>` as target.
func launchdBootstrapPlist(plist string, run launchctlRunner) error {
	return launchdBootstrapPlistInto("system", plist, run)
}

// launchdBootstrapPlistInto loads plist into the launchd `target`
// domain (e.g. `system` for LaunchDaemons, `gui/<uid>` for
// LaunchAgents), retrying on isTransientLaunchdError per
// launchdBootstrapBackoff. Non-transient errors return immediately
// without retrying. run is injectable for testing; nil uses
// runLaunchctl.
//
// A single-shape retry-and-diagnostic policy for every domain: same
// backoff, same transient-detection, same `stderr in the error`
// wrapping. Adding a third target should just pass it here.
func launchdBootstrapPlistInto(target, plist string, run launchctlRunner) error {
	if run == nil {
		run = runLaunchctl
	}
	var lastErr error
	for i, backoff := range launchdBootstrapBackoff {
		if i > 0 {
			time.Sleep(backoff)
		}
		outStr, err := run("bootstrap", target, plist)
		if err == nil {
			return nil
		}
		lastErr = fmt.Errorf("launchctl bootstrap %s %s: %v: %s", target, plist, err, outStr)
		if !isTransientLaunchdError(outStr) {
			return lastErr
		}
	}
	return fmt.Errorf("launchctl bootstrap failed after retries: %w", lastErr)
}

// launchdBootstrap loads cfg's daemon plist via modern `launchctl
// bootstrap`. Replacement for kardianos's Start (`launchctl load` —
// deprecated on modern macOS, fails with "Load failed: 5:
// Input/output error").
func launchdBootstrap(cfg identity.Config) error {
	return launchdBootstrapPlist(cfg.LaunchdPlistDaemon(), nil)
}

// launchdBootout deregisters + SIGTERMs cfg's service via modern
// `launchctl bootout`. Replacement for kardianos's Stop (`launchctl
// unload` — deprecated, leaves KeepAlive daemons alive).
func launchdBootout(cfg identity.Config) error {
	target := cfg.LaunchdTargetDaemon()
	out, err := exec.Command("launchctl", "bootout", target).CombinedOutput()
	if err != nil {
		return fmt.Errorf("launchctl bootout %s: %v: %s", target, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func newKardianosCmd(cfg identity.Config, build wire.Build) *cobra.Command {
	cmd := &cobra.Command{
		Use:    "_kardianos",
		Short:  "Internal kardianos adapters (not user-facing)",
		Hidden: true,
	}
	cmd.AddCommand(
		&cobra.Command{
			Use:    "install",
			Short:  "[internal] kardianos svc.Install() under sudo",
			Hidden: true,
			RunE: func(cmd *cobra.Command, args []string) error {
				cmd.SilenceUsage = true
				svc, err := newKardianosService(cfg, build)
				if err != nil {
					return err
				}
				// Called only from runPrivilegedInstall's sudo script, which
				// has already bootout'd any prior daemon and removed the plist.
				// Install (writes plist) + bootstrap (loads it) unconditionally.
				if err := svc.Install(); err != nil {
					return fmt.Errorf("svc.Install: %w", err)
				}
				return launchdBootstrap(cfg)
			},
		},
		&cobra.Command{
			Use:    "uninstall",
			Short:  "[internal] kardianos svc.Uninstall() under sudo",
			Hidden: true,
			RunE: func(cmd *cobra.Command, args []string) error {
				cmd.SilenceUsage = true
				svc, err := newKardianosService(cfg, build)
				if err != nil {
					return err
				}
				st, _ := svc.Status()
				if st == service.StatusUnknown {
					return nil
				}
				_ = launchdBootout(cfg)
				return svc.Uninstall()
			},
		},
		&cobra.Command{
			Use:    "start",
			Short:  "[internal] launchctl bootstrap under sudo",
			Hidden: true,
			RunE: func(cmd *cobra.Command, args []string) error {
				cmd.SilenceUsage = true
				return launchdBootstrap(cfg)
			},
		},
		&cobra.Command{
			Use:    "stop",
			Short:  "[internal] launchctl bootout under sudo",
			Hidden: true,
			RunE: func(cmd *cobra.Command, args []string) error {
				cmd.SilenceUsage = true
				return launchdBootout(cfg)
			},
		},
		&cobra.Command{
			Use:    "restart",
			Short:  "[internal] launchctl bootout+bootstrap under sudo",
			Hidden: true,
			RunE: func(cmd *cobra.Command, args []string) error {
				cmd.SilenceUsage = true
				// bootout may error if the service isn't loaded — that's fine,
				// bootstrap will bring it up either way.
				_ = launchdBootout(cfg)
				return launchdBootstrap(cfg)
			},
		},
		// bootstrap-helper loads the devm-helper's plist via
		// launchdBootstrapPlist (retry-capable). Invoked by
		// buildInstallScript from inside the sudo'd install script, right
		// after that script has bootout'd any prior helper — the same
		// transient-EIO window launchdBootstrap guards against for the
		// main daemon, so the helper gets the same retry rather than a
		// bare `launchctl bootstrap` line with no way to recover from it.
		&cobra.Command{
			Use:    "bootstrap-helper",
			Short:  "[internal] launchctl bootstrap for devm-helper under sudo",
			Hidden: true,
			RunE: func(cmd *cobra.Command, args []string) error {
				cmd.SilenceUsage = true
				return launchdBootstrapPlist(cfg.LaunchdPlistHelper(), nil)
			},
		},
	)
	return cmd
}

// Commands returns serve, install, uninstall, upgrade, service and
// _kardianos for the CLI's root command to add. cfg is the install
// they act on; build is this binary's, which the daemon it serves
// reports and which install and upgrade compare against what is
// running or released.
func Commands(cfg identity.Config, build wire.Build) []*cobra.Command {
	return []*cobra.Command{
		newServeCmd(cfg, build),
		newInstallCmd(cfg, build),
		newUninstallCmd(cfg),
		newUpgradeCmd(cfg, build),
		newServiceCmd(cfg, build),
		newKardianosCmd(cfg, build),
	}
}

package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/termsafe"
	"github.com/mdubb86/devm/internal/wire"

	"github.com/spf13/cobra"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/installer"
	"github.com/mdubb86/devm/internal/release"
)

// cfg is this binary's compiled-in daemon identity (prod vs. e2e),
// loaded once at package init via the -X identity.Profile ldflag. The
// same value is handed to the installer's commands, so `devm serve`
// runs the daemon on the identity this CLI talks to: socket paths,
// TLD, pool range, etc.
//
// Some command handlers also load a per-project schema.Config from
// devm.yaml and bind it to a local `cfg` — that local shadows this
// package var for the rest of the enclosing scope. Those handlers
// capture this package cfg into a local `ident` before loading the
// project config, so both remain reachable under distinct names.
var cfg = identity.Load()

// ExitDaemonDrift is the exit code `devm status` uses when the daemon
// Fingerprint doesn't match the CLI's. Scripts can distinguish drift
// from generic failure (`if [ $? -eq 3 ]; then devm install; fi`).
// Only `devm status` uses this code — daemon-touching commands that
// fail fast on drift via requireDaemonInSync return a normal error
// and the CLI exits 1.
const ExitDaemonDrift = 3

// ExitReconcileRequired is the exit code `devm status` (project-scoped
// or --all) uses when a shown project's iron-proxy is MISSING or
// STALE — an actionable signal that `devm reconcile` will fix.
// Distinct from ExitDaemonDrift: this is per-project sandbox drift,
// not a daemon-binary mismatch. Action commands (shell/stop/teardown)
// don't use this code — they warn and proceed (exit 0); `devm status`
// is the read-only probe that keys scripts off the exit code.
const ExitReconcileRequired = 4

// nudgeForCommand fires the "newer version available" check before
// the named subcommands. Suppressions (DEVM_NO_UPDATE_CHECK, CI,
// brew, dev builds) live inside MaybeNudge. Cache means most calls
// are ~1ms with no network.
var nudgeForCommand = map[string]struct{}{
	"approve":   {},
	"shell":     {},
	"start":     {},
	"exec":      {},
	"reconcile": {},
	"stop":      {},
	"status":    {},
}

// Build-time injected via -ldflags. Default values are used during
// `go run` / development; goreleaser overrides them on release builds.
//
// Fingerprint is a random per-build stamp — set via
// `-ldflags "-X main.Fingerprint=<random>"` at every `go build`
// invocation. It's how the CLI and the daemon prove they were
// compiled from the same binary: two processes that share the same
// Fingerprint were built together; different Fingerprints mean the
// on-disk binary has been rebuilt since the daemon last started, so
// the API contract between them is not guaranteed.
var (
	Version     = "dev"
	Commit      = "none"
	Date        = "unknown"
	Fingerprint = "dev"
)

var rootCmd = &cobra.Command{
	Use:   "devm",
	Short: "Mac+VM dev sandbox tool",
	// SilenceErrors: we print the error ourselves in main() so cobra's
	// default "Error: ..." prefix doesn't double up.
	//
	// SilenceUsage is intentionally left at its default (false). That
	// way cobra still prints --help on REAL usage errors (bad flag,
	// missing required arg, unknown subcommand) — those fire before
	// RunE runs. Each RunE handler flips SilenceUsage=true on its own
	// command at the top, so once we're past arg validation, runtime
	// errors don't trigger the help dump.
	SilenceErrors: true,
	PersistentPreRun: func(cmd *cobra.Command, args []string) {
		if _, ok := nudgeForCommand[cmd.Name()]; ok {
			release.MaybeNudge(
				cmd.Context(),
				os.Stderr,
				Version,
				release.LatestVersion,
				release.DefaultBrewLister(),
			)
		}
	},
}

func main() {
	// A closed pipe on stdout or stderr fails the write instead of
	// killing devm, for every command and the daemon devm serve runs.
	signal.Ignore(syscall.SIGPIPE)

	installer.RunSoftnetIfInvoked(cfg, os.Args[0])

	rootCmd.AddCommand(installer.Commands(cfg, wire.Build{
		Version: Version, Commit: Commit, Date: Date, Fingerprint: Fingerprint,
		BinaryPath: release.SelfPath(),
	})...)

	// The CLI's log lines carry errors that relay the guest's text.
	log.SetOutput(termsafe.Writer(os.Stderr))
	if err := rootCmd.Execute(); err != nil {
		printError(os.Stderr, err)
		os.Exit(1)
	}
}

// printError prints a command's error. Errors relay text the guest
// wrote (its stderr, a git message), so control and escape characters
// are shown, not acted on.
func printError(w io.Writer, err error) {
	fmt.Fprintln(w, termsafe.String(err.Error()))
}

// requireDaemonInSync verifies the running daemon was built from the
// same source as this CLI. Daemon-touching commands (shell, start,
// exec, stop, reconcile, teardown, denials) call this
// at the top of their RunE to fail fast — the CLI/daemon share a Go
// API surface that isn't versioned, so a mismatched pair can produce
// silent corruption or confusing errors deep in a command.
//
// Returns nil (proceed) when:
//   - the daemon is unreachable (a "daemon down" error will surface
//     naturally when the command tries to call it);
//   - either side's Fingerprint is empty (an older CLI or daemon that
//     doesn't carry the field — best we can do is trust);
//   - Fingerprints match.
//
// On mismatch, returns an actionable error naming both binaries and
// pointing at the recovery command. Commands that don't touch the
// daemon (skills, version) don't call this — they work regardless of
// daemon state.
func requireDaemonInSync(ctx context.Context) error {
	return daemonInSync(ctx, cfg)
}

// daemonInSync is requireDaemonInSync for ident's daemon.
func daemonInSync(ctx context.Context, ident identity.Config) error {
	daemon, err := client.New(ident).BuildInfo(ctx)
	if err != nil {
		return nil
	}
	return checkDaemonBuild(daemon)
}

// checkDaemonBuild returns *daemonOutOfSyncError when daemon was built
// from other source than this CLI.
func checkDaemonBuild(daemon wire.Build) error {
	if daemon.Fingerprint == "" || Fingerprint == "" || daemon.Fingerprint == Fingerprint {
		return nil
	}
	return &daemonOutOfSyncError{daemon: daemon}
}

// daemonOutOfSyncError is a daemon built from other source than this
// CLI: what it answers may not be what this CLI expects.
type daemonOutOfSyncError struct{ daemon wire.Build }

func (e *daemonOutOfSyncError) Error() string {
	return fmt.Sprintf(
		"devm daemon is out of sync with this CLI — API compatibility not guaranteed.\n"+
			"  daemon: %s (fingerprint %s)\n"+
			"  CLI:    %s (fingerprint %s)\n"+
			"Recovery: `devm install`",
		e.daemon.BinaryPath, e.daemon.Fingerprint, release.SelfPath(), Fingerprint,
	)
}

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"

	"github.com/spf13/cobra"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/status"
	"github.com/mdubb86/devm/internal/wire"
)

var shellCmd = &cobra.Command{
	Use:   "shell [-- COMMAND...]",
	Short: "Attach a shell to a running sandbox (warm attach only)",
	Long: `Attaches an interactive shell to the running, provisioned sandbox
for this project. Does NOT start or provision a stopped sandbox — for
that, run ` + "`devm start`" + ` first, then ` + "`devm shell`" + `.

If the project is not fully started, or its start is still running,
prints a clear error and exits non-zero. This is the intentional
split: the approve gate refuses at the single point that reads
devm.yaml, and
` + "`devm shell`" + ` should never accidentally cold-start.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		cmdName := "bash"
		var cmdArgs []string
		if len(args) > 0 {
			cmdName = args[0]
			cmdArgs = args[1:]
		}

		return attach(cmd.Context(), cmdName, cmdArgs)
	},
}

// attach replaces the CLI with ssh running cmdName with cmdArgs in the
// project's running, provisioned sandbox, attached to this terminal, so
// signals, the terminal and the exit code are ssh's (255 when ssh
// itself fails). It never does start work: the host refuses the attach
// while the project's start runs, and for a project not fully started,
// and its text is the error.
func attach(ctx context.Context, cmdName string, cmdArgs []string) error {
	ident := cfg // capture package identity cfg before it's shadowed below
	project, err := handshakeProject(ctx, ident)
	if err != nil {
		return err
	}
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		return fmt.Errorf("find ssh, which devm shell and devm exec run: %w", err)
	}
	stdin, err := classifyStdin(os.Stdin)
	if err != nil {
		return err
	}
	env, sendEnv := sshEnv(os.Environ())
	remote := remoteCommand(captureHostTerminfo(), cmdName, cmdArgs)

	target, err := attachProject(ident, project.Name)
	if err != nil {
		// A refusal is the host's text alone, with no status line.
		return err
	}
	reporter := status.New(os.Stderr)
	reporter.Step("attaching to running vm", false)
	reporter.Step("ready", false)
	reporter.Stop()
	reporter.Clear()

	argv := sshArgv(target.SSHConfigPath, target.HostAlias, stdin, sendEnv, remote)
	if err := execSSH(sshPath, argv, env); err != nil {
		return fmt.Errorf("run ssh: %w", err)
	}
	return nil
}

// attachProject asks the host to attach to project, for ssh to it. A
// Ctrl-C while it waits prints "aborted" and exits 130; once it
// returns, a Ctrl-C is ssh's to handle, or ends the CLI before ssh
// starts.
func attachProject(ident identity.Config, project string) (*wire.AttachTarget, error) {
	sigCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stopSignals()
	target, err := client.New(ident).AttachProject(sigCtx, project)
	// The request's error carries the context's cause ("interrupt
	// signal received"), not context.Canceled, so ask the context.
	if err != nil && sigCtx.Err() != nil {
		fmt.Fprintln(os.Stderr, "aborted")
		os.Exit(130)
	}
	return target, err
}

// stripLeadingDashDash removes a leading "--" from args. With
// DisableFlagParsing: true, cobra passes the standard end-of-flags
// marker through as a literal arg; strip it so the guest command
// (args[0] after strip) isn't "--".
func stripLeadingDashDash(args []string) []string {
	if len(args) > 0 && args[0] == "--" {
		return args[1:]
	}
	return args
}

// handleExecHelpFlag prints usage and returns true when args is
// exactly {"--help"} or {"-h"} — the shape a user would type to
// request help. Any other shape (e.g. `--help extra` or `-h extra`)
// is passed through: the user might genuinely be running a guest
// command called "--help" or "-h", or passing --help/-h to a guest
// tool.
func handleExecHelpFlag(args []string, cmd *cobra.Command) bool {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		_ = cmd.Help()
		return true
	}
	return false
}

var execCmd = &cobra.Command{
	Use:   "exec [--] COMMAND [ARGS...]",
	Short: "Run a one-shot command inside a running sandbox",
	Long: `Runs COMMAND inside the sandbox with the project env sourced and cwd
set to the workspace directory. Returns COMMAND's exit code directly —
designed for scripts and CI.

Requires the project to be fully started: exec refuses while its start
is running, and refuses a project not started. This matches the ` + "`docker exec`" + ` / ` + "`kubectl exec`" + `
convention — bring the sandbox up with ` + "`devm start`" + ` first, then
exec into it.

TTY/PTY handling is auto-detected from the caller's stdin:
  - stdin is a terminal → PTY allocated (so ` + "`devm exec bash`" + ` acts
    like an interactive shell).
  - stdin is piped/redirected → passed through to COMMAND as plain
    pipes (` + "`echo hi | devm exec cat`" + ` prints hi), exit code forwarded.
  - stdin is /dev/null → COMMAND gets no stdin.`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		if handleExecHelpFlag(args, cmd) {
			return nil
		}
		args = stripLeadingDashDash(args)
		if len(args) == 0 {
			return fmt.Errorf("exec requires a COMMAND — see `devm exec --help`")
		}
		return attach(cmd.Context(), args[0], args[1:])
	},
	// Don't try to parse flags in the exec'd command's argv — e.g.
	// `devm exec ls -la` must pass -la to ls, not to devm.
	DisableFlagParsing: true,
}

func init() {
	rootCmd.AddCommand(shellCmd)
	rootCmd.AddCommand(execCmd)
}

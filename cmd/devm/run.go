package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"

	"github.com/spf13/cobra"
)

var runCmd = &cobra.Command{
	Use:   "run <fn> [args...]",
	Short: "Run an approved devm.sh function on the Mac host",
	Long: `Run a function from the project's approved devm.sh / devm.me.sh on the
Mac host, with $DEVM_SIDE=host set so scripts can branch on the side
they are running on.

Only approved code runs: devm.yaml, devm.me.yaml, devm.sh and devm.me.sh
must match what was last approved, or the run is refused until
` + "`devm approve`" + `. The functions, env and path come from the approved
copies. Needs the devm daemon, which holds the approval.`,
	Args: cobra.MinimumNArgs(1),
	// DisableFlagParsing passes dash-prefixed args straight through to
	// the user's function (devm run build --debug). Cobra's own flag
	// parser would otherwise claim them. We special-case -h/--help below
	// to keep the standard help affordance working.
	DisableFlagParsing: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		if args[0] == "-h" || args[0] == "--help" {
			return cmd.Help()
		}
		if err := requireDaemonInSync(cmd.Context()); err != nil {
			return err
		}
		resolved, err := resolveProject(cfg)
		if err != nil {
			return err
		}
		rc, err := runProjectFunction(cmd.Context(), cfg, resolved, args[0], args[1:])
		if err != nil {
			return err
		}
		// Preserve bash's exit code (including signal-death codes).
		// cobra's default error handler would map any returned error to
		// exit 1; os.Exit keeps shell chains like
		// `devm run build && devm run deploy` short-circuiting correctly.
		if rc != 0 {
			os.Exit(rc)
		}
		return nil
	},
}

// runProjectFunction runs fn from project's approved config files,
// which the daemon hands over only when the files in the project folder
// match them. It returns the function's exit code.
func runProjectFunction(ctx context.Context, ident identity.Config, project LocalProject, fn string, fnArgs []string) (int, error) {
	dir, err := os.MkdirTemp("", "devm-run-")
	if err != nil {
		return 0, fmt.Errorf("approved scripts dir: %w", err)
	}
	defer os.RemoveAll(dir)
	run, err := client.New(ident).RunFunction(ctx, &hostv1.RunFunctionRequest{
		Project: project.Name, Function: fn, MacCwd: project.MacCwd,
	}, printWaiting)
	if err != nil {
		return 0, err
	}
	return runApprovedFunction(run, dir, fnArgs)
}

// runApprovedFunction runs what the daemon handed over with bash: the
// approved devm.sh and devm.me.sh are written to dir, a private temp
// dir the script sources them from (its first argument, before the
// function's), so the working copies in the project folder, which the
// guest can rewrite at any time, are never read.
func runApprovedFunction(run *hostv1.RunFunctionResponse, dir string, fnArgs []string) (int, error) {
	for _, f := range run.GetFiles() {
		name := f.GetName()
		if name == "" || name == "." || name == ".." || name != filepath.Base(name) {
			return 0, fmt.Errorf("project/run: the daemon named an approved script %q, which is not a plain file name", name)
		}
		if err := os.WriteFile(filepath.Join(dir, name), f.GetContent(), 0o600); err != nil {
			return 0, fmt.Errorf("write approved %s: %w", name, err)
		}
	}
	return runBash(string(run.GetScript()), append([]string{dir}, fnArgs...))
}

// buildBashArgs produces the argv for `bash -s`. The `--` separator
// ends bash's own option processing, so a leading `-x`/`--flag` in
// fnArgs flows into the script as a positional argument rather than
// being parsed as a bash option.
func buildBashArgs(fnArgs []string) []string {
	return append([]string{"-s", "--"}, fnArgs...)
}

// exitCodeFromExitError returns the shell-style exit code for a child
// process that exited: 128+N when killed by signal N, ExitCode()
// otherwise. os.ProcessState.ExitCode() returns -1 for signal death,
// which os.Exit wraps to 255 on Unix — this function unwraps it so
// SIGINT surfaces as 130, SIGPIPE as 141, etc.
func exitCodeFromExitError(ee *exec.ExitError) int {
	if ws, ok := ee.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ee.ExitCode()
}

// runBash feeds body to bash -s, passing args as its positional args,
// and forwards SIGINT / SIGTERM to the child so Ctrl-C during a
// long-running function reaches it cleanly. Stdin / stdout / stderr are wired through.
// Returns bash's exit code, shell-style (exitCodeFromExitError).
func runBash(body string, args []string) (int, error) {
	bash := exec.Command("bash", buildBashArgs(args)...)
	bash.Stdin = strings.NewReader(body)
	bash.Stdout = os.Stdout
	bash.Stderr = os.Stderr
	// Put bash + any `sleep`-style grandchildren into their own process
	// group so a single kill reaches the whole tree on SIGINT; bash
	// alone signaled with SIGINT does not reliably forward to the
	// grandchild waiting in sleep(3), especially when bash was invoked
	// non-interactively via `-s`.
	bash.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := bash.Start(); err != nil {
		return 0, fmt.Errorf("start bash: %w", err)
	}
	pgid := bash.Process.Pid // same as pgid because Setpgid above

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigs)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case s := <-sigs:
				// Negative pid targets the process group.
				_ = syscall.Kill(-pgid, s.(syscall.Signal))
			case <-done:
				return
			}
		}
	}()

	waitErr := bash.Wait()
	close(done)
	if waitErr == nil {
		return 0, nil
	}
	var ee *exec.ExitError
	if errors.As(waitErr, &ee) {
		return exitCodeFromExitError(ee), nil
	}
	return 0, fmt.Errorf("bash: %w", waitErr)
}

func init() {
	rootCmd.AddCommand(runCmd)
}

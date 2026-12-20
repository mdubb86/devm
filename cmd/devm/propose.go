package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/termsafe"
)

var proposeCmd = &cobra.Command{
	Use:   "propose",
	Short: "Signal that devm.yaml / devm.me.yaml / devm.sh / devm.me.sh have been edited and are ready for review.",
	Long: `Signal to the daemon that one or more project config files were
edited and are ready for review. The daemon scans every proposable
file (devm.yaml, devm.me.yaml, devm.sh, devm.me.sh) against its
last-approved snapshot and records every one that diverged — you
never have to name which file you changed.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		// Fingerprint drift check: without this, a new CLI talking to a
		// stale daemon falls through to the daemon's propose route
		// and surfaces whatever field-level rejection the old daemon
		// produces (e.g. "unknown field: swap" from a pre-swap daemon),
		// which looks like a devm.yaml bug to the user. daemonHandshake
		// catches the drift first and returns the actionable "run
		// `devm install`" error instead. Project name isn't resolved
		// yet; Handshake tolerates empty, and the drift path doesn't
		// look at Proxy either.
		ident := cfg
		if err := daemonHandshake(cmd.Context(), ident, ""); err != nil {
			return err
		}
		reason, _ := cmd.Flags().GetString("reason")
		code := runPropose(cmd.Context(), client.New(ident), reason)
		if code != 0 {
			os.Exit(code)
		}
		return nil
	},
}

func init() {
	rootCmd.AddCommand(proposeCmd)
	proposeCmd.Flags().String("reason", "", "Optional human-readable reason for the change.")
}

// runPropose records a proposal of the cwd's project. Returns: 0 on the
// daemon's answer, which (what was recorded, or that nothing changed)
// goes to stdout; 2 when the project cannot be resolved or the daemon
// refuses the request; 1 when the daemon is not running or fails.
func runPropose(ctx context.Context, c *client.Client, reason string) int {
	var down *client.DaemonDownError
	rp, err := resolveProject(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, termsafe.String(err.Error()))
		if errors.As(err, &down) {
			return 1
		}
		return 2
	}
	answer, err := c.Propose(ctx, rp.Name, rp.MacCwd, gitBranchMac(rp.MacCwd), reason)
	var refusal *client.HostRefusal
	switch {
	case errors.As(err, &refusal):
		// The daemon's refusal can quote the config files the guest
		// wrote, shown as in the approve diff.
		fmt.Fprintf(os.Stderr, "propose: %s\n", termsafe.ASCII(refusal.Text))
		return 2
	case err != nil:
		fmt.Fprintf(os.Stderr, "propose: %s\n", termsafe.ASCII(err.Error()))
		return 1
	}
	fmt.Fprint(os.Stdout, termsafe.String(answer))
	return 0
}

// gitBranchMac gets the current branch name via git symbolic-ref.
// Returns empty string if git fails (detached HEAD, no git, etc).
func gitBranchMac(cwd string) string {
	out, err := exec.Command("git", "-C", cwd, "symbolic-ref", "--short", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

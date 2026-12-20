package main

import (
	"github.com/spf13/cobra"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

var teardownYes bool

// teardownSkipSnapshot bypasses the on_teardown lifecycle snapshot
// block for one run. The escape hatch when a captures-failing teardown
// must still proceed (e.g. backup hook is temporarily broken but the
// operator wants the VM gone).
var teardownSkipSnapshot bool

var teardownCmd = &cobra.Command{
	Use:   "teardown",
	Short: "Destroy the VM entirely (deletes disk)",
	Long: `Stops the project VM and deletes its disk image. All installed
state is lost. The workspace volume is preserved; a fresh devm start
will re-run install/startup. A start that is running is cancelled
first.

Prompts on a terminal; refuses non-interactively unless --yes (-y)
is passed.

Ctrl-C stops the teardown after the step it is on; run devm teardown
again to finish it. A second Ctrl-C stops waiting.

Works when devm.yaml no longer loads, as long as its project.name is
readable. The on_teardown snapshots taken are those of the config last
applied to the sandbox, not the working copy.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		ident := cfg // capture package identity cfg before it's shadowed below
		resolved, err := handshakeProject(cmd.Context(), ident)
		if err != nil {
			return err
		}
		return stopAndExit(cmd.Context(), ident, stopCommand{name: "teardown"}, &hostv1.StopProjectRequest{
			Project:      resolved.Name,
			Destroy:      true,
			DropRoutes:   true,
			SkipSnapshot: teardownSkipSnapshot,
		}, func() (bool, error) {
			return confirmDestructive("Tear down VM "+resolved.Name+"?", teardownYes)
		})
	},
}

func init() {
	teardownCmd.Flags().BoolVarP(&teardownYes, "yes", "y", false, "Run without the interactive confirmation prompt")
	teardownCmd.Flags().BoolVar(&teardownSkipSnapshot, "skip-snapshot", false, "skip lifecycle snapshots for this run")
	rootCmd.AddCommand(teardownCmd)
}

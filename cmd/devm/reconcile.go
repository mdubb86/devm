package main

import (
	"context"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/orchestrator"
	"github.com/mdubb86/devm/internal/termsafe"
)

var (
	reconcileYes          bool
	reconcileJSON         bool
	reconcileSkipSnapshot bool
)

// runReconcileFn is the test seam for the daemon's reconcile of a
// project: reconcile_test.go swaps it to answer with a canned response.
var runReconcileFn = func(ctx context.Context, ident identity.Config, project LocalProject) (*hostv1.ReconcileProjectResponse, error) {
	return client.New(ident).ReconcileProject(ctx, &hostv1.ReconcileProjectRequest{Project: project.Name, MacCwd: project.MacCwd})
}

var reconcileCmd = &cobra.Command{
	Use:   "reconcile",
	Short: "Diff devm.yaml against the running sandbox's daemon-side state; apply live changes or prompt for recreate",
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		if err := requireDaemonInSync(cmd.Context()); err != nil {
			return err
		}
		ident := cfg // capture package identity cfg before it's shadowed below
		project, err := resolveProject(ident)
		if err != nil {
			return err
		}
		res, err := runReconcileFn(cmd.Context(), ident, project)
		if err != nil {
			return err
		}
		printWarnings(res.GetWarnings())
		if reconcileJSON {
			fmt.Println(orchestrator.FormatReconcileJSON(res))
		} else {
			fmt.Print(orchestrator.FormatReconcileText(project.Name, res))
		}
		if res.RecreateReason == nil {
			return nil
		}

		// Recreate-required path: on approval, the stop or teardown that
		// `devm stop` / `devm teardown` run, then the start `devm start`
		// runs. The stop drops the project's user routes with its IP and,
		// without DropRoutes, keeps its reserved ones; the start installs
		// the approved config's routes again.
		plan, err := planRecreate(res.GetRecreateReason())
		if err != nil {
			return err
		}
		recreate := stopCommand{name: "reconcile", failurePrefix: fmt.Sprintf("recreate (%s): ", plan.flavor)}
		err = stopAndExit(cmd.Context(), ident, recreate, &hostv1.StopProjectRequest{
			Project:      project.Name,
			Destroy:      plan.destroy,
			SkipSnapshot: reconcileSkipSnapshot,
		}, func() (bool, error) {
			return confirmDestructive(plan.prompt, reconcileYes)
		})
		if err != nil {
			return err
		}

		return startAndExit(cmd.Context(), ident, project)
	},
}

// recreatePlan is how reconcile carries out the recreate a reason asks
// for.
type recreatePlan struct {
	// flavor names it in a failure: "restart" or "teardown".
	flavor string
	// destroy deletes the VM's disk.
	destroy bool
	// prompt names what approval will do.
	prompt string
}

// planRecreate is the recreate reason asks for: a restart keeps the
// VM's disk, a teardown deletes it.
func planRecreate(reason hostv1.RecreateReason) (recreatePlan, error) {
	switch reason {
	case hostv1.RecreateReason_RECREATE_REASON_RESTART:
		return recreatePlan{flavor: "restart", prompt: "restart required — proceed?"}, nil
	case hostv1.RecreateReason_RECREATE_REASON_TEARDOWN:
		return recreatePlan{flavor: "teardown", destroy: true, prompt: "recreate required — proceed?"}, nil
	}
	return recreatePlan{}, fmt.Errorf("reconcile: the daemon asked for a recreate of unknown kind %s", reason)
}

// printWarnings shows the warnings the daemon returned with a reconcile:
// failures the user fixes that did not fail it. They can carry text the
// guest wrote, so control and escape characters are shown, not acted on.
func printWarnings(warnings []string) {
	w := termsafe.Writer(os.Stderr)
	for _, warning := range warnings {
		fmt.Fprintf(w, "warning: %s\n", warning)
	}
}

func init() {
	reconcileCmd.Flags().BoolVarP(&reconcileYes, "yes", "y", false, "Skip the restart/recreate confirmation prompt")
	reconcileCmd.Flags().BoolVar(&reconcileJSON, "json", false, "Emit JSON output")
	reconcileCmd.Flags().BoolVar(&reconcileSkipSnapshot, "skip-snapshot", false, "skip lifecycle snapshots for this run")
	rootCmd.AddCommand(reconcileCmd)
}

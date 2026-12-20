package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/orchestrator"
	"github.com/mdubb86/devm/internal/wire"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"
)

var (
	statusJSON bool
	statusAll  bool
)

var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show daemon status, plus sandbox state when run inside a project",
	Long: `Reports whether the devm daemon is running, where its binary lives,
and whether that binary matches this CLI (Fingerprint check). When
run inside a project (devm.yaml present), also reports sandbox VM
state, sessions, approved changes the VM does not have yet, which
config files differ from the approval, routing, DNS, CA, and
reverse-proxy readiness, and the project's start: the step a running
start is on, or how the last start failed or that it was cancelled.

With --all, reports a table summarizing every project the daemon
knows about instead — one row per project with VM state, iron-proxy
health, and whether reconcile is required. A project whose start is
running shows (starting) after its VM state; one whose last start
failed shows (start failed). Works from any directory; ignores
cwd/project.

Exits with code 3 when the daemon binary's Fingerprint differs from
this CLI's — an actionable signal that ` + "`devm install`" + ` will fix.
Exits with code 4 when the current project's VM is running and its
iron-proxy is MISSING or STALE — an actionable signal that ` + "`devm reconcile`" + ` will
fix. A stopped VM has no iron-proxy by design and never triggers this
exit code.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true

		if statusAll {
			c := client.New(cfg)
			rows, err := c.StatusAll(cmd.Context())
			if err != nil {
				return fmt.Errorf("daemon unreachable: %w", err)
			}
			if statusJSON {
				fmt.Println(orchestrator.FormatStatusAllJSON(rows))
			} else {
				orchestrator.UseColor = os.Getenv("NO_COLOR") == "" && isTerminal(os.Stdout)
				fmt.Print(orchestrator.FormatStatusAllText(rows))
			}
			if anyProjectNeedsReconcile(rows) {
				os.Exit(ExitReconcileRequired)
			}
			// Deliberately returns here without the ExitDaemonDrift check
			// below: --all is a cross-project daemon RPC (StatusAll), not
			// the per-project fingerprint probe that project-scoped status
			// performs via RunStatus.
			return nil
		}

		ident := cfg // capture package identity cfg before it's shadowed below

		res, err := projectStatus(cmd.Context(), ident)
		if err != nil {
			return err
		}

		if statusJSON {
			fmt.Println(orchestrator.FormatStatusJSON(res))
		} else {
			orchestrator.UseColor = os.Getenv("NO_COLOR") == "" && isTerminal(os.Stdout)
			fmt.Print(orchestrator.FormatStatusText(res))
		}

		// Drift is an exit-3 condition — actionable ("run devm install")
		// distinct from generic status failure. Daemon-touching commands
		// fail fast on drift via requireDaemonInSync; `devm status` is
		// the read-only probe and shouldn't fail — it renders the
		// mismatch in its output (red MISMATCH marker) and exits 3 so
		// scripts can key off the code.
		if res.Daemon.Fingerprint != "" && !res.Daemon.FingerprintMatchesCLI {
			os.Exit(ExitDaemonDrift)
		}

		// Reconcile-required is an exit-4 condition: the project's
		// iron-proxy is MISSING/STALE. Status only reports, as for drift
		// above: the daemon heals a dead iron-proxy itself, and `devm
		// reconcile` heals what it cannot.
		if res.ProxyHealth != nil && res.ProxyHealth.Status != wire.ProxyOK {
			os.Exit(ExitReconcileRequired)
		}
		return nil
	},
}

// anyProjectNeedsReconcile reports whether any row's iron-proxy is
// unhealthy on a running VM — the same condition FormatStatusAllText
// marks "required" in the RECONCILE column. Stopped VMs are excluded:
// their iron-proxy state isn't actionable until the VM comes back up.
func anyProjectNeedsReconcile(rows []wire.ProjectStatus) bool {
	for _, r := range rows {
		if r.VMRunning && r.Proxy.Status != wire.ProxyOK {
			return true
		}
	}
	return false
}

func init() {
	statusCmd.Flags().BoolVar(&statusJSON, "json", false, "Emit JSON output")
	statusCmd.Flags().BoolVar(&statusAll, "all", false, "Show a cross-project status table instead of the current project's status")
	rootCmd.AddCommand(statusCmd)
}

// projectStatus collects the status of the cwd's project, or only the
// daemon's outside a project. A daemon out of sync with this CLI gets
// the daemon-only view too, which says so: what it would answer about
// the project may not be what this CLI reads.
func projectStatus(ctx context.Context, ident identity.Config) (orchestrator.StatusResult, error) {
	// skipped is why the project sections are left out; nil when there
	// is no devm.yaml.
	daemonOnly := func(skipped *string) orchestrator.StatusResult {
		return orchestrator.StatusResult{
			HasProject:     false,
			ProjectSkipped: skipped,
			Daemon:         orchestrator.ProbeDaemon(ctx, ident, Fingerprint),
		}
	}
	var outOfSync *daemonOutOfSyncError
	if err := daemonInSync(ctx, ident); errors.As(err, &outOfSync) {
		// Without a devm.yaml there are no project sections whatever
		// the daemon is.
		if !inProjectFolder() {
			return daemonOnly(nil), nil
		}
		return daemonOnly(proto.String("the devm daemon is out of sync with this CLI")), nil
	}
	var down *client.DaemonDownError
	switch project, err := resolveProject(ident); {
	case err == nil:
		// Project mode: full status including sandbox VM, routing,
		// DNS, CA, proxy — plus daemon status via ProbeDaemon.
		return orchestrator.RunStatus(ident, project.Name, project.MacCwd, Fingerprint)
	case errors.Is(err, config.ErrNoConfig):
		// No devm.yaml in cwd or any parent — daemon-only mode.
		return daemonOnly(nil), nil
	case errors.As(err, &down):
		// No daemon to say which project the folder belongs to: report
		// just the daemon probe so `devm status` still says what it can.
		return daemonOnly(proto.String("the devm daemon is not running")), nil
	default:
		// A devm.yaml whose project.name is unreadable, or a folder
		// that belongs to another project: an error the user needs to
		// see.
		return orchestrator.StatusResult{}, err
	}
}

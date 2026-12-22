package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/termsafe"

	"github.com/spf13/cobra"
)

var (
	purgeYes    bool
	purgeDryRun bool
)

var purgeCmd = &cobra.Command{
	Use:   "purge",
	Short: "Delete state accumulated from projects that no longer exist",
	Long: `Asks the devm daemon for the per-project directories
(<projectID>/) under ~/Library/Application Support/devm/, which hold
each project's volume images and snapshots. For each, it checks whether
a tart VM or state file still exists for the project. If neither: the
project is gone and its data is orphaned — a candidate for deletion,
shown with the disk space it takes and, under it, each repo and volume
image it deletes with the space that image uses. A repo's image holds
its checkout, uncommitted and unpushed work included.

Live projects are always skipped, as are projects with a start or stop
running. Only fully-abandoned state gets purged. Needs the daemon
running. Data-losing action, so the default is interactive
confirmation; --yes to skip, --dry-run to preview.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		if err := requireDaemonInSync(cmd.Context()); err != nil {
			return err
		}
		return runPurge(cmd.Context(), client.New(cfg), purgeDryRun, purgeYes, os.Stdout)
	},
}

// runPurge shows the daemon's purge plan, asks, and has the daemon
// delete the candidates.
func runPurge(ctx context.Context, c *client.Client, dryRun, yes bool, out io.Writer) error {
	items, err := c.PurgePlan(ctx)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		fmt.Fprintln(out, "nothing to purge")
		return nil
	}
	var candidates []string
	for _, item := range items {
		if item.Reason != nil {
			fmt.Fprintf(out, "skipped '%s': %s\n", item.GetProject(), item.GetReason())
			continue
		}
		candidates = append(candidates, item.GetProject())
	}
	if len(candidates) == 0 {
		return nil
	}

	verb := "would delete"
	if !dryRun {
		verb = "candidate"
	}
	for _, item := range items {
		if item.Reason != nil {
			continue
		}
		fmt.Fprintf(out, "%s '%s' (%s)\n", verb, item.GetProject(), reportedSize(item.Bytes, item.SizeError))
		if item.ImagesError != nil {
			fmt.Fprintf(out, "  repo and volume images: unknown: %s\n", termsafe.String(item.GetImagesError()))
		}
		for _, img := range item.GetImages() {
			fmt.Fprintf(out, "  image %s (%s used)\n", termsafe.String(img.GetName()), humanBytes(img.GetAllocatedBytes()))
		}
	}
	if dryRun {
		return nil
	}

	ok, err := confirmDestructive("delete?", yes)
	if err != nil {
		return err
	}
	if !ok {
		fmt.Fprintln(out, "cancelled")
		return nil
	}
	purged, err := c.Purge(ctx, candidates)
	if err != nil {
		return err
	}
	for _, p := range purged {
		fmt.Fprintf(out, "deleted '%s'\n", p)
	}
	return nil
}

func init() {
	purgeCmd.Flags().BoolVar(&purgeYes, "yes", false, "Skip confirmation prompt")
	purgeCmd.Flags().BoolVar(&purgeDryRun, "dry-run", false, "Show what would be deleted without doing it")
	rootCmd.AddCommand(purgeCmd)
}

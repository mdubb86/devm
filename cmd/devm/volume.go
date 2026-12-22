package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"text/tabwriter"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/termsafe"
	"github.com/mdubb86/devm/internal/wire"

	"github.com/spf13/cobra"
)

var volumeRmYes bool

var volumeCmd = &cobra.Command{
	Use:   "volume",
	Short: "Manage per-project persistent volumes",
}

var volumeLsCmd = &cobra.Command{
	Use:   "ls",
	Short: "List this project's repos, volumes and orphaned volume images (name, kind, guest path, size, space used, state)",
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		if err := requireDaemonInSync(cmd.Context()); err != nil {
			return err
		}
		project, err := resolveProject(cfg)
		if err != nil {
			return fmt.Errorf("%w (run `devm volume ls` from a project root)", err)
		}
		volumes, err := client.New(cfg).VolumeList(cmd.Context(), project.Name, project.MacCwd, printWaiting)
		if err != nil {
			return err
		}
		return renderVolumes(volumes, os.Stdout)
	},
}

var volumeRmCmd = &cobra.Command{
	Use:   "rm <name>",
	Short: "Delete an orphaned volume image: one no longer declared in devm.yaml",
	Long: `Deletes the image of a repo or volume that devm.yaml no longer
declares, and everything on it. It asks first; --yes skips the question.
A name still declared, or attached to the VM devm last started (until a devm stop), is refused.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		if err := requireDaemonInSync(cmd.Context()); err != nil {
			return err
		}
		project, err := resolveProject(cfg)
		if err != nil {
			return fmt.Errorf("%w (run `devm volume rm` from a project root)", err)
		}
		return runVolumeRm(cmd.Context(), client.New(cfg), project.Name, project.MacCwd, args[0], volumeRmYes, os.Stdout)
	},
}

// runVolumeRm has the daemon delete project's orphaned image called
// name, asking first unless yes. The question names the space the image
// uses when the listing has it. An orphan the running VM still has
// attached is refused before the question; the daemon refuses it too.
func runVolumeRm(ctx context.Context, c *client.Client, project, macCwd, name string, yes bool, out io.Writer) error {
	if !yes {
		volumes, err := c.VolumeList(ctx, project, macCwd, printWaiting)
		if err != nil {
			return err
		}
		prompt := fmt.Sprintf("Delete volume %s?", name)
		for _, v := range volumes {
			if v.GetName() != name {
				continue
			}
			if v.GetAttached() {
				return errors.New(wire.VolumeAttachedRefusal(name))
			}
			if v.AllocatedBytes != nil {
				prompt = fmt.Sprintf("Delete volume %s (%s used)?", name, humanBytes(v.GetAllocatedBytes()))
			}
		}
		ok, err := confirmDestructive(prompt, false)
		if err != nil {
			return err
		}
		if !ok {
			fmt.Fprintln(out, "cancelled")
			return nil
		}
	}
	freed, err := c.VolumeRemove(ctx, project, macCwd, name)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "deleted volume %s (%s freed)\n", name, humanBytes(freed))
	return nil
}

// renderVolumes writes the host's list of a project's repos, volumes
// and orphaned images as a table to out. An entry no start has made an
// image for yet uses "-"; an orphan has no kind or guest path. A
// declared entry is attached when the VM devm last started has it,
// and declared otherwise (stopped, or waiting for a restart); an orphan
// the VM still has is attached until a stop.
func renderVolumes(volumes []*hostv1.Volume, out io.Writer) error {
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tKIND\tGUEST PATH\tSIZE\tUSED\tSTATE")
	for _, v := range volumes {
		kind, guestPath, state := "-", "-", "orphaned"
		if v.GetAttached() {
			state = "orphaned (attached until stop)"
		}
		if !v.GetOrphaned() {
			switch v.GetKind() {
			case hostv1.VolumeKind_VOLUME_KIND_REPO:
				kind = "repo"
			case hostv1.VolumeKind_VOLUME_KIND_VOLUME:
				kind = "volume"
			default:
				return fmt.Errorf("volume ls: %s has unknown kind %s", v.GetName(), v.GetKind())
			}
			if v.GuestPath == nil {
				return fmt.Errorf("volume ls: the daemon reported no guest path for %s", v.GetName())
			}
			guestPath, state = v.GetGuestPath(), "declared"
			if v.GetAttached() {
				state = "attached"
			}
		}
		used := "-"
		if v.AllocatedBytes != nil {
			used = humanBytes(v.GetAllocatedBytes())
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", v.GetName(), kind, guestPath, humanBytes(v.GetCapBytes()), used, state)
	}
	return tw.Flush()
}

// reportedSize is a size as the host reported it: in du units, or
// "unknown: <why>" when the host could not tell.
func reportedSize(bytes *int64, sizeErr *string) string {
	if sizeErr != nil {
		return "unknown: " + termsafe.String(*sizeErr)
	}
	if bytes == nil {
		return "unknown: the daemon reported no size"
	}
	return humanBytes(*bytes)
}

// humanBytes renders a byte count with a single-letter SI suffix
// (B/K/M/G/T). Uses 1024, matching `du -h`.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(unit), 0
	for n2 := n / unit; n2 >= unit; n2 /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%c", float64(n)/float64(div), "KMGTPE"[exp])
}

func init() {
	volumeRmCmd.Flags().BoolVar(&volumeRmYes, "yes", false, "Skip the confirmation prompt")
	volumeCmd.AddCommand(volumeLsCmd)
	volumeCmd.AddCommand(volumeRmCmd)
	volumeImportCmd.Flags().BoolVar(&volumeImportReplace, "replace", false, "Replace everything in the volume")
	volumeImportCmd.Flags().BoolVar(&volumeImportYes, "yes", false, "Skip the confirmation --replace asks for")
	volumeCmd.AddCommand(volumeImportCmd)
	volumeCmd.AddCommand(volumeExportCmd)
	rootCmd.AddCommand(volumeCmd)
}

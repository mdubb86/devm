package main

import (
	"fmt"
	"io"
	"os"
	"text/tabwriter"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/termsafe"

	"github.com/spf13/cobra"
)

var volumeCmd = &cobra.Command{
	Use:   "volume",
	Short: "Manage per-project persistent volumes",
}

var volumeLsCmd = &cobra.Command{
	Use:   "ls",
	Short: "List this project's repos and volumes (name, label, kind, guest path, Mac path, size)",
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

// renderVolumes writes the host's list of a project's repos and volumes
// as a table to out. A repo with no mirror has no Mac path and size "-".
func renderVolumes(volumes []*hostv1.Volume, out io.Writer) error {
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tLABEL\tKIND\tGUEST PATH\tMAC PATH\tSIZE")
	for _, v := range volumes {
		var kind string
		switch v.GetKind() {
		case hostv1.VolumeKind_VOLUME_KIND_REPO:
			kind = "repo"
		case hostv1.VolumeKind_VOLUME_KIND_VOLUME:
			kind = "volume"
		default:
			return fmt.Errorf("volume ls: %s has unknown kind %s", v.GetName(), v.GetKind())
		}
		size := "-"
		if v.MacPath != nil {
			size = mirrorSize(v.Bytes, v.SizeError)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", v.GetName(), v.GetLabel(), kind, v.GetGuestPath(), v.GetMacPath(), size)
	}
	return tw.Flush()
}

// mirrorSize is a host directory's size as the host reported it: in du
// units, or "unknown: <why>" when the host could not tell.
func mirrorSize(bytes *int64, sizeErr *string) string {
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
	volumeCmd.AddCommand(volumeLsCmd)
	rootCmd.AddCommand(volumeCmd)
}

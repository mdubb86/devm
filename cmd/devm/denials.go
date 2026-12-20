package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"text/tabwriter"
	"time"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/termsafe"

	"github.com/spf13/cobra"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

var denialsJSON bool

var denialsCmd = &cobra.Command{
	Use:   "denials",
	Short: "Show hosts iron-proxy has rejected for this project",
	Long: `List every host iron-proxy has denied under the current project's
allow-list, with counts and last-seen timestamps. Sorted most-denied first.

Counts live in daemon memory and survive a sandbox stop/start and iron-proxy
respawns. Editing ` + "`network.allow`" + ` removes only the rows the new list
would now allow, keeping still-blocked rows in place. ` + "`devm teardown`" + `
or a daemon restart clears them. Use this to figure out what to add to
` + "`network.allow`" + ` in devm.yaml when a tool inside the sandbox is
failing to reach an upstream.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		ident := cfg // capture package identity cfg before it's shadowed below
		project, err := handshakeProject(cmd.Context(), ident)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
		defer cancel()
		resp, err := client.New(ident).Denials(ctx, project.Name)
		if err != nil {
			return fmt.Errorf("query denials: %w", err)
		}
		snap := resp.GetDenials()
		if denialsJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(denialsAsJSON(snap))
		}
		if len(snap) == 0 {
			fmt.Println("no denials recorded for this project")
			return nil
		}
		return writeDenials(os.Stdout, snap, time.Now().UTC())
	},
}

// writeDenials prints the denial table. Host, path and method are what
// the guest requested, shown with their control characters escaped.
func writeDenials(w io.Writer, snap []*hostv1.Denial, now time.Time) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "COUNT\tURL\tMETHOD\tLAST SEEN")
	for _, d := range snap {
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s ago\n",
			d.GetCount(), termsafe.String(urlFor(d.GetHost(), d.GetPath())), termsafe.String(d.GetMethod()), humaniseDuration(now.Sub(d.GetLastSeen().AsTime())))
	}
	return tw.Flush()
}

// denialJSON is a denial as `devm denials --json` prints it.
type denialJSON struct {
	Host      string    `json:"host"`
	Path      string    `json:"path"`
	Method    string    `json:"method"`
	Count     int64     `json:"count"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
}

// denialsAsJSON is snap for `devm denials --json`: an empty list, never
// null, when there are none.
func denialsAsJSON(snap []*hostv1.Denial) []denialJSON {
	out := make([]denialJSON, 0, len(snap))
	for _, d := range snap {
		out = append(out, denialJSON{
			Host:      d.GetHost(),
			Path:      d.GetPath(),
			Method:    d.GetMethod(),
			Count:     d.GetCount(),
			FirstSeen: d.GetFirstSeen().AsTime(),
			LastSeen:  d.GetLastSeen().AsTime(),
		})
	}
	return out
}

// urlFor combines host and path into the readable form users would
// paste into `network.allow`. An empty path or a bare "/" collapses to
// just the host — that's a whole-host reject with no path signal to
// carry. Everything else prints as "host<path>" (path already begins
// with "/", so no separator needed).
func urlFor(host, path string) string {
	if path == "" || path == "/" {
		return host
	}
	return host + path
}

// humaniseDuration renders a compact "3m", "12s", "1h" for the LAST SEEN
// column. Negative or zero durations render as "just now" — clocks can
// skew slightly between the iron-proxy timestamp and the local Now().
func humaniseDuration(d time.Duration) string {
	if d <= 0 {
		return "just now"
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func init() {
	denialsCmd.Flags().BoolVar(&denialsJSON, "json", false, "Emit JSON output")
	rootCmd.AddCommand(denialsCmd)
}

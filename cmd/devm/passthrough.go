package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/termsafe"

	"github.com/spf13/cobra"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// parsePassthroughDuration accepts a Go duration string ("30s", "5m",
// "24h") and returns the whole-second count for the daemon. Empty or
// sub-second durations are rejected — there is no default and no
// implicit floor beyond 1s.
func parsePassthroughDuration(arg string) (int32, error) {
	if arg == "" {
		return 0, fmt.Errorf("duration is required (e.g. 30s, 5m, 24h) — pass it as the positional argument")
	}
	d, err := time.ParseDuration(arg)
	if err != nil {
		return 0, fmt.Errorf("duration: %w (e.g. 30s, 5m, 24h)", err)
	}
	if d < time.Second {
		return 0, fmt.Errorf("duration must be at least 1s (got %s)", d)
	}
	seconds := d.Round(time.Second) / time.Second
	if seconds > math.MaxInt32 {
		return 0, fmt.Errorf("duration must be at most %s (got %s)", time.Duration(math.MaxInt32)*time.Second, d)
	}
	return int32(seconds), nil
}

var passthroughCmd = &cobra.Command{
	Use:   "passthrough",
	Short: "Manage this project's egress passthrough window",
	Long: `Manage the project's egress passthrough window.

Subcommands:
  open <duration>   Open a passthrough window immediately.
                    Duration is a positional Go duration (e.g. 30s, 5m, 24h)
                    and is required — there is no default.
  close             Close an active window immediately.
  approve           Open a window honoring a pending devm passthrough request.
  deny              Clear a pending devm passthrough request without opening.

During a passthrough window, iron-proxy stays in the path (MITM + audit +
secret substitution) but the per-request allowlist check is bypassed for
the window's duration. The timer is a safety net, not a substitute for
supervision: anything exfiltrated during the window stays exfiltrated
after it closes.`,
}

var passthroughOpenCmd = &cobra.Command{
	Use:   "open <duration>",
	Short: "Open a passthrough window immediately for the given duration",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		ident := cfg
		project, err := handshakeProject(cmd.Context(), ident)
		if err != nil {
			return err
		}
		durationSeconds, err := parsePassthroughDuration(args[0])
		if err != nil {
			return err
		}

		ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
		defer cancel()

		opened, err := client.New(ident).PassthroughOpen(ctx, project.Name, durationSeconds)
		if err != nil {
			return fmt.Errorf("passthrough egress: %w", err)
		}
		verb := "opened"
		if opened.GetWasOpen() {
			verb = "renewed"
		}
		fmt.Printf("egress PASSTHROUGH — %s for %s (auto-restores; run `devm passthrough close` to close early)\n",
			verb, (time.Duration(opened.GetExpiresSeconds()) * time.Second).String())
		return nil
	},
}

var passthroughCloseCmd = &cobra.Command{
	Use:   "close",
	Short: "Close an active passthrough window immediately",
	Long: `Restores this project's egress policy to RESTRICTED, ending an
active ` + "`devm passthrough open`" + ` window before its timer fires.
No-op if no window is active.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		ident := cfg
		project, err := handshakeProject(cmd.Context(), ident)
		if err != nil {
			return err
		}

		ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
		defer cancel()

		closed, err := client.New(ident).PassthroughClose(ctx, project.Name)
		if err != nil {
			return fmt.Errorf("restrict egress: %w", err)
		}
		if !closed.GetWasOpen() {
			fmt.Println("egress was already RESTRICTED (no active passthrough window)")
			return nil
		}
		fmt.Println("egress RESTRICTED")
		return nil
	},
}

var passthroughApproveCmd = &cobra.Command{
	Use:   "approve",
	Short: "Review and approve a pending devm passthrough request",
	Long: `Shows the project's pending guest-initiated passthrough request
(submitted by ` + "`devm passthrough <duration> --reason \"...\"`" + `) — its
reason and duration — and asks to open the egress window for that
duration. Only the request shown is approved: if the guest replaced it
while the prompt waited, nothing opens.

Requires an interactive terminal; scripts cannot approve. Errors if no
pending request exists.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		ident := cfg
		project, err := handshakeProject(cmd.Context(), ident)
		if err != nil {
			return err
		}
		return runPassthroughApprove(cmd.Context(), passthroughApproveOpts{
			daemon:  client.New(ident),
			project: project.Name,
			stdin:   os.Stdin,
			stdout:  os.Stdout,
			isTTY:   func() bool { return isTerminal(os.Stdin) },
		})
	},
}

// passthroughApprover is the daemon surface `devm passthrough approve`
// uses.
type passthroughApprover interface {
	PassthroughPending(ctx context.Context, project string) (*hostv1.PassthroughPendingResponse, error)
	PassthroughApprove(ctx context.Context, project, requestID string) (*hostv1.PassthroughApproveResponse, error)
}

type passthroughApproveOpts struct {
	daemon  passthroughApprover
	project string
	stdin   io.Reader
	stdout  io.Writer
	// isTTY reports whether the answer comes from an interactive
	// terminal: an agent with a shell must not open egress for itself.
	isTTY func() bool
}

// runPassthroughApprove shows the pending request, asks the user, and
// approves exactly the request it showed.
func runPassthroughApprove(ctx context.Context, o passthroughApproveOpts) error {
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	pending, err := o.daemon.PassthroughPending(readCtx, o.project)
	cancel()
	if err != nil {
		return err
	}
	duration := time.Duration(pending.GetDurationSeconds()) * time.Second
	fmt.Fprintln(o.stdout, "Pending passthrough request from the guest:")
	fmt.Fprintf(o.stdout, "  reason:    %s\n", guestField(pending.GetReason()))
	if pending.Branch != nil {
		fmt.Fprintf(o.stdout, "  branch:    %s\n", guestField(pending.GetBranch()))
	}
	if pending.Cwd != nil {
		fmt.Fprintf(o.stdout, "  cwd:       %s\n", guestField(pending.GetCwd()))
	}
	fmt.Fprintf(o.stdout, "  requested: %s\n", pending.GetTimestamp().AsTime().UTC().Format(time.RFC3339))
	if o.isTTY == nil || !o.isTTY() {
		return errors.New("stdin is not a terminal; passthrough approve requires an interactive terminal (scripts and piped input cannot approve)")
	}
	// The duration is in the prompt, after every guest-written line, so
	// nothing the guest wrote can stand in for it.
	fmt.Fprintf(o.stdout, "\nOpen egress passthrough for %s? [y/N] ", duration)
	line, err := bufio.NewReader(o.stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read answer: %w", err)
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans != "y" && ans != "yes" {
		return errors.New("not approved")
	}

	approveCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	approved, err := o.daemon.PassthroughApprove(approveCtx, o.project, pending.GetRequestId())
	if err != nil {
		return err
	}
	verb := "opened"
	if approved.GetWasOpen() {
		verb = "renewed"
	}
	fmt.Fprintln(o.stdout, passthroughOpenedLine(verb, time.Duration(approved.GetExpiresSeconds())*time.Second, approved.GetReason()))
	return nil
}

// guestField renders guest-written text for the approval prompt on one
// line: printable ASCII only, with newlines and tabs escaped so the
// text cannot draw lines of its own.
func guestField(s string) string {
	return strings.NewReplacer("\n", `\n`, "\t", `\t`).Replace(termsafe.ASCII(s))
}

var passthroughDenyCmd = &cobra.Command{
	Use:   "deny",
	Short: "Deny a pending devm passthrough request",
	Long: `Clears the project's pending guest-initiated passthrough
request without opening a window.

Errors if no pending request exists.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		ident := cfg
		project, err := handshakeProject(cmd.Context(), ident)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
		defer cancel()

		denied, err := client.New(ident).PassthroughDeny(ctx, project.Name)
		if err != nil {
			return fmt.Errorf("passthrough deny: %w", err)
		}
		fmt.Println(passthroughDeniedLine(denied.GetReason()))
		return nil
	},
}

func init() {
	passthroughCmd.AddCommand(passthroughOpenCmd, passthroughCloseCmd, passthroughApproveCmd, passthroughDenyCmd)
	rootCmd.AddCommand(passthroughCmd)
}

// passthroughOpenedLine reports an approved passthrough request. The
// reason is the guest's text, shown with its control characters
// escaped.
func passthroughOpenedLine(verb string, expires time.Duration, reason string) string {
	if reason == "" {
		return fmt.Sprintf("egress PASSTHROUGH — %s for %s", verb, expires)
	}
	return fmt.Sprintf("egress PASSTHROUGH — %s for %s (guest reason: %s)", verb, expires, termsafe.String(reason))
}

// passthroughDeniedLine reports a denied passthrough request, with the
// guest's reason escaped.
func passthroughDeniedLine(reason string) string {
	if reason == "" {
		return "passthrough request DENIED"
	}
	return fmt.Sprintf("passthrough request DENIED (guest reason: %s)", termsafe.String(reason))
}

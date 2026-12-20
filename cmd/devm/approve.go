package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/termsafe"
	"github.com/mdubb86/devm/internal/wire"
)

type approveOpts struct {
	client    *client.Client
	projectID string
	cwd       string
	stdin     io.Reader
	stdout    io.Writer
	stderr    io.Writer
	// isTTY reports whether approval input is coming from an
	// interactive terminal. nil means "query os.Stdin" (production).
	// Tests set this explicitly so the TTY refusal can be exercised
	// without rigging a pty — the whole point of the gate is that an
	// agent with shell access cannot self-approve its own changes.
	isTTY func() bool
}

var approveCmd = &cobra.Command{
	Use:   "approve",
	Short: "Review and approve pending devm.yaml changes",
	Long: `Compares the project's devm.yaml (and devm.me.yaml) against the
last-approved snapshot, prints a colored unified diff of the differences,
and prompts to approve. A project with nothing approved yet (a fresh
clone, or a folder never started) shows the whole of each file; no
` + "`devm start`" + ` or ` + "`devm reconcile`" + ` runs until it is approved. No changes are applied by this command; approving
only advances the daemon's "what the user OK'd" snapshot so that
subsequent ` + "`devm reconcile`" + ` / ` + "`devm start`" + ` proceed.

This command NEVER accepts a --yes flag: the human must be present at
the terminal to answer. Scripts cannot approve.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		// The daemon renders the review: one from another build could
		// leave out what this CLI needs to show it.
		if err := requireDaemonInSync(cmd.Context()); err != nil {
			return err
		}
		resolved, err := discoverProjectFn()
		if err != nil {
			return err
		}
		return runApprove(cmd.Context(), approveOpts{
			client:    client.New(cfg),
			projectID: resolved.Name,
			cwd:       resolved.MacCwd,
			stdin:     os.Stdin,
			stdout:    os.Stdout,
			stderr:    os.Stderr,
			isTTY:     func() bool { return isTerminal(os.Stdin) },
		})
	},
}

func runApprove(ctx context.Context, o approveOpts) error {
	state, err := o.client.ApproveReview(ctx, o.projectID, o.cwd)
	if err != nil {
		return err
	}
	if !state.GetDiverged() {
		fmt.Fprintln(o.stdout, "devm.yaml is already approved (no changes).")
		return nil
	}
	// devm.yaml exists whenever there is a review, so a review with no
	// file in it would have the user approve changes they were not
	// shown.
	if len(state.GetSections()) == 0 {
		return errors.New("approve-state: the daemon reported changes but sent no review of them")
	}
	if err := printReview(o.stdout, state.GetSections(), state.GetSummary()); err != nil {
		return err
	}
	// The approve gate exists to require a human-in-the-loop review
	// of agent-authored config changes. The --help text promises
	// "scripts cannot approve"; enforce it here. Diff above was
	// already printed so an operator inspecting an agent's attempt
	// still sees what the agent tried to approve.
	if o.isTTY == nil || !o.isTTY() {
		return errors.New("stdin is not a terminal; approve requires an interactive terminal (scripts and piped input cannot approve)")
	}
	fmt.Fprint(o.stdout, "\nApprove these changes? [y/N] ")
	reader := bufio.NewReader(o.stdin)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read answer: %w", err)
	}
	ans := strings.TrimSpace(strings.ToLower(line))
	if ans != "y" && ans != "yes" {
		return errors.New("not approved")
	}
	// The daemon approves exactly the files shown above: it refuses if
	// any of them changed while the prompt waited.
	approved, err := o.client.Approve(ctx, &hostv1.ApproveRequest{
		Project:     o.projectID,
		MacCwd:      o.cwd,
		DevmSha:     state.GetCurrentDevmSha(),
		MeSha:       state.GetCurrentMeSha(),
		ScriptSha:   state.GetCurrentScriptSha(),
		MeScriptSha: state.GetCurrentMeScriptSha(),
		Origin:      state.CurrentOrigin,
	})
	if err != nil {
		return err
	}
	fmt.Fprintln(o.stdout, "approved.")
	if approved.ApprovedConfigError != nil {
		// The parse error can quote the guest-written file.
		fmt.Fprintf(o.stdout, warningLabel+" the approved devm.yaml does not parse, so `devm start` and `devm reconcile` "+
			"will refuse it until a fixed version is approved:\n  %s\n", termsafe.ASCII(approved.GetApprovedConfigError()))
	}
	return nil
}

// warningLabel starts each warning approve prints.
const warningLabel = "\x1b[1;33mwarning:\x1b[0m"

// printReview prints the daemon's review of the changes: the warnings
// first, then each file's colored unified diff, then the warnings again,
// one line each, right before the prompt, so a long diff cannot have
// scrolled them out of sight. The daemon has marked every character in
// the files that a terminal could act on or hide.
func printReview(w io.Writer, sections []*hostv1.DiffSection, summary []string) error {
	for _, s := range sections {
		for _, warning := range s.GetWarnings() {
			fmt.Fprintf(w, "%s %s\n", warningLabel, warning)
		}
	}
	for _, s := range sections {
		if err := printDiffSection(w, s); err != nil {
			return err
		}
	}
	for _, warning := range summary {
		fmt.Fprintf(w, "\n%s %s\n", warningLabel, warning)
	}
	return nil
}

// printDiffSection prints one file's diff: the standard "+"/"-"/space
// prefix with ANSI colors, deliberately unified so the diff mirrors the
// bytes the daemon has, not what YAML would canonicalize them to.
func printDiffSection(w io.Writer, s *hostv1.DiffSection) error {
	fmt.Fprintf(w, "\n--- %s (approved)\n+++ %s (current)\n", s.GetTitle(), s.GetTitle())
	for _, l := range s.GetLines() {
		switch l.GetKind() {
		case wire.DiffCtx:
			fmt.Fprintf(w, " %s\n", l.GetText())
		case wire.DiffDel:
			fmt.Fprintf(w, "\x1b[31m-%s\x1b[0m\n", l.GetText())
		case wire.DiffAdd:
			fmt.Fprintf(w, "\x1b[32m+%s\x1b[0m\n", l.GetText())
		case wire.DiffNote:
			fmt.Fprintf(w, "\x1b[7m%s\x1b[27m\n", l.GetText())
		default:
			return fmt.Errorf("approve-state: %s: a diff line of unknown kind %q", s.GetTitle(), l.GetKind())
		}
	}
	return nil
}

func init() {
	rootCmd.AddCommand(approveCmd)
}

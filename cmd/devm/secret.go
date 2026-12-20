package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/mdubb86/devm/internal/client"

	"github.com/spf13/cobra"
)

var secretCmd = &cobra.Command{
	Use:   "secret",
	Short: "Manage per-project secrets in the on-disk secret store",
}

var secretSetCmd = &cobra.Command{
	Use:   "set <name>",
	Short: "Set a secret (reads value from stdin if piped, else TTY prompt)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		if err := requireDaemonInSync(cmd.Context()); err != nil {
			return err
		}
		projectID, err := currentProjectID()
		if err != nil {
			return err
		}
		c := client.New(cfg)
		if err := runSecretSet(cmd.Context(), c, projectID, args[0], os.Stdin); err != nil {
			return err
		}
		printSecretReconcileHint(os.Stderr, vmIsRunning(cmd.Context(), c, projectID), args[0])
		return nil
	},
}

// printSecretReconcileHint tells the user to reconcile when they just
// wrote a secret and the project's VM is already running — `secret set`
// is a pure write to the Mac store, and services on the running VM keep
// their process-env until `devm reconcile` restarts them with the new
// value. See docs/superpowers/plans/2026-07-14-iron-proxy-self-heal.md
// for the report-and-reconcile model this hint preserves.
func printSecretReconcileHint(out io.Writer, vmRunning bool, name string) {
	if !vmRunning {
		return
	}
	fmt.Fprintf(out, "Set %s. Run `devm reconcile` to push the new value to the running VM.\n", name)
}

func runSecretSet(ctx context.Context, c *client.Client, projectID, name string, stdin io.Reader) error {
	var value string
	if isTerminal(stdin) {
		fmt.Fprintf(os.Stderr, "Enter value for %s/%s: ", projectID, name)
		v, err := readSecretNoEcho()
		if err != nil {
			return fmt.Errorf("read value: %w", err)
		}
		value = v
		fmt.Fprintln(os.Stderr)
	} else {
		data, err := io.ReadAll(stdin)
		if err != nil {
			return fmt.Errorf("read stdin: %w", err)
		}
		value = strings.TrimRight(string(data), "\r\n")
	}
	if value == "" {
		return errors.New("empty value rejected")
	}
	return c.SecretSet(ctx, projectID, name, []byte(value))
}

var secretGetReveal bool
var secretGetCmd = &cobra.Command{
	Use:   "get <name>",
	Short: "Print a secret (masked unless --reveal)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		if err := requireDaemonInSync(cmd.Context()); err != nil {
			return err
		}
		projectID, err := currentProjectID()
		if err != nil {
			return err
		}
		return runSecretGet(cmd.Context(), client.New(cfg), projectID, args[0], secretGetReveal, os.Stdout)
	},
}

func runSecretGet(ctx context.Context, c *client.Client, projectID, name string, reveal bool, out io.Writer) error {
	value, err := c.SecretGet(ctx, projectID, name)
	if err != nil {
		return err
	}
	if reveal {
		fmt.Fprintln(out, string(value))
		return nil
	}
	fmt.Fprintln(out, mask(string(value)))
	return nil
}

func mask(s string) string {
	if len(s) <= 4 {
		return strings.Repeat("*", len(s))
	}
	return s[:2] + strings.Repeat("*", len(s)-4) + s[len(s)-2:]
}

var secretListCmd = &cobra.Command{
	Use:   "list",
	Short: "List secrets for the current project",
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		if err := requireDaemonInSync(cmd.Context()); err != nil {
			return err
		}
		projectID, err := currentProjectID()
		if err != nil {
			return err
		}
		return runSecretList(cmd.Context(), client.New(cfg), projectID, os.Stdout)
	},
}

func runSecretList(ctx context.Context, c *client.Client, projectID string, out io.Writer) error {
	names, err := c.SecretList(ctx, projectID)
	if err != nil {
		return err
	}
	for _, n := range names {
		fmt.Fprintln(out, n)
	}
	return nil
}

var secretDeleteCmd = &cobra.Command{
	Use:   "delete <name>",
	Short: "Delete a secret from the current project",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		if err := requireDaemonInSync(cmd.Context()); err != nil {
			return err
		}
		projectID, err := currentProjectID()
		if err != nil {
			return err
		}
		return client.New(cfg).SecretDelete(cmd.Context(), projectID, args[0])
	},
}

func currentProjectID() (string, error) {
	project, err := resolveProject(cfg)
	if err != nil {
		return "", fmt.Errorf("%w (run `devm secret` from a project root)", err)
	}
	return project.Name, nil
}

func init() {
	secretGetCmd.Flags().BoolVar(&secretGetReveal, "reveal", false, "Print the raw value instead of masking")
	secretCmd.AddCommand(secretSetCmd, secretGetCmd, secretListCmd, secretDeleteCmd)
	rootCmd.AddCommand(secretCmd)
}

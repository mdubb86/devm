package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/mdubb86/devm/internal/client"
	"github.com/spf13/cobra"
)

var validateCmd = &cobra.Command{
	Use:   "validate",
	Short: "Validate devm.yaml (and devm.me.yaml if present)",
	Long: `Validate devm.yaml (and devm.me.yaml if present) against the schema.
Needs the devm daemon, which does the validating.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		if err := requireDaemonInSync(cmd.Context()); err != nil {
			return err
		}
		resolved, err := discoverProjectFn()
		if err != nil {
			return err
		}
		res, err := client.New(cfg).ValidateProject(cmd.Context(), resolved.MacCwd)
		if err != nil {
			return err
		}
		if errs := res.GetErrors(); len(errs) > 0 {
			return errors.New(strings.Join(errs, "\n"))
		}
		if res.Services == nil {
			return errors.New("project/validate: the daemon answered neither errors nor a service count")
		}
		fmt.Printf("OK — %d service(s) configured\n", res.GetServices())
		return nil
	},
}

func init() {
	rootCmd.AddCommand(validateCmd)
}

package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/wire"
)

var recipesCmd = &cobra.Command{
	Use:   "recipes",
	Short: "Tool integration recipe catalog (synced from GitHub releases)",
}

// recipeJSON is a recipe as `recipes list --json` prints it. Content is
// always empty: a listing carries no bodies.
type recipeJSON struct {
	Name        string
	Category    string
	DisplayName string
	Description string
	Keywords    string
	Content     string
	Since       string
}

// recipesClient checks the daemon is in sync and returns a client for
// it: the recipes cache is the host's.
func recipesClient(cmd *cobra.Command) (*client.Client, error) {
	cmd.SilenceUsage = true
	if err := requireDaemonInSync(cmd.Context()); err != nil {
		return nil, err
	}
	return client.New(cfg), nil
}

var recipesListCmd = &cobra.Command{
	Use:   "list",
	Short: "List cached recipes (auto-syncs lazily once per day)",
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := recipesClient(cmd)
		if err != nil {
			return err
		}
		category, _ := cmd.Flags().GetString("category")
		asJSON, _ := cmd.Flags().GetBool("json")
		var only *string
		if category != "" {
			only = proto.String(category)
		}
		all, err := c.RecipesList(cmd.Context(), only)
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		if asJSON {
			var rows []recipeJSON
			for _, r := range all {
				rows = append(rows, recipeJSON{
					Name: r.GetName(), Category: r.GetCategory(), DisplayName: r.GetDisplayName(),
					Description: r.GetDescription(), Keywords: r.GetKeywords(), Since: r.GetSince(),
				})
			}
			return json.NewEncoder(out).Encode(rows)
		}
		// Group by category, alphabetical within.
		byCat := map[string][]*hostv1.Recipe{}
		for _, r := range all {
			byCat[r.GetCategory()] = append(byCat[r.GetCategory()], r)
		}
		cats := make([]string, 0, len(byCat))
		for c := range byCat {
			cats = append(cats, c)
		}
		sort.Strings(cats)
		for _, c := range cats {
			fmt.Fprintf(out, "%s\n", strings.ToUpper(c))
			for _, r := range byCat[c] {
				fmt.Fprintf(out, "  %-30s %s\n", r.GetName(), r.GetDescription())
			}
			fmt.Fprintln(out)
		}
		return nil
	},
}

var recipesSearchCmd = &cobra.Command{
	Use:   "search <term>",
	Short: "Full-text search the recipe catalog",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := recipesClient(cmd)
		if err != nil {
			return err
		}
		var limit *int64
		if cmd.Flags().Changed("limit") {
			n, _ := cmd.Flags().GetInt64("limit")
			limit = &n
		}
		hits, err := c.RecipesSearch(cmd.Context(), args[0], limit)
		if err != nil {
			return err
		}
		for _, r := range hits {
			fmt.Fprintf(cmd.OutOrStdout(), "%-30s %s\n", r.GetName(), r.GetDescription())
		}
		return nil
	},
}

var recipesGetCmd = &cobra.Command{
	Use:   "get <name>",
	Short: "Print a recipe's markdown body",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := recipesClient(cmd)
		if err != nil {
			return err
		}
		content, err := c.RecipesGet(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		_, err = fmt.Fprint(cmd.OutOrStdout(), strings.TrimRight(content, "\n")+"\n")
		return err
	},
}

var recipesAssetCmd = &cobra.Command{
	Use:   "asset",
	Short: "List or fetch a recipe's bundled assets",
}

var recipesAssetLsCmd = &cobra.Command{
	Use:   "ls <name>",
	Short: "List a recipe's asset paths (size, mode, path — tab-separated, sorted)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := recipesClient(cmd)
		if err != nil {
			return err
		}
		listing, err := c.RecipesAssetList(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		for _, a := range listing {
			if _, err := fmt.Fprintf(out, "%d\t%04o\t%s\n", a.GetSize(), a.GetMode(), a.GetPath()); err != nil {
				return err
			}
		}
		return nil
	},
}

var recipesAssetGetCmd = &cobra.Command{
	Use:   "get <name> <path>",
	Short: "Print an asset's raw bytes to stdout (no envelope, no trailing newline)",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := recipesClient(cmd)
		if err != nil {
			return err
		}
		body, err := c.RecipesAssetGet(cmd.Context(), args[0], args[1])
		if err != nil {
			return err
		}
		_, err = cmd.OutOrStdout().Write(body)
		return err
	},
}

var recipesSyncCmd = &cobra.Command{
	Use:   "sync",
	Short: "Force-fetch the latest recipes.db from GitHub",
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := recipesClient(cmd)
		if err != nil {
			return err
		}
		version, downloaded, err := c.RecipesSync(cmd.Context())
		if err != nil {
			return err
		}
		if !downloaded {
			fmt.Fprintf(cmd.OutOrStdout(), "already up to date (%s)\n", version)
			return nil
		}
		fmt.Fprintf(cmd.OutOrStdout(), "synced %s\n", version)
		return nil
	},
}

var recipesStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show cached recipes version and cache location",
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := recipesClient(cmd)
		if err != nil {
			return err
		}
		st, err := c.RecipesStatus(cmd.Context())
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "cache dir:    %s\n", st.GetCacheDir())
		if !st.GetCached() {
			fmt.Fprintf(out, "local cache:  (none — run `devm recipes sync`)\n")
			return nil
		}
		if st.Error != nil {
			return fmt.Errorf("the recipes cache cannot be read: %s; run `devm recipes sync` to replace it", st.GetError())
		}
		fmt.Fprintf(out, "local cache:  %s\n", st.GetVersion())
		return nil
	},
}

func init() {
	recipesListCmd.Flags().String("category", "", "filter by category (lang, db, ai, ...)")
	recipesListCmd.Flags().Bool("json", false, "output as JSON")
	recipesSearchCmd.Flags().Int64("limit", wire.DefaultRecipesSearchLimit, "max results")
	recipesCmd.AddCommand(recipesListCmd)
	recipesCmd.AddCommand(recipesSearchCmd)
	recipesCmd.AddCommand(recipesGetCmd)
	recipesAssetCmd.AddCommand(recipesAssetLsCmd)
	recipesAssetCmd.AddCommand(recipesAssetGetCmd)
	recipesCmd.AddCommand(recipesAssetCmd)
	recipesCmd.AddCommand(recipesSyncCmd)
	recipesCmd.AddCommand(recipesStatusCmd)
	rootCmd.AddCommand(recipesCmd)
}

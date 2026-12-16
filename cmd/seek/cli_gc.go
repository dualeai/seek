package main

import (
	"fmt"

	"github.com/spf13/cobra"
)

// newGCCmd builds the `seek gc` subcommand, which runs runGCCommandCmd with
// its flags.
func newGCCmd() *cobra.Command {
	opts := &gcCmdOptions{}
	cmd := &cobra.Command{
		Use:     "gc",
		Aliases: []string{"garbage-collect"},
		Short:   "Delete unused search indexes and the cache files that this version does not use",
		Long: fmt.Sprintf(`Delete the least recently used search indexes while the index cache is over
its budget. Seek rebuilds an index when it needs it. The budget is 10%% of the
cache volume, or less to keep 5%% of the volume free; set %[1]s (for example
20G) to change it. Cleanup also deletes the files in the corpora, reranker,
and semantic folders of the cache that this version of Seek does not use.

Use --all to delete every index that is not in use. Use --dry-run to show what
would be deleted, with sizes. Use --force to run cleanup even if it ran
recently. Use --sort=size with --dry-run to find the largest indexes.`, envCacheBudget),
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return fmt.Errorf("seek gc takes no positional arguments (got %q)", args[0])
			}
			return nil
		},
		// gc takes no positional arguments. Without this, shells complete
		// file names after `seek gc <TAB>`.
		ValidArgsFunction: cobra.NoFileCompletions,
		SilenceErrors:     true,
		SilenceUsage:      true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runGCCommandCmd(cmd.Context(), *opts)
		},
	}
	cmd.Flags().BoolVar(&opts.force, "force", false, "run cleanup even if it ran recently")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "show what would be deleted")
	cmd.Flags().BoolVar(&opts.all, "all", false, "delete every index not in use")
	cmd.Flags().StringVar(&opts.sort, "sort", "name", "sort by name, age, or size")
	// Registration fails only when the flag is missing or already has a
	// completion function. Both are programming errors, not run-time
	// conditions.
	_ = cmd.RegisterFlagCompletionFunc("sort",
		cobra.FixedCompletions(gcSortValues, cobra.ShellCompDirectiveNoFileComp))
	return cmd
}

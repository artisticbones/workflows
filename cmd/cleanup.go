package cmd

import (
	"fmt"

	"github.com/artisticbones/workflows/internal/sandbox"
	"github.com/spf13/cobra"
)

var (
	cleanupMerge bool
	cleanupForce bool
)

var cleanupCmd = &cobra.Command{
	Use:   "cleanup <task>",
	Short: "Optionally merge loop/<task> branch and remove worktree",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		taskName := args[0]
		sb := sandbox.NewGitManager(workingDir())
		if err := sb.Cleanup(cmd.Context(), taskName, cleanupMerge, cleanupForce); err != nil {
			return err
		}
		fmt.Printf("[looper cleanup] Cleaned task %s\n", taskName)
		return nil
	},
}

func init() {
	cleanupCmd.Flags().BoolVar(&cleanupMerge, "merge", false, "Merge loop/<task> into current branch before removing")
	cleanupCmd.Flags().BoolVar(&cleanupForce, "force", false, "Force remove unmerged worktree and branch")
	rootCmd.AddCommand(cleanupCmd)
}

package cmd

import (
	"fmt"

	"github.com/artisticbones/workflows/internal/sandbox"
	"github.com/spf13/cobra"
)

var startCmd = &cobra.Command{
	Use:   "start <task>",
	Short: "Create an isolated git worktree ../wt-<task> on branch loop/<task>",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		taskName := args[0]
		sb := sandbox.NewGitManager(workingDir())
		wtPath, err := sb.Create(cmd.Context(), taskName)
		if err != nil {
			return err
		}
		fmt.Printf("[looper start] Worktree ready: %s (branch: %s)\n", wtPath, sandbox.BranchName(taskName))
		return nil
	},
}

func init() {
	rootCmd.AddCommand(startCmd)
}

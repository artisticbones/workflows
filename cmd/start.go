package cmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/artisticbones/workflows/pkg/gate"
	"github.com/artisticbones/workflows/pkg/sandbox"
)

var startCmd = &cobra.Command{
	Use:   "start <task>",
	Short: "Create an isolated git worktree in the configured directory on branch loop/<task>",
	Args:  cobra.ExactArgs(1),
	RunE: logged(func(cmd *cobra.Command, args []string) error {
		taskName := args[0]
		wtPath, err := gate.StartTask(cmd.Context(), workingDir(), taskName)
		if err != nil {
			return err
		}
		fmt.Printf("[looper start] Worktree ready: %s (branch: %s)\n", wtPath, sandbox.BranchName(taskName))
		return nil
	}),
}

func init() {
	rootCmd.AddCommand(startCmd)
}

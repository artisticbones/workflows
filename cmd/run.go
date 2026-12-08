package cmd

import (
	"fmt"
	"os"

	"github.com/go-kit/log"
	"github.com/spf13/cobra"

	"github.com/artisticbones/workflows/pkg/loop"
)

var runAgent string

var runCmd = &cobra.Command{
	Use:   "run <task>",
	Short: "Run headless outer-loop inside an isolated git worktree",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		taskName := args[0]
		logger := log.NewLogfmtLogger(log.NewSyncWriter(os.Stderr))
		if err := loop.Run(cmd.Context(), loop.Options{
			RootDir:   workingDir(),
			TaskName:  taskName,
			AgentName: runAgent,
			Logger:    logger,
		}); err != nil {
			return err
		}
		fmt.Printf("[looper run] PASS! Merge with: looper cleanup %s --merge\n", taskName)
		return nil
	},
}

func init() {
	runCmd.Flags().StringVar(&runAgent, "agent", "", "Agent CLI to invoke (claude, gemini, codex, aider)")
	rootCmd.AddCommand(runCmd)
}

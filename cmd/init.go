package cmd

import (
	"fmt"

	"github.com/artisticbones/workflows/internal/config"
	"github.com/spf13/cobra"
)

var initCmd = &cobra.Command{
	Use:   "init",
	Short: "Initialize .loop/config.yaml, SPEC.md, and AGENTS.md",
	RunE: func(cmd *cobra.Command, args []string) error {
		created, err := config.InitDefault(workingDir())
		if err != nil {
			return err
		}
		if len(created) == 0 {
			fmt.Println("[looper init] All .loop files already exist.")
			return nil
		}
		for _, f := range created {
			fmt.Printf("[looper init] Created %s\n", f)
		}
		return nil
	},
}

func init() {
	rootCmd.AddCommand(initCmd)
}

package cmd

import (
	"fmt"

	"github.com/artisticbones/workflows/internal/config"
	"github.com/spf13/cobra"
)

var (
	initLang       string
	initAgentsFile string
	initForce      bool
)

var initCmd = &cobra.Command{
	Use:   "init",
	Short: "Initialize .loop/config.yaml, SPEC.md, and AGENTS.md",
	RunE: func(cmd *cobra.Command, args []string) error {
		created, err := config.InitWithOptions(workingDir(), config.InitOptions{
			Lang:       initLang,
			AgentsFile: initAgentsFile,
			Force:      initForce,
		})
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
	initCmd.Flags().StringVar(&initLang, "lang", "auto", "Language preset (auto, go, node, python, rust, generic)")
	initCmd.Flags().StringVar(&initAgentsFile, "agents", "", "Path to custom AGENTS.md / agent.md template")
	initCmd.Flags().BoolVar(&initForce, "force", false, "Overwrite existing config.yaml (and AGENTS.md if --agents is set)")
	rootCmd.AddCommand(initCmd)
}

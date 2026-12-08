package cmd

import (
	"fmt"

	"github.com/artisticbones/workflows/internal/gate"
	"github.com/spf13/cobra"
)

var doctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Check git, repository status, and .loop/config.yaml health",
	RunE: func(cmd *cobra.Command, args []string) error {
		rep := gate.RunDoctor(cmd.Context(), workingDir())

		if rep.GitOK {
			fmt.Printf("[PASS] %s\n", rep.GitVersion)
		} else {
			fmt.Printf("[FAIL] git: %s\n", rep.GitError)
		}

		if rep.IsGitRepo {
			fmt.Println("[PASS] git repository detected")
		} else {
			fmt.Println("[WARN] current directory is not a git repository (worktree & guard disabled)")
		}

		if rep.ConfigOK {
			fmt.Printf("[PASS] config loaded (max_rounds=%d, test_cmd=%q)\n", rep.MaxRounds, rep.TestCmd)
		} else {
			fmt.Printf("[FAIL] config: %s\n", rep.ConfigError)
		}

		if rep.TestCmdBinary != "" {
			if rep.TestCmdExecutable {
				fmt.Printf("[PASS] test_cmd executable %q found\n", rep.TestCmdBinary)
			} else {
				fmt.Printf("[FAIL] test_cmd executable %q not found: %s\n", rep.TestCmdBinary, rep.TestCmdError)
			}
		}

		if !rep.Healthy() {
			return fmt.Errorf("doctor checks failed")
		}
		return nil
	},
}

func init() {
	rootCmd.AddCommand(doctorCmd)
}

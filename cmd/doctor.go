package cmd

import (
	"fmt"
	"os/exec"
	"strings"

	"github.com/artisticbones/workflows/internal/config"
	"github.com/spf13/cobra"
)

var doctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Check git, repository status, and .loop/config.yaml health",
	RunE: func(cmd *cobra.Command, args []string) error {
		dir := workingDir()
		ok := true

		if out, err := exec.Command("git", "--version").CombinedOutput(); err != nil {
			fmt.Printf("[FAIL] git: %v\n", err)
			ok = false
		} else {
			fmt.Printf("[PASS] %s\n", strings.TrimSpace(string(out)))
		}

		if err := exec.Command("git", "-C", dir, "rev-parse", "--is-inside-work-tree").Run(); err != nil {
			fmt.Println("[WARN] current directory is not a git repository (worktree & guard disabled)")
		} else {
			fmt.Println("[PASS] git repository detected")
		}

		cfg, err := config.Load(dir)
		if err != nil {
			fmt.Printf("[FAIL] config: %v\n", err)
			ok = false
		} else {
			fmt.Printf("[PASS] config loaded (max_rounds=%d, test_cmd=%q)\n", cfg.CircuitBreaker.MaxRounds, cfg.Gates.TestCmd)
		}

		if !ok {
			return fmt.Errorf("doctor checks failed")
		}
		return nil
	},
}

func init() {
	rootCmd.AddCommand(doctorCmd)
}

package cmd

import (
	"encoding/json"
	"fmt"

	"github.com/artisticbones/workflows/internal/config"
	"github.com/artisticbones/workflows/internal/gate"
	"github.com/artisticbones/workflows/internal/sandbox"
	"github.com/spf13/cobra"
)

var (
	verifyTask string
	verifyJSON bool
)

var verifyCmd = &cobra.Command{
	Use:   "verify",
	Short: "Run anti-cheat guard, lint/test gates, and circuit breaker check",
	RunE: func(cmd *cobra.Command, args []string) error {
		dir := workingDir()
		cfg, err := config.Load(dir)
		if err != nil {
			return err
		}
		sb := sandbox.NewGitManager(dir)
		runner := gate.NewGateRunner(dir, cfg, sb)
		res, err := runner.Verify(cmd.Context(), verifyTask)
		if err != nil {
			return err
		}
		if verifyJSON {
			b, _ := json.MarshalIndent(res, "", "  ")
			fmt.Println(string(b))
		} else {
			fmt.Printf("[looper verify] Round=%d Decision=%s Passed=%v Failures=%d\n", res.Round, res.Decision, res.Passed, res.FailureCount)
		}
		if !res.Passed {
			return fmt.Errorf("verification decision: %s", res.Decision)
		}
		return nil
	},
}

func init() {
	verifyCmd.Flags().StringVar(&verifyTask, "task", "default", "Task identifier")
	verifyCmd.Flags().BoolVar(&verifyJSON, "json", false, "Output structured VerifyResult JSON")
	rootCmd.AddCommand(verifyCmd)
}

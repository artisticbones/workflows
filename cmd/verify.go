package cmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/artisticbones/workflows/pkg/gate"
)

var (
	verifyTask  string
	verifyStage string
	verifyJSON  bool
)

var verifyCmd = &cobra.Command{
	Use:   "verify",
	Short: "Run anti-cheat guard, multi-stage gates (unit/mock/smoke/e2e), and patch-loop rollback",
	RunE: logged(func(cmd *cobra.Command, args []string) error {
		res, err := gate.VerifyTask(cmd.Context(), workingDir(), verifyTask, verifyStage)
		if err != nil {
			return err
		}
		if verifyJSON {
			if err := printJSON(res); err != nil {
				return err
			}
		} else {
			fmt.Printf("[looper verify] Stage=%s Round=%d Decision=%s Passed=%v Failures=%d RolledBack=%v\n",
				res.Stage, res.Round, res.Decision, res.Passed, res.FailureCount, res.RolledBack)
			if res.ReportFile != "" {
				fmt.Printf("[looper verify] Report: %s\n", res.ReportFile)
			}
		}
		if res.Decision != gate.DecisionPass && res.Decision != gate.DecisionStagePassed && res.Decision != gate.DecisionStageRolledBack {
			return fmt.Errorf("verification decision: %s", res.Decision)
		}
		return nil
	}),
}

func init() {
	verifyCmd.Flags().StringVar(&verifyTask, "task", "default", "Task identifier")
	verifyCmd.Flags().StringVar(&verifyStage, "stage", "", "Specific stage to verify (defaults to current active stage)")
	verifyCmd.Flags().BoolVar(&verifyJSON, "json", false, "Output structured VerifyResult JSON")
	rootCmd.AddCommand(verifyCmd)
}

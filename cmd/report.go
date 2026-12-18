package cmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/artisticbones/workflows/pkg/gate"
	"github.com/artisticbones/workflows/pkg/report"
)

var (
	reportTask string
	reportJSON bool
)

var reportCmd = &cobra.Command{
	Use:   "report",
	Short: "Generate deterministic completion and human-decision REPORT.md (facts only, no suggested solutions)",
	RunE: logged(func(cmd *cobra.Command, args []string) error {
		rep, err := gate.GenerateTaskReport(cmd.Context(), workingDir(), reportTask)
		if err != nil {
			return err
		}
		if reportJSON {
			return printJSON(rep)
		}
		fmt.Println(report.RenderMarkdown(rep))
		fmt.Printf("[looper report] Written to %s\n", rep.ReportFile)
		return nil
	}),
}

func init() {
	reportCmd.Flags().StringVar(&reportTask, "task", "default", "Task identifier")
	reportCmd.Flags().BoolVar(&reportJSON, "json", false, "Output structured Report JSON")
	rootCmd.AddCommand(reportCmd)
}

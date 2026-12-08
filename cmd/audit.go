package cmd

import (
	"encoding/json"
	"fmt"

	"github.com/artisticbones/workflows/internal/audit"
	"github.com/spf13/cobra"
)

var (
	auditSkills []string
	auditAgents []string
	auditJSON   bool
)

var auditCmd = &cobra.Command{
	Use:   "audit",
	Short: "Audit AGENTS.md, SKILL.md, SPEC.md, and config commands for prompt/rule conflicts",
	RunE: func(cmd *cobra.Command, args []string) error {
		rep, err := audit.Run(workingDir(), audit.Options{
			ExtraSkills: auditSkills,
			ExtraAgents: auditAgents,
		})
		if err != nil {
			return err
		}

		if auditJSON {
			b, _ := json.MarshalIndent(rep, "", "  ")
			fmt.Println(string(b))
		} else {
			fmt.Printf("[looper audit] Scanned %d file(s): %v\n", len(rep.ScannedFiles), rep.ScannedFiles)
			if len(rep.Findings) == 0 {
				fmt.Println("[looper audit] ✅ No prompt or command conflicts detected.")
			} else {
				for _, f := range rep.Findings {
					fmt.Printf("[%s] %s: %s\n  Sources: %v\n  Detail: %s\n  Fix: %s\n",
						f.Severity, f.Code, f.Title, f.Sources, f.Detail, f.Suggestion)
				}
			}
		}

		if rep.HasHighRisk {
			return fmt.Errorf("high-severity prompt/command conflicts detected")
		}
		return nil
	},
}

func init() {
	auditCmd.Flags().StringSliceVar(&auditSkills, "skills", nil, "Additional SKILL.md files or directories to scan")
	auditCmd.Flags().StringSliceVar(&auditAgents, "agents", nil, "Additional AGENTS.md / agent.md files to scan")
	auditCmd.Flags().BoolVar(&auditJSON, "json", false, "Output structured AuditReport JSON")
	rootCmd.AddCommand(auditCmd)
}

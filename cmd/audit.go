package cmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/artisticbones/workflows/pkg/audit"
)

var (
	auditAgent               string
	auditSkills              []string
	auditAgentFiles          []string
	auditIncludeGlobalSkills bool
	auditPromptOnly          bool
	auditJSON                bool
)

var auditCmd = &cobra.Command{
	Use:   "audit",
	Short: "Aggregate AGENTS.md, SKILL.md, SPEC.md, and config.yaml for read-only Agent CLI semantic conflict review",
	RunE: logged(func(cmd *cobra.Command, args []string) error {
		rep, err := audit.Run(cmd.Context(), workingDir(), audit.Options{
			AgentName:           auditAgent,
			ExtraSkills:         auditSkills,
			ExtraAgents:         auditAgentFiles,
			IncludeGlobalSkills: auditIncludeGlobalSkills,
			PromptOnly:          auditPromptOnly,
		})
		if err != nil {
			return err
		}

		if auditPromptOnly && !auditJSON {
			fmt.Println(rep.Prompt)
			return nil
		}

		if auditJSON {
			if err := printJSON(rep); err != nil {
				return err
			}
		} else {
			fmt.Printf("[looper audit] Scanned %d asset(s): %v\n", len(rep.ScannedFiles), rep.ScannedFiles)
			if len(rep.Findings) == 0 {
				fmt.Println("[looper audit] No prompt or command conflicts detected.")
			} else {
				for _, f := range rep.Findings {
					fmt.Printf("[%s] %s\n  Sources: %v\n  Reason: %s\n",
						f.Severity, f.Conflict, f.Sources, f.Reason)
				}
			}
		}

		if rep.HasHighRisk {
			return fmt.Errorf("high-severity prompt/command conflicts detected")
		}
		return nil
	}),
}

func init() {
	auditCmd.Flags().StringVar(&auditAgent, "agent", "", "Agent CLI to run read-only semantic audit (claude, gemini, codex, agy / antigravity; defaults to config agents.default)")
	auditCmd.Flags().StringSliceVar(&auditSkills, "skills", nil, "Additional SKILL.md files or directories to include")
	auditCmd.Flags().StringSliceVar(&auditAgentFiles, "agents", nil, "Additional AGENTS.md / agent.md files to include")
	auditCmd.Flags().BoolVar(&auditIncludeGlobalSkills, "include-global-skills", false, "Also scan global user skills (~/.agents/skills, ~/.claude/skills, etc.)")
	auditCmd.Flags().BoolVar(&auditPromptOnly, "prompt-only", false, "Output the assembled audit prompt without invoking an Agent CLI")
	auditCmd.Flags().BoolVar(&auditJSON, "json", false, "Output structured AuditReport JSON")
	rootCmd.AddCommand(auditCmd)
}
